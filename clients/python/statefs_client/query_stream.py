"""Streamed query answers and exports from the tenant's query service.

``Client.query`` answers the JSON shape in one piece, at most the
service's result size (16 MiB by default). These two methods are for
the cases that do not fit it:

* ``query_rows`` asks for NDJSON and yields each row as a dict while the
  response arrives, so the rows are never all in memory.
* ``export`` writes the rows of the same SQL to a Parquet file. The
  service sends the file while DuckDB writes it. The file is written to
  ``<path>.partial`` and renamed to ``path`` only when it is complete.

The service answers both with the same refusals as ``query`` (a size
refusal is HTTP 413, ``TooLargeError``).
"""

from __future__ import annotations

import json
import os
from typing import Any, Callable, Dict, Iterator, List, Optional, Sequence, Tuple

import requests
import urllib3

from .errors import ExportCutError, PositionsUnsupportedError, StatefsError

# The four bytes a Parquet file starts and ends with.
PARQUET_MAGIC = b"PAR1"

# How much of an export is read per write.
EXPORT_CHUNK = 1 << 20

# Position ranges of a query: (from, to), both ends included.
Positions = Sequence[Tuple[int, int]]


def query_body(ns: str, sql: str, filter: Optional[Dict[str, Any]], positions: Optional[Positions]) -> Dict[str, Any]:
    """The request body that a query, its NDJSON form and an export share.
    An empty ``positions`` is sent, and the service refuses it: a caller
    that computed no range must not get every row."""
    body: Dict[str, Any] = {"namespace": ns, "sql": sql}
    if filter:
        body["filter"] = filter

    if positions is not None:
        ranges: List[List[int]] = [list(r) for r in positions]
        body["positions"] = ranges

    return body


def _view_rows(resp: requests.Response, positions: Optional[Positions]) -> Optional[int]:
    """``view_rows`` from the headers of a streamed answer, or None. Raises
    ``PositionsUnsupportedError`` when positions were sent and the header is
    not there, before a row or a byte is passed on."""
    rows = resp.headers.get("Statefs-View-Rows")
    if rows and rows.isdigit():
        return int(rows)

    if positions is not None:
        raise PositionsUnsupportedError()

    return None


class QueryStreamMixin:
    """The streamed query surface. ``Client`` inherits it; it uses the
    client's ``_authed``, ``_json``, ``query_endpoint`` and
    ``_query_url``."""

    def _query_base(self) -> str:
        """The tenant's query service URL, resolved once."""
        if not self._query_url:
            self._query_url = self.query_endpoint()["url"].rstrip("/")

        return self._query_url

    def query_rows(self, ns: str, sql: str, filter: Optional[Dict[str, Any]] = None,
                   positions: Optional[Positions] = None) -> Iterator[Dict[str, Any]]:
        """Run read-only SQL server-side and yield each row as a dict, in
        order, as the NDJSON answer arrives. Keys follow the column order.
        The size limit is the same as ``query``'s; use ``export`` for more.
        ``positions`` is as in ``query``.
        """
        body = query_body(ns, sql, filter, positions)
        body["format"] = "ndjson"
        resp = self._authed("POST", self._query_base(), "/api/v1/query", auth="bearer", json=body,
                             headers={"Accept": "application/x-ndjson"}, stream=True)
        with resp:
            if resp.status_code != 200:
                self._json(resp)  # raises the refusal

            _view_rows(resp, positions)
            _whole_body(resp)
            try:
                for line in resp.iter_lines():
                    if line:
                        yield json.loads(line)
            except (requests.RequestException, urllib3.exceptions.HTTPError) as e:
                raise StatefsError(f"the query answer was cut: {e}") from e

    def export(
        self,
        ns: str,
        sql: str,
        path: str,
        filter: Optional[Dict[str, Any]] = None,
        progress: Optional[Callable[[int], None]] = None,
        timeout: Optional[float] = 600.0,
        positions: Optional[Positions] = None,
    ) -> Dict[str, Any]:
        """Export the rows of read-only SQL to a Parquet file at ``path``.

        The service writes the file with no row cap; its size is capped
        by the service (QUERY_MAX_EXPORT_BYTES, 1 GiB by default) and by
        its free disk. ``progress`` is called with the bytes received so
        far. ``timeout`` is the longest wait for the next bytes, in
        seconds: a sorted export sends nothing until the sort is done.
        ``positions`` is as in ``query``.

        The service reads the rows with the sign-in token of the call, and
        nothing can renew that token during the export: call ``drop_token``
        first when the export can be long.

        Returns ``{"path", "bytes", "rows", "view_rows",
        "types_from_sample"}``; ``rows`` is None when the response carried
        no row count, and ``view_rows`` is None without ``positions``. Raises ``StatefsError`` when the
        export failed or was cut, and leaves no file at ``path`` then.
        """
        resp = self._authed("POST", self._query_base(), "/api/v1/query/export", auth="bearer",
                             json=query_body(ns, sql, filter, positions), stream=True, timeout=timeout)
        partial = path + ".partial"
        with resp:
            if resp.status_code != 200:
                self._json(resp)  # raises the refusal

            view_rows = _view_rows(resp, positions)
            received = _receive(resp, partial, progress)

        os.replace(partial, path)
        rows = resp.headers.get("Statefs-Export-Rows")
        return {
            "path": path,
            "bytes": received,
            "rows": int(rows) if rows else None,
            "view_rows": view_rows,
            "types_from_sample": resp.headers.get("Statefs-Types-From-Sample") == "true",
        }


def _whole_body(resp: requests.Response) -> None:
    """Make a body shorter than its Content-Length an error. urllib3 2.x
    does this by default; urllib3 1.x, which ``requests>=2.28`` still
    allows, ends such a body quietly unless asked, and a cut answer would
    then read as a whole one."""
    if hasattr(resp.raw, "enforce_content_length"):
        resp.raw.enforce_content_length = True


def _receive(resp: requests.Response, partial: str, progress: Optional[Callable[[int], None]]) -> int:
    """Write the response body to ``partial`` and check it is a whole
    Parquet file. Removes ``partial`` and raises ``ExportCutError`` on any
    failure."""
    _whole_body(resp)
    received = 0
    tail = b""
    try:
        with open(partial, "wb") as out:
            for chunk in resp.iter_content(EXPORT_CHUNK):
                out.write(chunk)
                received += len(chunk)
                tail = (tail + chunk)[-len(PARQUET_MAGIC):]
                if progress:
                    progress(received)
    except (requests.RequestException, urllib3.exceptions.HTTPError, OSError) as e:
        _remove(partial)
        raise ExportCutError(f"the export was cut after {received} bytes: {e}") from e

    if received < 2 * len(PARQUET_MAGIC) or tail != PARQUET_MAGIC:
        _remove(partial)
        raise ExportCutError(f"the export ended after {received} bytes without its Parquet footer; it is not complete")

    return received


def _remove(path: str) -> None:
    try:
        os.remove(path)
    except FileNotFoundError:
        pass
