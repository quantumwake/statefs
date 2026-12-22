"""Credentials (RFC-0011 §12.2 / §12.4): the SDK holds ONE authenticator —
a token from your identity provider, an api key, a person's password, or an
identity file whose private key never leaves this machine — and exchanges
it at the directory for short-lived per-tenant ACTING TOKENS, refreshed
invisibly before expiry. No refresh tokens: re-exchange IS the refresh.

An identity provider token is the one authenticator that is not durable:
the directory caps the acting token at that token's own expiry, so each
refresh needs a fresh one. ``id_token_command`` is how a long-running
client gets one: the command runs on every exchange and prints a current
token (your SSO tool, a cloud CLI, or ``statefs-localdev-idp -mint`` for
local development). ``id_token_source`` is the same in process: a callable
that answers a current token, with no shell (Go: ``IDTokenSource``).

Resolution ladder (boto3-style; first hit wins):

1. explicit ``Client(id_token=)`` / ``Client(id_token_source=)`` /
   ``Client(id_token_command=)`` /
   ``Client(api_key=)`` / ``Client(username=, password=)`` /
   ``Client(key_file=)``
2. environment: ``STATEFS_ID_TOKEN`` | ``STATEFS_ID_TOKEN_COMMAND`` |
   ``STATEFS_API_KEY`` | ``STATEFS_KEY_FILE`` |
   ``STATEFS_PRIVATE_KEY`` (inline identity-file JSON, for CI) + ``STATEFS_TENANT``
3. the default identity file, ``~/.statefs/identity`` (never for a client
   that holds a cluster token)

The identity file is one small JSON document shared byte-for-byte with the
Go SDK: ``{"username", "alg", "private_key" (b64 seed), "public_key" (b64)}``.
Signing an assertion needs Ed25519 — ``pip install statefs-client[keypair]``
(the ``cryptography`` package); api-key and password flows stay stdlib-only.
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import secrets
import subprocess
import time
from dataclasses import dataclass, field, fields
from typing import Any, Callable, Dict, Optional

ASSERTION_AUDIENCE = "statefs/token"
DEFAULT_IDENTITY_PATH = os.path.join(os.path.expanduser("~"), ".statefs", "identity")


@dataclass
class IdentityFile:
    """The on-disk client identity (private key born here, never leaves)."""

    username: str
    alg: str
    private_key: str = field(repr=False)  # base64 32-byte seed; never in repr
    public_key: str  # base64 32-byte raw public key
    directory: str = ""  # the installation this key enrolled with (statefs enroll <url>)

    @classmethod
    def generate(cls, username: str) -> "IdentityFile":
        """Mint a fresh Ed25519 identity (``statefs-client keygen``)."""
        from cryptography.hazmat.primitives import serialization
        from cryptography.hazmat.primitives.asymmetric import ed25519

        priv = ed25519.Ed25519PrivateKey.generate()
        seed = priv.private_bytes(serialization.Encoding.Raw, serialization.PrivateFormat.Raw,
                                  serialization.NoEncryption())
        pub = priv.public_key().public_bytes(serialization.Encoding.Raw, serialization.PublicFormat.Raw)
        return cls(username=username, alg="ed25519",
                   private_key=base64.b64encode(seed).decode(), public_key=base64.b64encode(pub).decode())

    @classmethod
    def read(cls, path: str) -> "IdentityFile":
        with open(path) as f:
            return cls.parse(f.read())

    @classmethod
    def parse(cls, raw: str) -> "IdentityFile":
        d = json.loads(raw)
        return cls(username=d["username"], alg=d.get("alg", "ed25519"),
                   private_key=d["private_key"], public_key=d.get("public_key", ""),
                   directory=d.get("directory", ""))

    def write(self, path: str) -> None:
        """Persist with owner-only permissions."""
        os.makedirs(os.path.dirname(path) or ".", mode=0o700, exist_ok=True)
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        # The mode on os.open applies only when the file is CREATED; a
        # rewrite of an existing file kept whatever mode it had, including
        # a world-readable one (OPS-5 / SR-38). The
        # private key is in this file: owner-only, every time.
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "w") as f:
            json.dump({"username": self.username, "alg": self.alg,
                       "private_key": self.private_key, "public_key": self.public_key}, f, indent=2)
            f.write("\n")

    def sign_assertion(self) -> str:
        """base64url(json{sub, aud, iat, nonce}).base64url(sig) — the
        public_key authenticator's proof, verified by the directory against
        the registered key."""
        if self.alg != "ed25519":
            raise ValueError(f"unsupported alg {self.alg!r}")

        try:
            from cryptography.hazmat.primitives.asymmetric import ed25519
        except ImportError as e:  # pragma: no cover
            raise RuntimeError("keypair auth needs the [keypair] extra: pip install statefs-client[keypair]") from e

        priv = ed25519.Ed25519PrivateKey.from_private_bytes(base64.b64decode(self.private_key))
        body = json.dumps({"sub": self.username, "aud": ASSERTION_AUDIENCE, "iat": int(time.time()),
                           "nonce": secrets.token_hex(8)}, separators=(",", ":")).encode()
        sig = priv.sign(body)
        return _b64url(body) + "." + _b64url(sig)

    def invitation_proof(self, token: str) -> str:
        """base64url(ed25519(SHA-256(token) || public key)) — the ``proof``
        field an INVITATION redemption demands at ``POST /auth/enroll``
        (docs/cluster/ENROLLMENT.md §7).

        A member-bound ``en_`` token is single-use and short-lived, so the
        secret alone is proof enough. An ``in_`` invitation may be reusable
        and live a month, so the key must speak for itself: signing over
        both the token and the key makes the proof useless for any other
        key, and the key useless without the token."""
        if self.alg != "ed25519":
            raise ValueError(f"unsupported alg {self.alg!r}")

        try:
            from cryptography.hazmat.primitives.asymmetric import ed25519
        except ImportError as e:  # pragma: no cover
            raise RuntimeError("keypair auth needs the [keypair] extra: pip install statefs-client[keypair]") from e

        priv = ed25519.Ed25519PrivateKey.from_private_bytes(base64.b64decode(self.private_key))
        message = hashlib.sha256(token.encode()).digest() + base64.b64decode(self.public_key)
        return _b64url(priv.sign(message))


def _b64url(b: bytes) -> str:
    return base64.urlsafe_b64encode(b).rstrip(b"=").decode()


@dataclass
class Credentials:
    """The durable authenticator the client exchanges. Empty = none
    (operator/dev flows: cluster token only, no tickets)."""

    id_token: Optional[str] = None  # a token from your identity provider (OIDC JWT)
    id_token_command: Optional[str] = None  # a shell command printing a current token; run on every exchange
    api_key: Optional[str] = None
    username: Optional[str] = None
    password: Optional[str] = None
    key_file: Optional[str] = None
    identity: Optional[IdentityFile] = None
    tenant: Optional[str] = None  # acting tenant; required when in several
    # Last, so a caller that passes the fields above by position is unchanged.
    id_token_source: Optional[Callable[[], str]] = None  # answers a current token in process; asked on every exchange

    # Fields that hold a secret, or a command that may hold one. repr shows
    # only whether each is set, so a log line or a traceback of a
    # Credentials never prints it.
    _SECRET_FIELDS = ("id_token", "id_token_command", "api_key", "password", "identity")

    def __repr__(self) -> str:
        shown = []
        for f in fields(self):
            value = getattr(self, f.name)
            hidden = f.name in self._SECRET_FIELDS and value is not None
            shown.append(f"{f.name}=<set>" if hidden else f"{f.name}={value!r}")

        return f"Credentials({', '.join(shown)})"

    def configured(self) -> bool:
        return bool(self.uses_id_token() or self.api_key
                    or (self.username and self.password) or self.key_file or self.identity)

    @classmethod
    def from_env(cls, default_file: bool = True) -> "Credentials":
        """Rungs 2 and 3 of the ladder. ``default_file=False`` skips rung 3,
        the default identity file: an operator client (a cluster token) must
        not sign in as the person whose key sits in this home folder."""
        c = cls(id_token=os.environ.get("STATEFS_ID_TOKEN") or None,
                id_token_command=os.environ.get("STATEFS_ID_TOKEN_COMMAND") or None,
                api_key=os.environ.get("STATEFS_API_KEY") or None,
                key_file=os.environ.get("STATEFS_KEY_FILE") or None,
                tenant=os.environ.get("STATEFS_TENANT") or None)
        inline = os.environ.get("STATEFS_PRIVATE_KEY")
        if inline:
            c.identity = IdentityFile.parse(inline)

        if c.configured() or not default_file:
            return c

        if os.path.exists(DEFAULT_IDENTITY_PATH):
            c.key_file = DEFAULT_IDENTITY_PATH

        return c

    def exchange_body(self) -> Dict[str, Any]:
        """The /auth/token request, in precedence order: identity provider
        token → identity file (signed assertion) → api key → password."""
        body: Dict[str, Any] = {}
        if self.tenant:
            body["tenant"] = self.tenant

        if self.uses_id_token():
            body["id_token"] = self.fresh_id_token()
            return body

        ident = self.identity
        if ident is None and self.key_file:
            ident = IdentityFile.read(self.key_file)

        if ident is not None:
            body["assertion"] = ident.sign_assertion()
        elif self.api_key:
            body["api_key"] = self.api_key
        elif self.username and self.password:
            body["username"], body["password"] = self.username, self.password
        else:
            raise ValueError("no credentials configured")

        return body

    def uses_id_token(self) -> bool:
        """Whether an identity provider token is configured."""
        return bool(self.id_token or self.id_token_source or self.id_token_command)

    def fresh_id_token(self) -> str:
        """The identity provider token: ``id_token`` as given, else
        ``id_token_source``'s answer, else one run of ``id_token_command``.
        All pass the same checks, and the token never appears in an error."""
        if self.id_token:
            return _check_id_token(self.id_token, "STATEFS_ID_TOKEN / id_token")

        if self.id_token_source:
            try:
                token = self.id_token_source()
            except Exception as e:
                raise ValueError(f"id token source failed: {type(e).__name__}: {e}") from e

            if not isinstance(token, str):
                raise ValueError("the id token source must answer a str")

            return _check_id_token(token, "the id token source's answer")

        return _check_id_token(_run_id_token_command(self.id_token_command or ""),
                               "the id token command's output")


def _check_id_token(raw: str, source: str) -> str:
    """Trim the token; refuse an empty one or one with inner whitespace."""
    token = raw.strip()
    if not token:
        raise ValueError(f"{source} is empty")

    if any(ch in token for ch in " \t\r\n"):
        raise ValueError(f"{source} must be exactly one token")

    return token


def _drain(stream, cap: int, sink: list, overflow: list) -> None:
    """Read a pipe to its end, keeping at most ``cap`` bytes; note in
    ``overflow`` when anything past the cap was dropped."""
    kept = 0
    while True:
        chunk = stream.read(8192)
        if not chunk:
            return

        room = cap - kept
        if len(chunk) > room:
            overflow.append(True)
            chunk = chunk[:max(room, 0)]

        if chunk:
            sink.append(chunk)
            kept += len(chunk)


def _run_id_token_command(command: str) -> str:
    """One bounded run of the command: the timeout covers the shell and every
    child it started (its own process group), output is capped while it is
    read, and a child left holding the output after the shell exits is an
    error, the same as in the Go client."""
    import signal
    import threading

    proc = subprocess.Popen(["/bin/sh", "-c", command], stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                            stdin=subprocess.DEVNULL, start_new_session=True)
    out, err, out_over, err_over = [], [], [], []
    readers = [threading.Thread(target=_drain, args=(proc.stdout, ID_TOKEN_MAX_BYTES, out, out_over), daemon=True),
               threading.Thread(target=_drain, args=(proc.stderr, 1024, err, err_over), daemon=True)]
    for r in readers:
        r.start()

    def kill_group() -> None:
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass

    deadline = time.monotonic() + ID_TOKEN_COMMAND_TIMEOUT
    try:
        proc.wait(timeout=ID_TOKEN_COMMAND_TIMEOUT)
    except subprocess.TimeoutExpired:
        kill_group()
        proc.wait()
        raise ValueError(f"id token command did not finish within {ID_TOKEN_COMMAND_TIMEOUT}s") from None

    for r in readers:
        r.join(timeout=max(0.0, min(ID_TOKEN_WAIT_DELAY, deadline - time.monotonic())))

    if any(r.is_alive() for r in readers):
        kill_group()
        raise ValueError("id token command left a background process holding its output")

    if proc.returncode != 0:
        msg = b"".join(err).decode(errors="replace").strip()
        raise ValueError(f"id token command failed (exit {proc.returncode}): {msg}")

    if out_over:
        raise ValueError("id token command printed more than a token")

    return b"".join(out).decode(errors="replace")


# One run of id_token_command; a sign-in tool that needs a person should be
# run once beforehand and cache its token, so the command answers quickly.
ID_TOKEN_COMMAND_TIMEOUT = 30
# What id_token_command may print; a JWT is a few KiB.
ID_TOKEN_MAX_BYTES = 64 << 10
# How long to wait, after the shell exits, for children still holding its output.
ID_TOKEN_WAIT_DELAY = 2.0
