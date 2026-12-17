"""A namespace that moved to another node group (RFC-0036): the old group
answers 421 wrong_group, and the client asks the directory again."""
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from statefs_client import Client, StatefsError


class Moved:
    """A directory, the old group and the new one. The directory names the old
    group on the first route request, and the new one after it."""

    def __init__(self, code="wrong_group", stuck=False):
        self.hits = {"old": 0, "new": 0, "route": 0, "ticket": 0}
        self.ports = {}
        for kind in ("directory", "old", "new"):
            self._serve(kind, code, stuck)

        self.client = Client(directory=self.url("directory"), token="jwt")

    def url(self, kind):
        return f"http://127.0.0.1:{self.ports[kind]}"

    def _serve(self, kind, code, stuck):
        rig = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def _send(self, status, obj):
                body = json.dumps(obj).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self):
                if kind != "directory":
                    return self._data()

                if self.path.startswith("/auth/ticket"):
                    rig.hits["ticket"] += 1
                    return self._send(200, {"ticket": "e30.AAAA", "exp": 4102444800})

                rig.hits["route"] += 1
                url = rig.url("old" if stuck or rig.hits["route"] == 1 else "new")
                return self._send(200, {"namespace": "ns", "node_id": "g", "base_url": url, "primary": {"base_url": url}})

            def do_POST(self):
                self.rfile.read(int(self.headers.get("Content-Length") or 0))
                self._data()

            def _data(self):
                rig.hits[kind] += 1
                if kind == "old":
                    return self._send(421, {"error": "another node group", "code": code})

                return self._send(200, {"row_count": 1, "total_rows": 4, "records": [{"a": 1}, {"a": 2}]})

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.ports[kind] = server.server_port
        threading.Thread(target=server.serve_forever, daemon=True).start()


def test_append_follows_a_move():
    rig = Moved()
    for _ in range(3):
        assert rig.client.append("ns", [{"a": 1}])["row_count"] == 1

    # One request to the old group, then the client remembers the new one; and
    # a new ticket, because the first one names the old group.
    assert rig.hits == {"old": 1, "new": 3, "route": 2, "ticket": 2}


def test_reads_follow_a_move():
    rig = Moved()
    assert len(list(rig.client.scan("ns", page=2))) == 4
    assert rig.hits["old"] == 1
    assert rig.client.head("ns") == 4


def test_a_directory_that_still_names_the_old_group_is_an_error():
    rig = Moved(stuck=True)
    with pytest.raises(StatefsError, match="421"):
        rig.client.append("ns", [{"a": 1}])

    assert rig.hits["old"] == 2


def test_another_421_is_not_a_move():
    rig = Moved(code="something_else")
    with pytest.raises(StatefsError, match="421"):
        rig.client.append("ns", [{"a": 1}])

    assert rig.hits["old"] == 1 and rig.hits["route"] == 1
