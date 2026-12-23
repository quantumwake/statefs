"""Helpers for the sign-in and invitation flows the Go CLI runs
(``statefs login``, ``parley profile create --auth oidc``), so a Python
program can run the same ones:

1. ``Client.providers()`` lists the directory's sign-in providers;
   ``pick_provider`` chooses one.
2. After the sign-in, ``Client.ensure_account()`` answers the account;
   ``account_orgs`` lists its organizations and ``pick_org`` chooses one.
   With none, ``create_org`` or ``redeem_invitation(parse_invitation(text))``.
3. A credential that holds several seats and names none is refused with
   "choose a tenant"; ``choose_tenants`` reads the seats from that error.

Every function here is pure: no network, no state."""

from __future__ import annotations

import json
import re
from enum import Enum
from typing import Any, Dict, List, Optional, Sequence, Tuple

from .errors import NoProviderError, StatefsError

# An invitation code: letters, digits, "_" and "-".
_INVITE_CODE = re.compile(r"^[A-Za-z0-9_-]+$")


class Pick(Enum):
    """What ``pick_org`` decided."""

    NONE = 0  # the account holds no organization yet
    ONE = 1  # the slug pick_org answered
    ASK = 2  # several organizations and nothing chose one


def account_orgs(account: Dict[str, Any]) -> List[Dict[str, Any]]:
    """Every organization the account may act in: its own seats
    (``tenants``), then the provider-mapped ones it does not already hold
    (``mapped_tenants``), sorted by slug. Each is a dict with ``slug`` and
    ``mapped``; a mapped one is a seat the identity provider's claims give.
    Go: ``Account.Orgs``."""
    out = [dict(o, mapped=False) for o in account.get("tenants") or []]
    held = {o.get("slug") for o in out}
    for slug in account.get("mapped_tenants") or []:
        if slug in held:
            continue

        held.add(slug)
        out.append({"slug": slug, "mapped": True})

    return sorted(out, key=lambda o: o.get("slug") or "")


def pick_org(slugs: Sequence[str], asked: str = "", current: str = "") -> Tuple[str, Pick]:
    """Choose among ``slugs``: the one asked for (it must be one of them),
    else ``current`` when it is one of them, else the only one. Several and
    none chosen is ``Pick.ASK``; none at all is ``Pick.NONE``. Raises
    ``StatefsError`` when ``asked`` is not one of them. Go: ``PickOrg``."""
    if asked and asked not in slugs:
        held = "its organizations: " + ", ".join(slugs) if slugs else "it holds none"
        raise StatefsError(f"this account holds no seat in organization {asked!r} ({held})")

    if asked:
        return asked, Pick.ONE

    if not slugs:
        return "", Pick.NONE

    if current and current in slugs:
        return current, Pick.ONE

    if len(slugs) == 1:
        return slugs[0], Pick.ONE

    return "", Pick.ASK


def parse_invitation(text: str) -> str:
    """The code in a pasted invitation link or code, read the way the
    console reads one: the part after ``#`` in a link, or the text itself.
    A link with no ``#<code>`` (cut off when copied) is refused with
    ``StatefsError``. Go: ``ParseInvitation``."""
    t = text.strip()
    code = t
    if "#" in t:
        code = t[t.rindex("#") + 1:].strip()

    is_link = "://" in t or "/" in t
    if is_link and "#" not in t:
        raise StatefsError("that link holds no invitation code (it ends at #<code>; copy the whole link)")

    if not code or not _INVITE_CODE.match(code):
        raise StatefsError("not an invitation link or code")

    return code


def choose_tenants(err: Optional[BaseException]) -> List[str]:
    """The tenants a "choose a tenant" refusal of the token exchange lists
    (the credential holds several seats and named none); [] for any other
    error. Pass one to ``Client(tenant=)``. Go: ``ChooseTenants``."""
    if err is None:
        return []

    for text in (getattr(err, "body", "") or "", str(err)):
        if "choose a tenant" not in text or "{" not in text:
            continue

        try:
            answer = json.loads(text[text.index("{"):])
        except ValueError:
            continue

        if isinstance(answer, dict):
            return [str(m) for m in answer.get("memberships") or []]

    return []


def same_issuer(a: str, b: str) -> bool:
    """Two issuer URLs compared as OpenID discovery does: a trailing slash
    does not count. Go: ``SameIssuer``."""
    return a.rstrip("/") == b.rstrip("/")


def pick_provider(providers: Sequence[Dict[str, Any]], issuer: str = "") -> Dict[str, Any]:
    """Choose from ``Client.providers()``: the one whose issuer is
    ``issuer`` when it is given, else the only one. Several with none named
    is an error that lists them. The chosen provider must carry an issuer
    and a client id. An empty list raises ``NoProviderError``.
    Go: ``PickProvider``."""
    if not providers:
        raise NoProviderError("the directory lists no sign-in provider")

    issuers = ", ".join(p.get("issuer") or "" for p in providers)
    if issuer:
        chosen = next((p for p in providers if same_issuer(p.get("issuer") or "", issuer)), None)
        if chosen is None:
            raise StatefsError(f"the directory does not list issuer {issuer} (it lists {issuers})")
    elif len(providers) > 1:
        raise StatefsError(f"the directory lists several sign-in providers ({issuers}): choose one by its issuer")
    else:
        chosen = providers[0]

    if not chosen.get("issuer") or not chosen.get("client_id"):
        raise StatefsError("the directory listed a sign-in provider with no issuer or client_id")

    return chosen
