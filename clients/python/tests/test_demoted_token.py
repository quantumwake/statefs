"""A 401 token_out_of_date makes the client exchange once and continue."""

import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread

from statefs_client import Client


class _Demote(BaseHTTPRequestHandler):
    exchanges = 0

    def log_message(self, *_):
        pass

    def _send(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _bearer(self):
        return self.headers.get("Authorization") or ""

    def do_POST(self):
        if self.path != "/auth/token":
            return self._send(404, {"error": "not found"})

        _Demote.exchanges += 1
        token, admin = ("member-tok", False)
        if _Demote.exchanges == 1:
            token, admin = ("admin-tok", True)

        self._send(200, {"token": token, "expires_in": 900, "claims": {"is_admin": admin}})

    def do_GET(self):
        if self.path.startswith("/api/v1/cluster/route/"):
            if self._bearer() != "Bearer member-tok":
                return self._send(401, {"code": "token_out_of_date", "error": "this token is out of date"})

            ns = self.path.rsplit("/", 1)[-1]
            return self._send(200, {"namespace": ns, "node_id": "g1", "base_url": "http://member"})

        if self.path == "/api/v1/tenant/members":
            if self._bearer() != "Bearer member-tok":
                return self._send(401, {"code": "token_out_of_date", "error": "this token is out of date"})

            return self._send(200, {"members": [{"username": "bob", "is_admin": False}]})

        self._send(404, {"error": "not found"})


def test_route_exchanges_once_when_the_token_is_out_of_date():
    _Demote.exchanges = 0
    server = ThreadingHTTPServer(("127.0.0.1", 0), _Demote)
    thread = Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        url = f"http://127.0.0.1:{server.server_address[1]}"
        client = Client(url, api_key="durable-key")
        route = client.route("orders")
        members = client.tenant_members()
    finally:
        server.shutdown()

    assert route["namespace"] == "orders"
    assert members == [{"username": "bob", "is_admin": False}]
    assert _Demote.exchanges == 2
