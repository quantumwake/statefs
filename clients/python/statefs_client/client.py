"""The statefs cluster client.

Speaks the same HTTP API as the Go SDK, console and CLI:

- the DIRECTORY for login, routing and namespace identity,
- group MEMBERS for appends (leadership-following) and streaming scans.

Design mirrors the Go client deliberately:

- scans STREAM page by page (a generator) — constant memory at any size,
- appends follow leadership (307 -> leader, 503 -> re-resolve, bounded),
- sync durability is honest: HTTP 202 raises DurabilityNotConfirmed
  carrying the leader-side result (the rows exist and are replicating),
- ``ingress=`` dials *.<domain> hostnames through one address with a
  Host header — the local-kind access pattern (works from any machine
  that can reach the ingress; from Colab, tunnel the ingress and pass
  the tunnel URL as ``directory`` instead).
"""

from __future__ import annotations

import json
import os
import time
from typing import Any, Callable, Dict, Generator, Iterable, List, Optional, Tuple
from urllib.parse import urlencode, urlsplit

import requests

from .accounts import AccountsMixin
from .cluster_admin import ClusterAdminMixin
from .credentials import Credentials, IdentityFile
from .errors import (
    AuthError,
    ClientTooOldError,
    ConflictError,
    CordonedError,
    DurabilityNotConfirmed,
    KindNotAllowedError,
    LeadershipUnsettled,
    NotFoundError,
    NotServableError,
    OverBudgetError,
    PassphraseRequiredError,
    PositionsUnsupportedError,
    StatefsError,
    TooLargeError,
    UnauthenticatedError,
    printable,
)
from .events import EventsMixin
from .paths import kind_list, ns_path, segment
from .query_stream import Positions, QueryStreamMixin, query_body
from .routing import ReadMode, Target
from .tenancy import TenancyMixin
from .tickets import NO_ROUTE, TicketCache, minting_off, sign_headers

Record = Dict[str, Any]

# How many positions ride on one `rows` URL (RFC-0018 §2). The member
# pages postings at 10,000, and that many positions on a query line is
# past what servers and proxies accept, so `rows` asks in batches.
ROWS_PER_REQUEST = 256


def _encode_kind(value: Any) -> Tuple[str, str]:
    """Renders a lookup/range key as the query-line text plus the ``kind``
    that says how to read it back (RFC-0018 §2). ``bool`` is checked before
    ``int`` — in Python ``bool`` is an ``int`` subclass, so ``True`` would
    otherwise fall into the numeric branch.

    Each value is narrowed to its builtin before formatting: a subclass
    (an ``IntEnum``, a ``str`` subclass, a numpy scalar that registers as
    ``int``) must go on the wire as the number or the text it stands for,
    never as its own ``repr``."""
    if isinstance(value, str):
        return str(value), "string"

    if isinstance(value, bool):
        return ("true" if value else "false"), "bool"

    if isinstance(value, int):
        return str(int(value)), "number"

    if isinstance(value, float):
        return repr(float(value)), "number"

    raise StatefsError(f"unsupported key type {type(value).__name__}")


# HTTP status → the exception it raises. 413 is append_too_large,
# append_too_many_rows or row_too_large (RFC-0022 D-M9), or an in-front
# proxy's own 413 with no "code" field: either way, too large.
_STATUS_ERRORS = {
    401: UnauthenticatedError,
    403: AuthError,
    404: NotFoundError,
    409: ConflictError,
    413: TooLargeError,
    423: CordonedError,
    507: NotServableError,
}

# How much of a refusal body an error keeps (Go: refusalBodyLimit).
_BODY_KEPT = 8 << 10


def _body_head(resp: requests.Response) -> str:
    """At most the first 8 KiB of a refusal's body, read once: a streamed
    answer is not read past it, so a huge refusal body costs no memory."""
    kept = getattr(resp, "_statefs_head", None)
    if kept is not None:
        return kept

    if not isinstance(resp, requests.Response) or resp._content is not False:
        # already read, or built in memory: the text is there
        kept = (getattr(resp, "text", "") or "")[:_BODY_KEPT]
    else:
        try:
            raw = next(resp.iter_content(_BODY_KEPT), b"")
        except (requests.RequestException, AttributeError):
            raw = b""
        kept = raw[:_BODY_KEPT].decode(resp.encoding or "utf-8", "replace")

    try:
        resp._statefs_head = kept
    except AttributeError:
        pass
    return kept


def _too_old(resp: requests.Response) -> Optional[ClientTooOldError]:
    """The ClientTooOldError a 426 ``client_too_old`` refusal means, else
    None (another 426 is a plain error). Only the first 8 KiB are read."""
    try:
        out = json.loads(_body_head(resp))
    except ValueError:
        return None

    if not isinstance(out, dict) or out.get("error") != "client_too_old":
        return None

    upgrade = out.get("upgrade")
    upgrade = [str(u) for u in upgrade] if isinstance(upgrade, list) else []
    err = ClientTooOldError(str(out.get("client") or ""), str(out.get("version") or ""),
                            str(out.get("min") or ""), str(out.get("message") or ""), upgrade)
    err.body = _body_head(resp)
    return err


def _kind_refusal(status: int, body: str, message: str) -> Optional[KindNotAllowedError]:
    """The KindNotAllowedError a 403 ``kind_not_allowed`` refusal means, else
    None."""
    if status != 403:
        return None

    try:
        out = json.loads(body)
    except ValueError:
        return None

    if not isinstance(out, dict) or out.get("code") != "kind_not_allowed":
        return None

    # The code decides the class. A row or a kind of another type reads as
    # 0 or "", as the Go client reads it.
    row = out.get("row")
    kind = out.get("kind")
    return KindNotAllowedError(message, row if type(row) is int else 0, kind if isinstance(kind, str) else "")


