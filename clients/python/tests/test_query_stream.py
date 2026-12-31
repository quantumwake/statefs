"""query_rows (NDJSON) and export (Parquet) against a stub query service."""

import json
import os
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from statefs_client import Client, ExportCutError, PositionsUnsupportedError, StatefsError, TooLargeError

PARQUET = b"PAR1" + b"x" * 5000 + b"PAR1"


class QueryStub(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _send(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/api/v1/query/endpoint":
            return self._send(200, {"tenant": "acme", "url": "http://query-acme.statefs.localhost"})

        self._send(404, {"error": "nope"})

    def do_POST(self):
        if (self.headers.get("Authorization") or "") != "Bearer tok-abc":
            return self._send(403, {"error": "no claims"})

        n = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(n))
        sql = body["sql"]
        # A service that knows positions says how many rows its view had;
        # an "old" one ignores the field and answers over every row.
        type(self).positions = body.get("positions")
        narrowed = body.get("positions") is not None and "old" not in sql
        if self.path == "/api/v1/query":
            if "plain" in sql:
                answer = {"columns": ["i"], "rows": [[0]], "scanned": 9, "elapsed": "1ms"}
                return self._send(200, dict(answer, view_rows=0) if narrowed else answer)

            if body.get("format") != "ndjson" or self.headers.get("Accept") != "application/x-ndjson":
                return self._send(400, {"error": "ndjson not asked for"})

            if "huge" in sql:
                return self._send(413, {"error": "the result is larger than 16777216 bytes"})

            lines = b'{"i":0,"e":"login"}\n{"i":1,"e":"click"}\n'
            self.send_response(200)
            self.send_header("Content-Type", "application/x-ndjson")
            if narrowed:
                self.send_header("Statefs-View-Rows", "0")
            # A cut answer: promise more lines than are sent, then close.
            self.send_header("Content-Length", str(len(lines) + (100 if "cut" in sql else 0)))
            self.end_headers()
            self.wfile.write(lines)
            self.wfile.flush()
            if "cut" in sql:
                self.close_connection = True
            return

        if self.path == "/api/v1/query/export":
            if "huge" in sql:
                return self._send(413, {"error": "the export is larger than 1073741824 bytes"})

            data = PARQUET
            if "nofooter" in sql:
                data = PARQUET[:-4]

            self.send_response(200)
            self.send_header("Content-Type", "application/vnd.apache.parquet")
            self.send_header("Statefs-Export-Rows", "120")
            if narrowed:
                self.send_header("Statefs-View-Rows", "0")
                self.send_header("Statefs-Types-From-Sample", "true")
            # A cut export: promise more than is sent, then close.
            self.send_header("Content-Length", str(len(data) + (1000 if "cut" in sql else 0)))
            self.end_headers()
            self.wfile.write(data)
            self.wfile.flush()
            if "cut" in sql:
                self.close_connection = True
            return

        self._send(404, {"error": "nope"})


@pytest.fixture(scope="module")
def stub():
    srv = ThreadingHTTPServer(("127.0.0.1", 0), QueryStub)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    yield f"127.0.0.1:{srv.server_port}"
    srv.shutdown()


@pytest.fixture()
def client(stub):
    return Client("http://directory.statefs.localhost", token="tok-abc", ingress=stub)


def test_query_rows_yields_each_row(client):
    assert list(client.query_rows("ns-1", "SELECT i, e FROM rows")) == [{"i": 0, "e": "login"}, {"i": 1, "e": "click"}]


def test_query_rows_refusal(client):
    with pytest.raises(TooLargeError):
        list(client.query_rows("ns-1", "SELECT huge FROM rows"))


def test_query_rows_cut_is_an_error(client):
    """Every whole line arrived, but not the whole answer: under urllib3
    1.x as under 2.x this must not read as the complete result."""
    with pytest.raises(StatefsError, match="cut"):
        list(client.query_rows("ns-1", "SELECT cut FROM rows"))


def test_export_writes_the_file(client, tmp_path):
    seen = []
    out = str(tmp_path / "out.parquet")
    res = client.export("ns-1", "SELECT * FROM rows", out, progress=seen.append)
    assert res == {"path": out, "bytes": len(PARQUET), "rows": 120, "view_rows": None, "types_from_sample": False}
    assert open(out, "rb").read() == PARQUET
    assert seen and seen[-1] == len(PARQUET)
    assert not os.path.exists(out + ".partial")


@pytest.mark.parametrize("sql", ["SELECT cut FROM rows", "SELECT nofooter FROM rows"])
def test_export_cut_leaves_no_file(client, tmp_path, sql):
    out = str(tmp_path / "out.parquet")
    with pytest.raises(ExportCutError):
        client.export("ns-1", sql, out)

    assert not os.path.exists(out)
    assert not os.path.exists(out + ".partial")


def test_export_refusal(client, tmp_path):
    out = str(tmp_path / "out.parquet")
    with pytest.raises(TooLargeError):
        client.export("ns-1", "SELECT huge FROM rows", out)

    assert not os.path.exists(out)


def test_positions_are_sent_and_answered(client, tmp_path):
    """A view of 0 rows is an answer, not a missing number."""
    assert client.query("ns-1", "SELECT plain", positions=[(0, 9), (20, 29)])["view_rows"] == 0
    assert QueryStub.positions == [[0, 9], [20, 29]]
    assert len(list(client.query_rows("ns-1", "SELECT i, e FROM rows", positions=[(0, 9)]))) == 2
    res = client.export("ns-1", "SELECT * FROM rows", str(tmp_path / "out.parquet"), positions=[(0, 9)])
    assert (res["view_rows"], res["types_from_sample"]) == (0, True)


@pytest.mark.parametrize("positions", [[(0, 9)], []])
def test_positions_on_an_old_service_raise(client, tmp_path, positions):
    """The rows of a service that ignored the positions never reach the
    caller. An empty list is still a request with positions."""
    out = str(tmp_path / "out.parquet")
    with pytest.raises(PositionsUnsupportedError):
        client.query("ns-1", "SELECT plain FROM old", positions=positions)

    with pytest.raises(PositionsUnsupportedError):
        next(client.query_rows("ns-1", "SELECT old FROM rows", positions=positions))

    with pytest.raises(PositionsUnsupportedError):
        client.export("ns-1", "SELECT old FROM rows", out, positions=positions)

    assert not os.path.exists(out) and not os.path.exists(out + ".partial")


def test_no_positions_are_not_sent(client):
    assert "view_rows" not in client.query("ns-1", "SELECT plain FROM old")
    assert QueryStub.positions is None
