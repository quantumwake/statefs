"""Sign-in, enrollment, invitations and the account routes (RFC-0031).

A person who signs in through an identity provider is an ACCOUNT. It acts
only inside an organization (a tenant) it holds a seat in. The account
routes take the provider's ``id_token`` as the bearer, never an acting
token. A directory without accounts raises ``NoAccountsError``."""

from __future__ import annotations

from typing import Any, Dict, List, Optional, Tuple
from urllib.parse import quote

from .errors import (
    DirectoryError,
    NoAccountsError,
    NoProvidersRouteError,
    PassphraseRequiredError,
    StatefsError,
    printable,
)

# What GET /auth/providers may answer, at most.
PROVIDERS_BODY_CAP = 64 << 10


class AccountsMixin:
    """``Client`` inherits it; it uses the client's ``_request``,
    ``_directory``, ``_json``, ``_bearer`` and ``credentials``."""

    # ── enrollment ─────────────────────────────────────────────────────

    def _post_enrollment(self, body: Dict[str, Any]) -> Dict[str, Any]:
        """``POST /auth/enroll``. No credential of the caller is sent and no
        redirect is followed. A missing passphrase is its own error."""
        resp = self._request("POST", self.directory, "/auth/enroll", auth="enrollment", json=body)
        self._refuse_redirect(resp)
        if resp.status_code >= 400 and _code(resp) == "passphrase_required":
            raise PassphraseRequiredError(f"HTTP {resp.status_code}: {printable(resp.text[:200])}")

        return self._json(resp)

    def enroll(
        self,
        token: str,
        public_key: str,
        alg: str = "",
        label: str = "",
        caps: Optional[List[str]] = None,
    ) -> Dict[str, Any]:
        """Spend an ``en_`` token to register a public key
        (``POST /auth/enroll``). Answers the authenticator record. An
        ``in_`` invitation needs a proof of possession: use ``redeem``."""
        if not token or not public_key:
            raise StatefsError("enroll needs a token and a public key")

        if token.startswith("in_"):
            raise StatefsError("an invitation needs a proof of possession: use redeem")

        body: Dict[str, Any] = {"token": token, "public_key": public_key, "label": label}
        if alg:
            body["alg"] = alg

        if caps is not None:
            body["caps"] = caps

        return self._post_enrollment(body).get("authenticator") or {}

    def register_public_key(
        self,
        username: str,
        public_key: str,
        alg: str = "",
        label: str = "",
        caps: Optional[List[str]] = None,
    ) -> Dict[str, Any]:
        """Add a public key to the acting identity
        (``POST /api/v1/tenant/authenticators``). ``username`` "" means
        yourself; an admin may name another member."""
        if not public_key:
            raise StatefsError("register needs a public key")

        body: Dict[str, Any] = {"kind": "public_key", "public_key": public_key, "alg": alg, "label": label}
        if username:
            body["username"] = username

        if caps is not None:
            body["caps"] = caps

        return self._directory("POST", "/api/v1/tenant/authenticators", json=body)

    def whoami(self) -> Dict[str, Any]:
        """Present the durable credential once (``POST /auth/token``) and
        answer the seat it opens: ``tenant``, ``memberships``, ``claims``,
        ``expires_in``. Nothing is cached and the token is left out."""
        if not self.credentials.configured():
            raise StatefsError("whoami needs a credential: an api key, a key file, a password or an id token")

        resp = self._request("POST", self.directory, "/auth/token", auth="enrollment",
                             json=self.credentials.exchange_body())
        self._refuse_redirect(resp)
        out = self._json(resp)
        out.pop("token", None)
        return out

    def providers(self) -> List[Dict[str, Any]]:
        """The sign-in providers the directory lists
        (``GET /auth/providers``): ``issuer``, ``client_id``, ``label``,
        ``scope``. No credential is sent."""
        resp = self._request("GET", self.directory, "/auth/providers", auth="enrollment")
        if resp.status_code == 404:
            raise NoProvidersRouteError("the directory does not list sign-in providers (an older statefs)")

        if resp.status_code != 200:
            raise StatefsError(f"sign-in providers: HTTP {resp.status_code}: {printable(resp.text[:200])}")

        if len(resp.content) > PROVIDERS_BODY_CAP:
            raise StatefsError("sign-in providers: the answer is too large")

        try:
            return resp.json().get("providers") or []
        except (ValueError, AttributeError) as e:
            raise StatefsError(f"sign-in providers: the answer is not a provider list: {e}") from e

    # ── tenant invitations (machines and agents) ───────────────────────

    def mint_invitation(
        self,
        kind: str = "",
        caps: Optional[List[str]] = None,
        name_prefix: str = "",
        uses: Optional[int] = None,
        ttl_seconds: int = 0,
        ephemeral: bool = False,
        ephemeral_seconds: int = 0,
        sponsor: str = "",
        sponsor_access: str = "",
        labels: Optional[Dict[str, str]] = None,
    ) -> Tuple[str, str, Dict[str, Any]]:
        """Make an ``in_`` invitation (``POST /api/v1/tenant/invitations``,
        admin with ``manage``). Answers ``(token, enroll_url, invitation)``;
        the token is shown once. ``uses`` None means 1, and 0 means
        unlimited until expiry."""
        policy = {
            "kind": kind, "caps": caps, "name_prefix": name_prefix, "ttl_seconds": ttl_seconds,
            "ephemeral": ephemeral, "ephemeral_seconds": ephemeral_seconds, "sponsor": sponsor,
            "sponsor_access": sponsor_access, "labels": labels,
        }
        body: Dict[str, Any] = {k: v for k, v in policy.items() if v}
        if uses is not None:
            body["uses"] = uses

        out = self._directory("POST", "/api/v1/tenant/invitations", json=body)
        return out.get("token", ""), out.get("enroll_url", ""), out.get("invitation") or {}

    def invitations(self) -> List[Dict[str, Any]]:
        """This tenant's invitations, never their tokens
        (``GET /api/v1/tenant/invitations``)."""
        return self._directory("GET", "/api/v1/tenant/invitations").get("invitations") or []

    def revoke_invitation(self, invitation_id: str) -> None:
        """End further redemptions
        (``DELETE /api/v1/tenant/invitations/{id}``). Identities already
        created stay."""
        self._directory("DELETE", f"/api/v1/tenant/invitations/{quote(invitation_id, safe='')}")

    # ── accounts (people) ──────────────────────────────────────────────

    def ensure_account(self) -> Dict[str, Any]:
        """The signed-in person's account, created on first use where
        sign-up is open (``POST /api/v1/account``)."""
        return self._account_call("POST", "/api/v1/account")

    def read_account(self) -> Dict[str, Any]:
        """The account as it is, never created
        (``GET /api/v1/account``)."""
        return self._account_call("GET", "/api/v1/account")

    def create_org(self, display_name: str, slug: str = "") -> Dict[str, Any]:
        """A new organization with this account as its admin
        (``POST /api/v1/account/tenants``). ``slug`` "" lets the directory
        make one from the name."""
        body = {"display_name": display_name}
        if slug:
            body["slug"] = slug

        return self._account_call("POST", "/api/v1/account/tenants", body).get("tenant") or {}

    def redeem_invitation(self, code: str) -> Dict[str, Any]:
        """Take a seat in the invitation's organization
        (``POST /api/v1/account/invitations/redeem``)."""
        out = self._account_call("POST", "/api/v1/account/invitations/redeem", {"token": code})
        return out.get("tenant") or {}

    def invite_person(self, email: str = "", admin: bool = False, uses: int = 0) -> Dict[str, Any]:
        """Invite a person into the acting tenant
        (``POST /api/v1/tenant/person-invitations``, an admin seat's acting
        token). The answer holds ``code``, the secret, shown once.
        ``email`` "" lets anyone with the code redeem it."""
        bearer = self._bearer()
        if not bearer:
            raise StatefsError("invite_person needs an admin seat's credential (an acting token)")

        body: Dict[str, Any] = {"admin": admin}
        if email:
            body["email"] = email

        if uses > 0:
            body["uses"] = uses

        out = self._bearer_call("POST", "/api/v1/tenant/person-invitations", bearer, body)
        return dict(out.get("invitation") or {}, code=out.get("token", ""))

    def _account_call(self, method: str, path: str, body: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
        """One account route, with a current ``id_token`` as the bearer."""
        if not self.credentials.uses_id_token():
            raise StatefsError("the account routes need an identity provider sign-in (an id_token)")

        return self._bearer_call(method, path, self.credentials.fresh_id_token(), body)

    def _bearer_call(self, method: str, path: str, bearer: str, body: Optional[Dict[str, Any]]) -> Dict[str, Any]:
        """One directory call that carries ``bearer`` and nothing else."""
        resp = self._request(method, self.directory, path, auth="enrollment",
                             headers={"Authorization": "Bearer " + bearer}, json=body)
        if resp.status_code >= 300:
            _refuse(resp)

        return resp.json() if resp.content else {}


def _code(resp) -> str:
    """The machine code of a refusal body, or ""."""
    try:
        return resp.json().get("code") or ""
    except (ValueError, AttributeError):
        return ""


def _refuse(resp) -> None:
    """Raise what an account route's refusal means. A 404 or 405 with no
    code is a route the directory does not have."""
    try:
        e = resp.json()
        code, message, signup = e.get("code") or "", e.get("error") or "", e.get("signup") or ""
    except (ValueError, AttributeError):
        code = message = signup = ""

    if (resp.status_code in (404, 405) and not code) or code == "accounts_disabled":
        raise NoAccountsError("this directory has no accounts")

    err = DirectoryError(resp.status_code, code, message or resp.text.strip()[:200], signup)
    err.body = resp.text[:8 << 10]
    raise err