def _redirect_target(location: str) -> str:
    """The scheme, the host and the path of a redirect. The user, the
    password, the query and the fragment stay out. An address that
    cannot be read names nothing."""
    try:
        parts = urlsplit(location)
        path = parts.path or ""
        host = parts.hostname or ""
        port = parts.port
    except ValueError:
        return ""

    if host == "":
        return path

    if ":" in host:
        host = f"[{host}]"
    if port is not None:
        host = f"{host}:{port}"
    if parts.scheme == "":
        return host + path

    return f"{parts.scheme}://{host}{path}"


def _http_error(resp: requests.Response, over_budget: Optional[OverBudgetError] = None) -> StatefsError:
    """The exception for a refusal: the class its status names (a 503
    budget refusal is ``over_budget``), with ``status`` and ``body`` set.
    Only the first 8 KiB of the body are read."""
    body = _body_head(resp)
    message = f"HTTP {resp.status_code}: {printable(body[:200])}"
    err = (over_budget or _kind_refusal(resp.status_code, body, message)
           or _STATUS_ERRORS.get(resp.status_code, StatefsError)(message))
    err.status = resp.status_code
    err.body = body
    return err


class Client(AccountsMixin, TenancyMixin, ClusterAdminMixin, EventsMixin, QueryStreamMixin):
    """One statefs cluster: directory + its groups.

    Args:
        directory: directory base URL (or a tunnel URL fronting it).
        token: a PRE-ISSUED acting token, used as-is (rare; prefer the
            credential arguments — the client then exchanges and refreshes
            short-lived acting tokens itself, RFC-0011 §12.2).
        api_key: an API key (``sk_...``) — exchanged for acting tokens; never
            sent on ordinary requests. Ideal for notebooks.
        username / password: a person login (console-length tokens).
        key_file: path to a ``statefs keygen`` identity file (the private
            key never leaves this machine; needs the ``[keypair]`` extra).
        tenant: acting tenant slug — required when the identity belongs to
            several tenants.
        id_token: a token from your identity provider (an OIDC JWT). The
            directory caps the acting token at this token's expiry, so a
            static token suits a short script; prefer ``id_token_command``.
        id_token_command: a shell command that prints a current identity
            provider token; it runs on every exchange (your SSO tool, a
            cloud CLI, or ``statefs-localdev-idp -mint`` locally).
        cluster_token: operator back-plane token (X-Cluster-Token).
        ingress: dial every *.<domain> host through this ``host:port``
            (Host-header routing; local kind = ``127.0.0.1:80``).
        domain: hostname suffix the ingress routes (default
            ``statefs.localhost``).
        timeout: per-request timeout, seconds.
        session: inject a preconfigured requests.Session (tests).
        id_token_source: a callable that answers a current identity
            provider token, asked on every exchange — the in-process form
            of ``id_token_command`` (no shell). It must never prompt, and
            an error it raises must not carry the token.
        in_cluster: for a caller INSIDE the cluster that cannot resolve the
            external member hosts: routed data calls use each member's
            in-cluster control URL where the directory names one.
        user_agent: the ``User-Agent`` sent on every call (directory, token
            exchange, enrollment, members, query service), such as
            ``"parley/0.10.0 (python)"``. None keeps the default of
            ``requests``. A directory that sets a floor for the client this
            names answers 426, which raises ``ClientTooOldError``.
    """

    def __init__(
        self,
        directory: Optional[str] = None,
        token: Optional[str] = None,
        api_key: Optional[str] = None,
        username: Optional[str] = None,
        password: Optional[str] = None,
        key_file: Optional[str] = None,
        tenant: Optional[str] = None,
        id_token: Optional[str] = None,
        id_token_command: Optional[str] = None,
        cluster_token: Optional[str] = None,
        ingress: Optional[str] = None,
        domain: str = "statefs.localhost",
        timeout: float = 30.0,
        session: Optional[requests.Session] = None,
        id_token_source: Optional[Callable[[], str]] = None,
        in_cluster: bool = False,
        user_agent: Optional[str] = None,
    ):
        self.directory = (directory or os.environ.get("STATEFS_DIRECTORY", "")).rstrip("/")
        # Ladder rung 1: explicit arguments; rungs 2-3 (env, ~/.statefs/identity)
        # only when nothing explicit was given. A client with a cluster token
        # takes the environment but never the default identity file.
        self.credentials = Credentials(api_key=api_key, username=username, password=password,
                                       key_file=key_file, tenant=tenant,
                                       id_token=id_token, id_token_command=id_token_command,
                                       id_token_source=id_token_source)
        if not self.credentials.configured() and not token:
            self.credentials = Credentials.from_env(default_file=not cluster_token)

        self._pre_issued = token  # a token handed in from outside is used as-is
        self._acting: Optional[str] = None  # exchanged acting token
        self._acting_exp: float = 0.0
        self.cluster_token = cluster_token
        self.ingress = ingress
        self.domain = domain
        self.timeout = timeout
        self.in_cluster = in_cluster
        self.user_agent = user_agent
        self._s = session or requests.Session()
        self._leaders: Dict[str, str] = {}  # namespace -> leader base URL
        self._query_url: Optional[str] = None  # resolved tenant query service
        self._tickets = TicketCache()  # data-plane grant tickets (RFC-0011)

    # ── transport ──────────────────────────────────────────────────────

    def _request(self, method: str, base: str, path: str, auth: str = "control", **kw) -> requests.Response:
        """One HTTP call, with ingress Host-header dialing when configured.

        Every call carries ``user_agent`` when one is set, and a 426
        ``client_too_old`` raises ``ClientTooOldError`` here, whatever the
        plane.

        ``auth`` says which credentials ride along, by the plane the call
        is on (OPS-1 / SR-37 — the client used to
        send the acting token, and the cluster token when it held one, to
        EVERY host):

        * ``"control"`` — the directory: the acting bearer and, when the
          client holds one, the cluster token.
        * ``"bearer"`` — the query service, which is bearer-only: the acting
          token and nothing else. It never needs the cluster token.
        * ``"none"`` — a member's data plane: nothing. Those calls are
          ticket-signed (``_data_request``); a bearer or a cluster token
          on them is a credential handed to a host that has no use for it.
        * ``"enrollment"`` — ``/auth/enroll`` and the other calls that carry
          only what the caller names: nothing of this client but its
          ``user_agent``, which is no credential. The body or
          the named header is the proof. ``"none"`` leaves the caller's own
          session alone; this one takes only its connection settings
          (``_connection_only``), and nothing from ``~/.netrc``.
        """
        parts = urlsplit(base)
        url = base + path
        headers = dict(kw.pop("headers", {}))
        timeout = kw.pop("timeout", self.timeout)  # a long export passes its own
        if auth in ("control", "bearer"):
            bearer = self._bearer() if path != "/auth/token" else None
            if bearer:
                headers.setdefault("Authorization", "Bearer " + bearer)

        if auth == "control" and self.cluster_token:
            headers.setdefault("X-Cluster-Token", self.cluster_token)

        session = self._s
        if auth == "enrollment":
            session = self._connection_only()
            kw["auth"] = lambda request: request  # in place of ~/.netrc

        if self.user_agent:
            headers.setdefault("User-Agent", self.user_agent)

        if self.ingress and parts.hostname and parts.hostname.endswith(self.domain):
            url = f"{parts.scheme}://{self.ingress}{path}"
            headers["Host"] = parts.hostname

        # requests reads a Location while it decides not to follow it. An
        # address it cannot read, such as a bad IPv6 host, raises here.
        # The StatefsError is raised outside this handler, so the old
        # error is not in its chain.
        unreadable = False
        try:
            resp = session.request(
                method, url, headers=headers, timeout=timeout,
                allow_redirects=False, **kw,
            )
        except ValueError as err:
            if "Invalid IPv6 URL" not in str(err):
                raise
            unreadable = True
        if unreadable:
            raise StatefsError("a redirect to '', which this client does not follow")

        too_old = _too_old(resp) if resp.status_code == 426 else None
        if too_old:
            resp.close()
            raise too_old

        return resp

    def _connection_only(self) -> requests.Session:
        """A session that connects as the caller's does (adapters, proxies,
        TLS) and sends nothing of it: no header, cookie, parameter or auth."""
        s = requests.Session()
        for setting in ("adapters", "proxies", "verify", "cert", "trust_env"):
            setattr(s, setting, getattr(self._s, setting))

        return s

    # Codes the member's two budget refusals carry (writeCapError,
    # node/cmd/statefs-member/state_routes.go): the block-load budget
    # (2026-09-18 incident) and the write budget (RFC-0022 D-M8). Both are
    # wrapped as the same OverBudgetError — see its docstring.
    _OVER_BUDGET_CODES = ("over_memory_budget", "over_write_budget")

    @classmethod
    def _over_budget(cls, resp: requests.Response) -> Optional["OverBudgetError"]:
        """Answers an OverBudgetError built from resp when it is one of the
        member's budget refusals (503, code in _OVER_BUDGET_CODES), else
        None. Checked FIRST wherever a 503 might arrive — a plain 503 is
        otherwise leadership-in-motion, and the two must never share a
        code path (see Client.append)."""
        if resp.status_code != 503:
            return None

        try:
            code = resp.json().get("code")
        except ValueError:
            return None

        if code not in cls._OVER_BUDGET_CODES:
            return None

        retry_after = None
        header = resp.headers.get("Retry-After")
        if header:
            try:
                retry_after = float(header)
            except ValueError:
                retry_after = None

        return OverBudgetError(f"HTTP 503: {printable(resp.text[:200])}", retry_after)

    @staticmethod
    def _refuse_redirect(resp: requests.Response) -> None:
        """An enrollment and a token exchange prove who the caller is to the
        directory that this client names. ``_request`` follows no redirect;
        the error names the scheme, the host and the path."""
        if 300 <= resp.status_code < 400:
            where = _redirect_target(resp.headers.get("Location", ""))
            raise StatefsError(f"HTTP {resp.status_code}: a redirect to {where!r}, "
                               "which this client does not follow")

    def _authed(self, method: str, base: str, path: str, auth: str = "control", **kw) -> requests.Response:
        """``_request`` for the directory and the query service, with ONE
        refresh-and-retry on 401. A 401 is refused at authentication, so a
        retried write is safe. A pre-issued token cannot be refreshed."""
        resp = self._request(method, base, path, auth=auth, **kw)
        if resp.status_code != 401 or self._pre_issued or not self.credentials.configured():
            return resp

        resp.close()
        self._drop_bearer()
        return self._request(method, base, path, auth=auth, **kw)

    def _directory(self, method: str, path: str, **kw) -> Any:
        """One JSON call to the directory on the control plane."""
        resp = self._authed(method, self.directory, path, **kw)
        self._refuse_redirect(resp)
        return self._json(resp)

    def _forget_owner(self, ns: str) -> None:
        """Forget who serves ``ns``: the leader, and the tickets."""
        self._leaders.pop(ns, None)
        self._tickets.drop(f"{ns}|read")
        self._tickets.drop(f"{ns}|write")

    def _json(self, resp: requests.Response) -> Any:
        """A 2xx answer's JSON, or the error its status means. Every error
        carries ``status`` and ``body``; its message shows the server's
        words through ``printable``."""
        if resp.status_code < 400:
            return resp.json()

        raise _http_error(resp, self._over_budget(resp))

    # ── data-plane tickets (RFC-0011) ──────────────────────────────────

    def _grant_ticket(self, ns: str, verb: str) -> Optional[str]:
        """A live grant ticket for ``ns`` covering ``verb`` (read|write) —
        fetched through the directory, cached per (ns, verb) until 30s
        before expiry. Asking for exactly the verb needed is what lets a
        read-only grant scan. None = this deployment mints no tickets
        (open data plane) or the client has no credential."""
        if self._tickets.disabled or not self._bearer():
            return None

        key = f"{ns}|{verb}"
        cached = self._tickets.get(key)
        if cached:
            return cached

        resp = self._request("GET", self.directory, "/auth/ticket?" + urlencode({"ns": ns, "verbs": verb}))
        if resp.status_code == 404 and minting_off(resp.text):
            # This deployment mints no tickets: remember and stop asking. Any
            # other 404 is about this one namespace, and raises below.
            self._tickets.disabled = True
            return None

        if resp.status_code == 404 and resp.text.strip() == NO_ROUTE:
            # A directory older than tickets: this request goes out unsigned.
            # Not remembered, since a wrong turn can give the same answer.
            return None

        out = self._json(resp)
        self._tickets.put(key, out["ticket"], int(out["exp"]), out.get("kinds"))
        return out["ticket"]

    def write_kinds(self, ns: str) -> Optional[List[str]]:
        """The row kinds that this account may write in ``ns`` (RFC-0035),
        from the answer of its write ticket (``GET /auth/ticket``). None
        means that there are no rules; ``[]`` means that no row is accepted.

        It uses the cached ticket when there is one, so the answer is as old
        as that ticket. A client that sends no ticket (no credential, or a
        directory that mints none) gets None. An account that cannot write
        gets the directory's refusal. Go: ``WriteKinds``."""
        key = f"{ns}|write"
        for _ in range(3):
            if not self._grant_ticket(ns, "write"):
                return None

            # One read of the cache entry: the ticket and its kinds belong
            # together. An entry another thread dropped in between is
            # fetched again, never read as "no rules".
            entry = self._tickets.entry(key)
            if entry is not None:
                kinds = entry[2]
                return None if kinds is None else list(kinds)

        raise StatefsError(f"write_kinds: the write ticket of {printable(ns)!r} was dropped while it was read; "
                           "try again")

    def _data_request(self, method: str, base: str, path: str, ns: str,
                      body: bytes = b"", verb: Optional[str] = None, **kw) -> requests.Response:
        """A member DATA-PLANE call: ticket-signed when the deployment
        mints, with one refresh-and-retry on 401 (grants can be revoked
        mid-TTL). ``body`` is the exact bytes sent (the MAC binds them).

        ``verb`` names the ticket capability this call needs; default
        infers it from the HTTP method (POST -> write, else read), which
        every plain read/append call wants. A POST that only READS — index
        search is the one today — passes ``verb="read"`` explicitly, since
        a read-only grant must still admit it."""
        verb = verb or ("write" if method == "POST" else "read")
        # Taken ONCE, outside the loop: popping inside it left the retry
        # with no Content-Type (or X-Durability) at all.
        caller_headers = dict(kw.pop("headers", {}))
        renewed = moved = False
        while True:
            headers = dict(caller_headers)
            raw = self._grant_ticket(ns, verb)
            if raw:
                headers.update(sign_headers(raw, method, path.split("?", 1)[0], body))

            resp = self._request(method, base, path, auth="none", headers=headers,
                                 data=body if body else None, **kw)
            if resp.status_code == 401 and raw and not renewed:
                renewed = True
                self._tickets.drop(f"{ns}|{verb}")
                self._drop_bearer()
                continue

            # The namespace moved to another node group (RFC-0036). Nothing
            # was read or stored here, so ask the directory for the new
            # address and a new ticket, and send it once more.
            if not moved and self._wrong_group(resp):
                moved = True
                self._tickets.drop(f"{ns}|read")
                self._tickets.drop(f"{ns}|write")
                base = self._leader(ns, refresh=True)
                continue

            resp.served_base = base  # where the next page of a scan goes
            return resp

    @staticmethod
    def _wrong_group(resp: requests.Response) -> bool:
        """True for a member's own 421: the ticket names another node
        group. A 421 from a proxy has no such code and is a plain error."""
        if resp.status_code != 421:
            return False

        try:
            return resp.json().get("code") == "wrong_group"
        except (ValueError, AttributeError):
            return False

    # ── the credential exchange (RFC-0011 §12.2) ───────────────────────

    @property
    def token(self) -> Optional[str]:
        """The acting token currently in use (exchanging if needed)."""
        return self._bearer()

    def _bearer(self) -> Optional[str]:
        """A pre-issued token as-is, else a live acting token (exchanging /
        refreshing 30s before expiry), else None (no customer credential)."""
        if self._pre_issued:
            return self._pre_issued

        if not self.credentials.configured():
            return None

        if self._acting and time.time() < self._acting_exp - 30:
            return self._acting

        return self._exchange()

    def _exchange(self) -> Optional[str]:
        """POST /auth/token with the durable credential; cache the result."""
        resp = self._request("POST", self.directory, "/auth/token", json=self.credentials.exchange_body())
        self._refuse_redirect(resp)
        # Never when an identity provider token is configured: the key would
        # act as its owner instead of the person the token names.
        if (resp.status_code == 404 and resp.text.strip() == NO_ROUTE
                and self.credentials.api_key and not self.credentials.uses_id_token()):
            # A directory older than the exchange: the key IS the bearer. For
            # this request only, since a wrong turn can give the same answer.
            return self.credentials.api_key

        out = self._json(resp)
        self._acting = out["token"]
        self._acting_exp = time.time() + int(out.get("expires_in", 900))
        self._acting_claims = out.get("claims") or {}
        return self._acting

    def _drop_bearer(self) -> None:
        """Forget the acting token (a 401 mid-TTL — revoked seat)."""
        self._acting = None

    def drop_token(self) -> None:
        """Forget the sign-in token this client keeps, so the next call
        signs in again and starts with a token that has its full life. Use
        it before a long ``export``: the query service reads the rows with
        the token of the call, and one that ends before the rows are read
        fails the export. The grant tickets of each namespace stay. A
        client with a pre-issued ``token`` keeps it: there is nothing to
        exchange for another one. Go: ``DropToken``."""
        self._drop_bearer()

    def login(self, username: str, password: str, tenant: Optional[str] = None) -> Dict[str, Any]:
        """Person login: set the credential and exchange now.

        Returns the acting claims (tenant, membership, is_admin, ...)."""
        self.credentials = Credentials(username=username, password=password,
                                       tenant=tenant or self.credentials.tenant)
        self._pre_issued = None
        self._acting = None
        self._exchange()
        return self._acting_claims

    def memberships(self) -> List[str]:
        """The tenants this credential signs in to (from the last exchange)."""
        self._bearer()
        return list(getattr(self, "_acting_claims", {}).get("memberships", []))

    def redeem(
        self,
        token: str,
        identity: IdentityFile,
        label: str = "",
        *,
        passphrase: str = "",
        caps: Optional[List[str]] = None,
        username: str = "",
    ) -> Dict[str, Any]:
        """Register this machine's key with an enrollment token or an
        INVITATION (``docs/cluster/ENROLLMENT.md`` §7). The token is the
        credential: an enrollment sends no credential of the caller, not
        this client's and not one from ``~/.netrc``. Of an injected session
        it uses the connection settings (adapters, proxies, TLS) and sends
        no header, cookie, parameter or auth. It does not follow a redirect.

        ``en_…`` registers the key on the member the admin named, and
        answers ``{authenticator}``. ``in_…`` creates a whole new principal
        and answers ``{identity, membership, authenticator}``; it needs a
        proof of possession, which is computed here from ``identity``.

        ``passphrase`` is the optional §1a second secret. It travels in the
        BODY, never in the URL, which is the whole point of it. Presenting
        none against a protected token answers 401 ``passphrase_required``
        WITHOUT spending the token, so a caller may ask and retry."""
        body: Dict[str, Any] = {"token": token, "public_key": identity.public_key,
                                "alg": identity.alg, "label": label}
        if token.startswith("in_"):
            body["proof"] = identity.invitation_proof(token)

        if passphrase:
            body["passphrase"] = passphrase

        if caps is not None:
            body["caps"] = caps

        if username:
            body["username"] = username

        return self._post_enrollment(body)

    # ── namespace identity ─────────────────────────────────────────────

    def create_namespace(
        self,
        name: Optional[str] = None,
        scope: Optional[Dict[str, Any]] = None,
        durability: Optional[str] = None,
        display_name: Optional[str] = None,
    ) -> str:
        """Create (place) a namespace; server mints a UUID handle when
        ``name`` is None. ``display_name`` is the human, searchable name
        (unique within your tenant); ``scope={"tags": [...]}`` tags it.
        ``durability='sync'`` sets the floor at birth."""
        out = self._directory("POST", "/api/v1/cluster/namespaces", json={
            "namespace": name or "", "scope": scope or {},
            "durability": durability or "", "display_name": display_name or ""})
        return out["namespace"]

    def find_by_name(self, q: str, limit: int = 100) -> List[Dict[str, Any]]:
        """Namespaces in your tenant whose display name contains ``q``."""
        out = self._directory("GET", f"/api/v1/cluster/namespaces?limit={limit}&q=" + requests.utils.quote(q))
        return out.get("namespaces") or []

    def namespace(self, ns: str) -> Dict[str, Any]:
        """The identity record: placement, scope, cordon, durability."""
        return self._directory("GET", ns_path(ns))

    def allowed_kinds(self, ns: str) -> Optional[Dict[str, List[str]]]:
        """The rules for row kinds of ``ns``, ``{"everyone": [...],
        "by_grant": [...]}``, from its identity record
        (``GET /api/v1/cluster/namespaces/{ns}``). None means that there are
        no rules. Go: ``AllowedKinds``."""
        return self.namespace(ns).get("allowed_kinds")

    def set_allowed_kinds(self, ns: str, everyone: List[str], by_grant: List[str]) -> None:
        """Replace the rules of ``ns``
        (``PUT /api/v1/cluster/namespaces/{ns}/allowed-kinds``). ``everyone``
        is what each account with write may write; ``by_grant`` needs a
        grant. Two empty lists refuse all rows. Both lists are required:
        None raises ``TypeError`` and nothing is sent, as the directory
        refuses a missing list. Only a tenant admin or the operator may set
        rules; the owner of the namespace may not."""
        if everyone is None or by_grant is None:
            raise TypeError("allowed kinds need both lists (everyone and by_grant); give [] for an empty one")

        self._directory("PUT", ns_path(ns) + "/allowed-kinds",
                        json={"everyone": kind_list(everyone), "by_grant": kind_list(by_grant)})

    def clear_allowed_kinds(self, ns: str) -> None:
        """Remove the rules of ``ns``, so it accepts all rows again
        (``DELETE /api/v1/cluster/namespaces/{ns}/allowed-kinds``). It is not
        an error when there are none."""
        self._directory("DELETE", ns_path(ns) + "/allowed-kinds")

    def find(self, scope: Dict[str, Any], limit: int = 100) -> List[Dict[str, Any]]:
        """Namespaces whose scope CONTAINS every given key (supersets
        match). With auth enabled, your claims intersect automatically."""
        out = self._directory(
            "GET", f"/api/v1/cluster/namespaces?limit={limit}&scope=" + requests.utils.quote(json.dumps(scope)))
        return out.get("namespaces") or []

    def set_durability(self, ns: str, mode: str) -> None:
        self._directory("POST", ns_path(ns) + "/durability", json={"mode": mode})

    def cordon(self, ns: str, on: bool = True) -> None:
        verb = "cordon" if on else "uncordon"
        self._directory("POST", f"{ns_path(ns)}/{verb}")

    def delete_namespace(self, ns: str) -> Dict[str, str]:
        """Move the namespace to the trash: writes refused on every
        member, hidden from listings, restorable by its owner or a tenant
        admin until its purge date; the directory purges it after that.

        The cached leader for ``ns`` is dropped: a stale handle used after
        the delete must fail at the directory ("namespace not pinned"),
        never silently append ORPHAN rows to the old leader."""
        return self.delete_namespace_result(ns).get("members") or {}

    def trash(self) -> List[Dict[str, Any]]:
        """The deleted namespaces you may restore, soonest purge first.
        Each has ``namespace``, ``display_name``, ``deleted_at``,
        ``purge_after`` and ``days_left``. A tenant admin sees the
        tenant's whole trash; any other seat sees what it owns."""
        out = self._directory("GET", "/api/v1/cluster/namespaces?deleted=true")
        return out.get("namespaces") or []

    def restore_namespace(self, ns: str) -> Dict[str, Any]:
        """Take a namespace out of the trash, before its purge date. Who
        may restore is who may delete. Raises ``NotFoundError`` when the
        namespace is not in the trash you may see; the answer's
        ``cordoned`` is the write freeze it had before the delete."""
        return self._directory("POST", ns_path(ns) + "/restore")

    # ── routing ────────────────────────────────────────────────────────

    def route(self, ns: str) -> Dict[str, Any]:
        """Read-only routing: the owning group, its leader and its replicas
        (``GET /api/v1/cluster/route/{ns}``). Never places."""
        return self._directory("GET", "/api/v1/cluster/route/" + segment(ns))

    def target(self, ns: str) -> Target:
        """``route`` as a ``Target``: pick a member for a read with
        ``target(ns).read_url_for(mode, at_least)``."""
        return Target.from_route(ns, self.route(ns))

    def _leader(self, ns: str, refresh: bool = False) -> str:
        """The leader's URL (the in-cluster one with ``in_cluster``), asked
        of the directory once and kept until a call says it moved."""
        if refresh or ns not in self._leaders:
            t = self.target(ns)
            leader = t.in_cluster_read_url() if self.in_cluster else t.read_url()
            if not leader:
                raise LeadershipUnsettled(f"{ns}: no reachable leader")

            self._leaders[ns] = leader

        return self._leaders[ns]

    def _read_base(self, ns: str, read_mode: Optional[str], at_least: int, refresh: bool = False) -> str:
        """The member a read uses. The leader for ``PRIMARY_ONLY`` (and
        None). For a replica mode, a fresh route: replica positions move
        every second, so they are never kept."""
        if read_mode not in (ReadMode.REPLICA_FIRST, ReadMode.ANY):
            return self._leader(ns, refresh=refresh)

        t = self.target(ns)
        url = t.in_cluster_read_url_for(read_mode, at_least) if self.in_cluster else t.read_url_for(read_mode, at_least)
        if not url:
            raise LeadershipUnsettled(f"{ns}: group {t.node_id} has no reachable member")

        return url

    # ── data plane ─────────────────────────────────────────────────────

    def append(
        self,
        ns: str,
        records: Iterable[Record],
        sync: bool = False,
        max_attempts: int = 5,
    ) -> Dict[str, Any]:
        """Append a batch at the tail, following leadership as it moves.

        ``sync=True`` requests SYNC durability (strengthen-only; it can
        never weaken a namespace's floor). Raises DurabilityNotConfirmed
        on a 202 — the rows exist leader-side; do NOT blindly retry."""
        # Serialized ONCE: the ticket MAC binds these exact bytes.
        body = json.dumps(list(records)).encode()
        headers = {"Content-Type": "application/json"}
        if sync:
            headers["X-Durability"] = "sync"

        refresh = False

        for attempt in range(max_attempts):
            # Re-resolve through the directory only when the last attempt
            # left no better lead (OPS-4): a 307
            # names the leader outright, and refreshing on every retry
            # threw that name away for a directory answer that, with
            # leadership in motion, still named the old member — a tight
            # loop of 307s with no backoff, then LeadershipUnsettled.
            leader = self._leader(ns, refresh=refresh)
            refresh = False
            resp = self._data_request(
                "POST", leader, f"/api/v1/state/{ns}", ns, body=body, headers=headers)
            if resp.status_code == 200:
                return resp.json()

            if resp.status_code == 202:
                out = resp.json()
                raise DurabilityNotConfirmed(out.get("error", "durability not confirmed"), out.get("result"))

            if resp.status_code == 307:
                # The member told us who leads; go there directly.
                try:
                    leader_url = resp.json().get("leader_url") or ""
                except ValueError:
                    leader_url = ""

                if leader_url and not self.in_cluster:
                    self._leaders[ns] = leader_url
                    continue

                # Here the 307 named nobody, or it named the leader's
                # EXTERNAL URL, which a caller inside the cluster cannot
                # use: ask the directory, after the same backoff as a 503.
                # With no backoff, a directory that still names the old
                # member spends every attempt in a few milliseconds.
                time.sleep(0.3 * (attempt + 1))
                self._leaders.pop(ns, None)
                refresh = True
                continue

            if resp.status_code == 503:
                # over_memory_budget must never be treated as leadership in
                # motion: re-resolving and retrying it is wasted work that
                # also hides the refusal from the caller (see
                # OverBudgetError's docstring).
                over_budget = self._over_budget(resp)
                if over_budget:
                    raise over_budget

                time.sleep(0.3 * (attempt + 1))
                self._leaders.pop(ns, None)
                refresh = True
                continue

            try:
                self._json(resp)  # raises the mapped error (423, 4xx, 5xx)
            except KindNotAllowedError:
                # The ticket's kinds can be older than the rules. Nothing
                # was stored, and this append is not sent again, but the
                # next append and write_kinds get a new ticket.
                self._tickets.drop(f"{ns}|write")
                raise

        raise LeadershipUnsettled(f"{ns}: leadership did not settle after {max_attempts} attempts")

    def head(self, ns: str, read_mode: Optional[str] = None, at_least: int = 0) -> int:
        """The namespace's head: how many rows it holds, which is also the
        position the next append lands at. A cursor that has read up to
        ``head`` has seen everything written so far; polling ``head`` is
        the cheap way to ask "is there anything new".

        Asks for ZERO rows. Any non-zero limit makes the member's engine
        load an entire sealed Parquet block into memory to serve the page.
        The engine's contract is readRows' early return on
        ``offset >= totalRows or limit <= 0`` (pkg/engine/read.go), which
        answers total_rows before any block is listed or read.

        ``read_mode`` and ``at_least`` choose the member, as for ``scan``;
        a replica's head may be behind the leader's."""
        return self._head_at(ns, self._read_base(ns, read_mode, at_least))[0]

    def _head_at(self, ns: str, member: str) -> Tuple[int, str]:
        """The head as ``member`` sees it, and the member that answered (a
        namespace that moved group is asked for at its new group)."""
        resp = self._data_request("GET", member, f"/api/v1/state/{ns}?offset=0&limit=0", ns)
        out = self._json(resp)
        return int(out.get("total_rows", 0)), getattr(resp, "served_base", member)

    def scan(
        self,
        ns: str,
        start: int = 0,
        end: Optional[int] = None,
        page: int = 4096,
        read_mode: Optional[str] = None,
        at_least: int = 0,
    ) -> Generator[Record, None, None]:
        """Stream rows [start, end) IN ORDER, page by page — constant
        memory. ``end=None`` pins to the head at scan start, so the scan
        terminates under live writes. Yields plain dicts; Python ints
        are exact (no float mangling).

        ``read_mode`` (a ``ReadMode``; None = the leader) lets a replica
        serve the scan; ``at_least`` excludes a replica that reported less
        than that position. One member serves the whole scan, its head
        included."""
        cur = max(0, start)
        member = self._read_base(ns, read_mode, at_least)
        pinned = end
        if pinned is None:
            pinned, member = self._head_at(ns, member)

        if pinned <= cur:
            return  # empty namespace, or a range starting at/past the head

        while True:
            limit = min(page, pinned - cur)
            if limit <= 0:
                return

            resp = self._data_request(
                "GET", member, f"/api/v1/state/{ns}?offset={cur}&limit={limit}", ns)
            out = self._json(resp)
            member = getattr(resp, "served_base", member)  # the next page goes where this one was answered
            records = out.get("records") or []
            if not records:
                return

            for rec in records:
                yield rec

            cur += len(records)
            if cur >= pinned:
                return

    def read_df(self, ns: str, start: int = 0, end: Optional[int] = None,
                read_mode: Optional[str] = None, at_least: int = 0):
        """The scan as a pandas DataFrame (requires the pandas extra)."""
        import pandas as pd  # deferred: optional dependency

        return pd.DataFrame(list(self.scan(ns, start=start, end=end, read_mode=read_mode, at_least=at_least)))

    # ── the index read surface (RFC-0018 §2, §5) ───────────────────────
    #
    # Every call here routes and ticket-gates exactly like scan: the same
    # `_leader` resolution, the same `_data_request`, the READ verb (a
    # search is a query, not a write, even though it is a POST).

    def indexes(self, ns: str) -> Dict[str, Any]:
        """Every declared index's state, keyed by name — what the
        heartbeat reports (``state``, ``built_through``, ``epoch``)."""
        member = self._leader(ns)
        return self._json(self._data_request("GET", member, f"/api/v1/index/{ns}", ns))

    def lookup(self, ns: str, index: str, key: Any) -> List[int]:
        """Every position whose indexed column carries ``key``, walking
        every page of the posting list."""
        text, kind = _encode_kind(key)
        return self._walk_postings(ns, index, "postings", {"key": text, "kind": kind})

    def range(self, ns: str, index: str, low: Any = None, high: Any = None) -> List[int]:
        """Every position whose indexed column falls in ``[low, high]``,
        walking every page. Either bound may be ``None`` for an open-ended
        range; naming neither is refused locally (nothing to ask the
        member). Given both, they must carry the same kind — they name one
        ordered range, not two independent keys.

        An empty-string bound cannot be told from an absent one on the
        query line, so it reads as open: range a string column from ``""``
        only if you mean "from the beginning"."""
        params: Dict[str, str] = {}
        kind: Optional[str] = None
        if low is not None:
            params["low"], kind = _encode_kind(low)

        if high is not None:
            text, high_kind = _encode_kind(high)
            if kind is not None and high_kind != kind:
                raise StatefsError(f"range {ns}.{index}: low is {kind} but high is {high_kind}")

            params["high"], kind = text, high_kind

        if kind is None:
            raise StatefsError(f"range {ns}.{index}: needs at least one of low/high")

        params["kind"] = kind
        return self._walk_postings(ns, index, "range", params)

    def _walk_postings(self, ns: str, index: str, verb: str, params: Dict[str, str]) -> List[int]:
        """Drives one paged posting endpoint (``postings`` or ``range``) to
        exhaustion, in order, per RFC-0018 §2's ``next`` cursor.

        Two things end the walk, and both are needed. A null ``next`` ends
        it, but the member names a cursor on EVERY non-empty page,
        including the last, so the walk asks once more and gets an empty
        page — which is the second stop. A cursor that fails to advance is
        a server fault and is refused rather than followed: following it
        loops forever."""
        positions: List[int] = []
        cursor: Optional[int] = None

        while True:
            q = dict(params)
            if cursor is not None:
                q["next"] = str(cursor)

            path = f"/api/v1/index/{ns}/{index}/{verb}?{urlencode(q)}"
            out = self._json(self._data_request("GET", self._leader(ns), path, ns))
            page = out.get("positions") or []
            positions.extend(page)

            nxt = out.get("next")
            if nxt is None or not page:
                return positions

            if cursor is not None and nxt <= cursor:
                raise StatefsError(
                    f"{verb} {ns}.{index}: paging cursor did not advance past {cursor}")

            cursor = nxt

    def search(
        self,
        ns: str,
        index: str,
        vector: List[float],
        k: int = 10,
        model: Optional[str] = None,
        filter: Optional[List[int]] = None,
    ) -> List[Dict[str, Any]]:
        """The k nearest positions to ``vector`` in a vector index, closest
        first. ``model`` must match the index's declared model; ``filter``,
        when given, restricts the search to those positions — typically the
        answer of a prior ``lookup`` or ``range``."""
        member = self._leader(ns)
        body: Dict[str, Any] = {"vector": list(vector), "k": k}
        if model:
            body["model"] = model

        if filter:
            body["filter"] = {"positions": list(filter)}

        raw = json.dumps(body).encode()
        resp = self._data_request(
            "POST", member, f"/api/v1/index/{ns}/{index}/search", ns,
            body=raw, verb="read", headers={"Content-Type": "application/json"},
        )
        return self._json(resp).get("hits") or []

    def rows(self, ns: str, positions: List[int]) -> List[Dict[str, Any]]:
        """Positions turned into records, in the order asked
        (``[{"position", "record"}, ...]``); a position past the head is
        simply omitted from the answer, so the result may be shorter than
        the ask.

        Long asks are split into batches of ``ROWS_PER_REQUEST``: the
        positions travel on the query line, and a posting list is routinely
        far longer than any server or proxy accepts there. Order survives —
        each request answers in the order it asked, and they run in order.
        Python ints are exact at any width, so a position or a record field
        past 2^53 comes back whole."""
        if not positions:
            return []

        out: List[Dict[str, Any]] = []
        for start in range(0, len(positions), ROWS_PER_REQUEST):
            batch = positions[start:start + ROWS_PER_REQUEST]
            q = ",".join(str(p) for p in batch)
            resp = self._data_request("GET", self._leader(ns), f"/api/v1/state/{ns}/rows?positions={q}", ns)
            out.extend(self._json(resp).get("rows") or [])

        return out

    def rows_df(self, ns: str, positions: List[int]):
        """``rows`` as a pandas DataFrame, one row per record — the same
        shape ``read_df`` gives a scan (requires the pandas extra)."""
        import pandas as pd  # deferred: optional dependency

        return pd.DataFrame([r.get("record") or {} for r in self.rows(ns, positions)])

    def set_indexes(self, ns: str, definitions: List[Dict[str, Any]]) -> None:
        """Declare a namespace's indexes through the directory (RFC-0018
        §3), which validates them and fans the declaration to every member
        of the namespace's group.

        The declaration is REPLACED wholesale: an index the list omits is
        dropped, and ``[]`` drops every index. Permission is the namespace
        lifecycle rule durability and cordon use — the owning bearer, not
        merely a writer."""
        self._directory("PATCH", ns_path(ns) + "/indexes", json={"indexes": definitions})

    # ── server-side query (RFC-0008) ───────────────────────────────────

    def query_endpoint(self) -> Dict[str, Any]:
        """Resolve YOUR tenant's query-service URL from the directory.

        The directory RESOLVES, never proxies — the SQL goes to the
        returned URL directly. Returns ``{"tenant": ..., "url": ...}``."""
        return self._directory("GET", "/api/v1/query/endpoint")

    def query(self, ns: str, sql: str, filter: Optional[Dict[str, Any]] = None,
              positions: Optional[Positions] = None) -> Dict[str, Any]:
        """Run read-only SQL SERVER-side on your tenant's isolated DuckDB
        service. The table is ``rows``; one namespace per query (the AST
        gate refuses cross-namespace SQL), scope-gated by your claims.

        ``filter`` names the index filter the query wants (RFC-0018 §4):
        one of ``{"index","key"}``, ``{"index","low","high"}``, or
        ``{"index","vector","k","model"}``. The service resolves it on the
        member and joins the filtered positions into the SQL; without it
        the path is unchanged.

        ``positions`` narrows ``rows`` to ranges of positions, ``[(from,
        to), ...]`` with both ends included: at most 1000, in any order; a
        row in two of them counts once. It cannot go with ``filter``.

        Returns ``{"columns", "rows", "scanned", "elapsed"}``, plus
        ``filtered_by`` when a filter applied, and ``view_rows`` (how many
        rows the SQL read from) with ``positions``. A service that does not
        know positions raises ``PositionsUnsupportedError``."""
        if not self._query_url:
            self._query_url = self.query_endpoint()["url"].rstrip("/")

        out = self._json(self._authed("POST", self._query_url, "/api/v1/query", auth="bearer",
                                      json=query_body(ns, sql, filter, positions)))
        if positions is not None and out.get("view_rows") is None:
            raise PositionsUnsupportedError()

        return out

    def query_df(self, ns: str, sql: str):
        """A server-side query as a pandas DataFrame."""
        import pandas as pd  # deferred: optional dependency

        res = self.query(ns, sql)
        return pd.DataFrame(res["rows"], columns=res["columns"])
