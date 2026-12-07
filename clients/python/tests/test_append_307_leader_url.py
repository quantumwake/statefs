import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from statefs_client import Client


def _serve(handler):
    srv = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv


def test_append_uses_the_307_leader_url_instead_of_re_resolving():
    """OPS-4: a follower's 307 names the leader; the retry must go there.
    Before the fix every retry refreshed through the directory, which
    (leadership in motion) still named the follower: five immediate 307s
    with no backoff, then LeadershipUnsettled."""
    hits = {"route": 0, "follower": 0, "leader": 0}

    class Leader(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_POST(self):
            hits["leader"] += 1
            n = int(self.headers.get("Content-Length") or 0)
            batch = json.loads(self.rfile.read(n))
            body = json.dumps({"row_start": 0, "row_end": len(batch) - 1, "row_count": len(batch)}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    leader = _serve(Leader)
    leader_url = f"http://127.0.0.1:{leader.server_port}"

    class StaleDirectoryAndFollower(BaseHTTPRequestHandler):
        """One server plays the directory (whose route still names the
        follower) and the follower (which 307s to the leader)."""

        def log_message(self, *_):
            pass

        def _send(self, code, obj):
            body = json.dumps(obj).encode()
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            hits["route"] += 1
            me = f"http://127.0.0.1:{self.server.server_port}"
            self._send(200, {"namespace": "ns", "node_id": "g", "base_url": me, "primary": {"base_url": me}})

        def do_POST(self):
            hits["follower"] += 1
            self._send(307, {"error": "not the leader", "leader_url": leader_url})

    both = _serve(StaleDirectoryAndFollower)
    try:
        client = Client(f"http://127.0.0.1:{both.server_port}")
        out = client.append("ns", [{"a": 1}, {"a": 2}])
    finally:
        both.shutdown()
        leader.shutdown()

    assert out["row_count"] == 2
    assert hits["leader"] == 1, f"leader hits {hits}"
    assert hits["follower"] == 1, f"the follower must be asked once, then left alone: {hits}"
    assert hits["route"] == 1, f"the stale directory must be asked once, never on the retry: {hits}"
    assert client._leaders["ns"] == leader_url
