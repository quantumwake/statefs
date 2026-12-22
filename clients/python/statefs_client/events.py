"""The live tail (RFC-0025): ``GET /api/v1/state/{ns}/events``.

``scan`` ends at the head. ``events`` does not: it delivers rows as they
are appended. As in the Go client, reconnection is the CALLER's job. A
stream ends by itself every few minutes, when its ticket expires. Open
another one from ``stream.position``."""

from __future__ import annotations

import json
from typing import Any, Callable, Dict, Iterator, List, Optional, Tuple
from urllib.parse import urlencode

import requests
import urllib3

from .errors import EventsUnsupportedError, StatefsError, printable
from .tickets import sign_headers

# The longest silence before a read fails. A member sends a heartbeat
# every 15 seconds, so this only ends a dead connection.
EVENTS_READ_TIMEOUT = 60.0
_CHUNK = 64 << 10


class EventStream:
    """One live tail. Iterate it once; each item is ``(offset, records)``.

    ``position`` is where the next stream resumes. It moves past a batch
    when you ask for the next item, so a batch you did not finish is
    delivered again (at least once)."""

    def __init__(self, client, ns: str, start: int, batch: int, member_url: Optional[str],
                 on_end: Optional[Callable[[str, Dict[str, Any]], None]], timeout: float,
                 read_mode: Optional[str] = None, at_least: int = 0):
        self.position = max(0, start)
        self._client = client
        self._ns = ns
        self._batch = batch
        self._member_url = member_url
        self._on_end = on_end
        self._timeout = timeout
        self._read_mode = read_mode
        self._at_least = at_least
        self._items = self._run()

    def __iter__(self) -> Iterator[Tuple[int, List[Dict[str, Any]]]]:
        return self._items

    def __next__(self) -> Tuple[int, List[Dict[str, Any]]]:
        return next(self._items)

    def __enter__(self) -> "EventStream":
        return self

    def __exit__(self, *_) -> None:
        self.close()

    def close(self) -> None:
        """End the stream and release its connection."""
        self._items.close()

    def _connect(self) -> requests.Response:
        """Open the stream. A read ticket signs it, as for a paged read.
        With no ``member_url`` the directory is asked again each time, and
        ``read_mode`` picks the member."""
        c, ns = self._client, self._ns
        base = self._member_url or c._read_base(ns, self._read_mode, self._at_least, refresh=True)
        path = f"/api/v1/state/{ns}/events"
        query: Dict[str, int] = {"from": self.position}
        if self._batch > 0:
            query["batch"] = self._batch

        headers = {"Accept": "text/event-stream", "Cache-Control": "no-cache", "Accept-Encoding": "identity"}
        raw = c._grant_ticket(ns, "read")
        if raw:
            headers.update(sign_headers(raw, "GET", path, b""))

        resp = c._request("GET", base.rstrip("/"), f"{path}?{urlencode(query)}", auth="none",
                          headers=headers, stream=True, timeout=self._timeout)
        if resp.status_code == 200:
            return resp

        with resp:
            if resp.status_code == 404:
                raise EventsUnsupportedError("this member does not serve a live tail")

            # A namespace that moved to another group: the next connect
            # asks the directory again and gets a new ticket.
            if c._wrong_group(resp):
                c._forget_owner(ns)

            c._json(resp)  # raises the mapped error
            raise StatefsError(f"live tail: HTTP {resp.status_code}")

    def _run(self) -> Iterator[Tuple[int, List[Dict[str, Any]]]]:
        resp = self._connect()
        with resp:
            for ident, event, data in _frames(resp):
                if event == "rows":
                    offset, records = _rows(data)
                    yield offset, records
                    self.position = _resume(ident, offset + len(records))
                    continue

                if event in ("expired", "moved", "error"):
                    self._end(event, _object(data))
                    return

                # head, or an event this client does not know: skip it

    def _end(self, event: str, info: Dict[str, Any]) -> None:
        """The last frame. ``expired`` and ``moved`` end the stream cleanly;
        ``error`` raises with the member's code."""
        head = info.get("head")
        # A truncated namespace has a head below this position. Resume there.
        if event == "moved" and isinstance(head, int) and head < self.position:
            self.position = head

        if event == "moved" and info.get("reason") == "wrong_group":
            self._client._forget_owner(self._ns)

        if self._on_end:
            self._on_end(event, info)

        if event != "error":
            return

        if not info.get("code"):
            raise StatefsError("live tail: the member ended the stream")

        raise StatefsError(f"live tail: {printable(str(info.get('message', '')))} ({printable(str(info['code']))})")


