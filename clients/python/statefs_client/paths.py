"""Names inside a URL path. A namespace, team, index or invitation id goes
into a directory path as ONE segment, whatever it holds: a ``/``, ``?``,
``#`` or ``%`` cannot end the segment.

A name that is empty or only ``.`` or ``..`` is refused before any request:
requests decodes ``%2E`` and then removes dot segments, so no escape can
send such a segment as a name, and an empty one names the route above."""

from __future__ import annotations

from typing import Iterable, List
from urllib.parse import quote

from .errors import StatefsError


def segment(name: str) -> str:
    """``name`` escaped as one path segment (Go: ``url.PathEscape``).
    Raises ``StatefsError`` for "", "." and ".."."""
    if name in ("", ".", ".."):
        raise StatefsError(f"{name!r} cannot be a name in a request path")

    return quote(name, safe="")


def ns_path(ns: str) -> str:
    """``/api/v1/cluster/namespaces/{ns}``, with ``ns`` escaped."""
    return "/api/v1/cluster/namespaces/" + segment(ns)


def kind_list(kinds: Iterable[str]) -> List[str]:
    """``kinds`` as the list to send. One string is refused: as a list it
    would be its letters."""
    if isinstance(kinds, str):
        raise TypeError("kinds must be a list of kinds, not one string")

    return list(kinds)
