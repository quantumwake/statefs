"""query_rows (NDJSON) and export (Parquet) against a stub query service."""

import json
import os
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from statefs_client import Client, ExportCutError, StatefsError, TooLargeError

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
        if self.path == "/api/v1/query":
            if body.get("format") != "ndjson" or self.headers.get("Accept") != "application/x-ndjson":
                return self._send(400, {"error": "ndjson not asked for"})

            if "huge" in sql:
                return self._send(413, {"error": "the result is larger than 16777216 bytes"})

            lines = b'{"i":0,"e":"login"}\n{"i":1,"e":"click"}\n'
            self.send_response(200)
            self.send_header("Content-Type", "application/x-ndjson")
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
    assert res == {"path": out, "bytes": len(PARQUET), "rows": 120}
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
