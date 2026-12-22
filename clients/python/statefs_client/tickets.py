"""Data-plane grant tickets (RFC-0011, mechanism O-B+).

When the deployment mints tickets, every append/scan to a member carries:

- ``X-Statefs-Ticket``  a short-TTL Ed25519-signed grant (fetched from
  the directory once per namespace per TTL, cached),
- ``X-Statefs-TS`` / ``X-Statefs-Nonce`` / ``X-Statefs-MAC``  an HMAC
  binding this exact request (method, path, body hash, timestamp, nonce)
  to the ticket — both sides derive the MAC key from the ticket's
  signature (HKDF), so no extra secret is ever distributed.

Deployments without minting behave as before: the first probe answers 404
with the text "ticket minting not enabled", and signing stays off for the
client's lifetime. Any other 404 is about one namespace. Pure stdlib crypto
(hashlib/hmac) — mirrors Go's ``pkg/ticket`` byte for byte.
"""

from __future__ import annotations

import base64
import hashlib
import hmac
import json
import secrets
import time
from typing import Dict, List, Optional, Tuple

TICKET_HEADER = "X-Statefs-Ticket"
TS_HEADER = "X-Statefs-TS"
NONCE_HEADER = "X-Statefs-Nonce"
MAC_HEADER = "X-Statefs-MAC"


# The directory's answer when it signs no tickets. The text is part of the
# contract: a 404 for one namespace has another one.
MINTING_OFF = "ticket minting not enabled"

# What Go's HTTP server answers for a path that it does not have.
NO_ROUTE = "404 page not found"


def minting_off(body: str) -> bool:
    """True when a 404 of the ticket route is about the deployment, not about
    the namespace that was asked for."""
    try:
        answer = json.loads(body)
    except ValueError:
        return body.strip() == MINTING_OFF

    return isinstance(answer, dict) and answer.get("error") == MINTING_OFF


def _b64url_decode(part: str) -> bytes:
    """Raw (unpadded) base64url decode."""
    return base64.urlsafe_b64decode(part + "=" * (-len(part) % 4))


def mac_key(raw_ticket: str) -> bytes:
    """Derive the request-MAC key from the ticket's SIGNATURE via
    HKDF-SHA256 (extract + single-block expand, mirroring Go)."""
    sig = _b64url_decode(raw_ticket.split(".", 1)[1])
    prk = hmac.new(b"statefs-ticket-mac-v1", sig, hashlib.sha256).digest()
    return hmac.new(prk, b"mac" + b"\x01", hashlib.sha256).digest()


def sign_headers(raw_ticket: str, method: str, path: str, body: bytes) -> Dict[str, str]:
    """The full ticket header set for one request."""
    ts = int(time.time())
    nonce = secrets.token_hex(8)
    body_hex = hashlib.sha256(body).hexdigest()
    canon = f"{method}\n{path}\n{body_hex}\n{ts}\n{nonce}".encode()
    mac = hmac.new(mac_key(raw_ticket), canon, hashlib.sha256).hexdigest()
    return {
        TICKET_HEADER: raw_ticket,
        TS_HEADER: str(ts),
        NONCE_HEADER: nonce,
        MAC_HEADER: mac,
    }


class TicketCache:
    """Per-namespace ticket cache with a 30s refresh margin."""

    def __init__(self) -> None:
        self.disabled = False  # directory answered "minting not enabled"
        # ns -> (raw, exp unix, kinds). kinds is the answer's list of row
        # kinds (RFC-0035): None = no rules, [] = no kind is allowed.
        self._by_ns: Dict[str, Tuple[str, int, Optional[List[str]]]] = {}

    def get(self, ns: str) -> Optional[str]:
        """A still-live cached ticket, or None."""
        entry = self._by_ns.get(ns)
        if entry and time.time() < entry[1] - 30:
            return entry[0]

        return None

    def entry(self, ns: str) -> Optional[Tuple[str, int, Optional[List[str]]]]:
        """The whole cached entry (ticket, expiry, kinds) in one read, or
        None when there is none."""
        return self._by_ns.get(ns)

    def kinds(self, ns: str) -> Optional[List[str]]:
        """The kinds that came with the cached ticket."""
        entry = self._by_ns.get(ns)
        return entry[2] if entry else None

    def put(self, ns: str, raw: str, exp: int, kinds: Optional[List[str]] = None) -> None:
        self._by_ns[ns] = (raw, exp, kinds)

    def drop(self, ns: str) -> None:
        """Forget a refused ticket (revoked / expired mid-TTL)."""
        self._by_ns.pop(ns, None)