def _rows(data: str) -> Tuple[int, List[Dict[str, Any]]]:
    try:
        payload = json.loads(data)
        return int(payload.get("offset", 0)), payload.get("records") or []
    except (ValueError, TypeError, AttributeError) as e:
        raise StatefsError(f"live tail: unreadable rows event: {e}") from e


def _resume(ident: str, counted: int) -> int:
    """The frame's id is the member's word on where to resume."""
    try:
        return int(ident)
    except ValueError:
        return counted


def _object(data: str) -> Dict[str, Any]:
    try:
        value = json.loads(data)
    except ValueError:
        return {}

    return value if isinstance(value, dict) else {}


def _chunks(resp: requests.Response) -> Iterator[bytes]:
    """The body as it arrives. ``iter_content`` with a size would wait to
    fill it, which holds rows back on a live stream."""
    read1 = getattr(resp.raw, "read1", None)
    if read1 is None:  # urllib3 1.x
        yield from resp.iter_content(None if getattr(resp.raw, "chunked", False) else 1)
        return

    while True:
        chunk = read1(_CHUNK)
        if not chunk:
            return

        yield chunk


def _frames(resp: requests.Response) -> Iterator[Tuple[str, str, str]]:
    """``(id, event, data)`` for each complete frame. A frame cut before its
    blank line is dropped."""
    pending = b""
    ident = event = data = ""
    try:
        for chunk in _chunks(resp):
            *lines, pending = (pending + chunk).split(b"\n")
            for raw in lines:
                line = raw.rstrip(b"\r").decode("utf-8", errors="replace")
                if not line:
                    yield ident, event, data
                    ident = event = data = ""
                    continue

                name, sep, value = line.partition(":")
                if not sep:
                    continue

                if name == "id":
                    ident = value.strip()
                elif name == "event":
                    event = value.strip()
                elif name == "data":
                    data += value.strip()
    except (requests.RequestException, urllib3.exceptions.HTTPError, OSError) as e:
        raise StatefsError(f"live tail: the stream was cut: {e}") from e


class EventsMixin:
    """``Client`` inherits it."""

    def events(
        self,
        ns: str,
        start: int = 0,
        batch: int = 0,
        member_url: Optional[str] = None,
        on_end: Optional[Callable[[str, Dict[str, Any]], None]] = None,
        timeout: float = EVENTS_READ_TIMEOUT,
        read_mode: Optional[str] = None,
        at_least: int = 0,
    ) -> EventStream:
        """Follow ``ns`` from position ``start``, yielding
        ``(offset, records)`` as rows land
        (``GET /api/v1/state/{ns}/events``).

        ``batch`` is the most rows per item (0 = the member's default).
        ``on_end(event, data)`` is told which frame ended the stream:
        ``expired``, ``moved`` or ``error``. Iteration ends cleanly on
        ``expired`` and ``moved``; call ``events`` again from
        ``stream.position`` to go on. ``EventsUnsupportedError`` means the
        member serves no live tail: use ``scan``.

        ``read_mode`` and ``at_least`` let a replica serve the tail, as for
        ``scan``; ``member_url`` names the member outright (Go's
        ``memberURL``)."""
        return EventStream(self, ns, start, batch, member_url, on_end, timeout, read_mode, at_least)
