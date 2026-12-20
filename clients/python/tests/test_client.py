"""Client oracles against a scripted stub cluster (stdlib http.server —
no test dependencies beyond pytest + requests)."""

import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit

import pytest

from statefs_client import (
    Client,
    AuthError,
    CordonedError,
    DurabilityNotConfirmed,
    LeadershipUnsettled,
    NotFoundError,
    OverBudgetError,
    StatefsError,
)

TOTAL = 250  # rows the stub namespace holds
BIG = 1785086675490691000  # past 2^53 — exact-int-preservation oracle
ROWS_ASKS = []  # every `positions=` the stub was asked, for the batching oracle
STATE_ASKS = []  # every paged-read query the stub was asked, for the scan oracle
STATE_SERVED = []  # every row position the stub actually sent, in order


# What the stub saw on the DIRECTORY (control plane), for the credential
# split test: the cluster token belongs there and nowhere else.
SEEN = {}


class StubHandler(BaseHTTPRequestHandler):
    """Directory + two members (leader/follower) in one server, routed by
    the Host header — which also exercises ingress-style dialing."""

    def log_message(self, *_):
        pass

    def _send(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _body(self):
        n = int(self.headers.get("Content-Length") or 0)
        return json.loads(self.rfile.read(n)) if n else None

    def _misplaced_credential(self, host):
        """The credential rule per plane (OPS-1): a member host may see
        neither a bearer nor the cluster token; the query host may see a
        bearer but never the cluster token. Answers a refusal to send, or
        None when the headers fit the host."""
        bearer = self.headers.get("Authorization")
        cluster = self.headers.get("X-Cluster-Token")
        if host.startswith("leader.") or host.startswith("member"):
            if bearer or cluster:
                return {"error": "control-plane credential sent to a member's data plane"}
        elif host.startswith("query-"):
            if cluster:
                return {"error": "cluster token sent to the query service"}
        elif cluster:
            SEEN["cluster_token_on_directory"] = cluster
        return None

    def do_POST(self):
        host = (self.headers.get("Host") or "").split(":")[0]
        if refusal := self._misplaced_credential(host):
            return self._send(403, refusal)
        if self.path == "/auth/token":
            # Every authenticator kind converges on /auth/token
            # (RFC-0011 §12.2, cluster/pkg/api/identity.go handleToken) —
            # the client's Client.login exchanges here, not at /auth/login
            # (the console's own form, which itself delegates to
            # handleToken when an identity store is configured).
            creds = self._body()
            if creds == {"username": "alice", "password": "s3cret"}:
                return self._send(200, {"token": "tok-abc", "claims": {"sub": "alice", "firm": "acme"}})

            return self._send(401, {"error": "invalid credentials"})

        if self.path.startswith("/api/v1/cluster/namespaces/") and self.path.endswith("/restore"):
            if "/gone/" in self.path:
                return self._send(404, {"error": "namespace not in the trash"})

            return self._send(200, {"namespace": self.path.split("/")[5], "restored": True, "cordoned": False, "members": {}})

        if self.path.startswith("/api/v1/state/"):
            if host.startswith("follower."):
                # Follower answers 307 with the leader's URL.
                return self._send(307, {"error": "not the leader", "leader_url": "http://leader.statefs.localhost"})

            if self.headers.get("X-Durability") == "sync" and "slow" in self.path:
                return self._send(202, {"error": "quorum timeout", "result": {"row_end": 9}})

            if "frozen" in self.path:
                return self._send(423, {"error": "cordoned"})

            batch = self._body()
            return self._send(200, {"row_start": 0, "row_end": len(batch) - 1, "row_count": len(batch)})

        if self.path == "/api/v1/cluster/namespaces":
            b = self._body()
            return self._send(200, {"namespace": b.get("namespace") or "uuid-1234"})

        if self.path.startswith("/api/v1/index/") and self.path.endswith("/search"):
            segments = self.path.strip("/").split("/")
            name = segments[4]
            body = self._body() or {}
            if name == "bad-vec":
                return self._send(400, {"error": "wrong dimensions"})

            if name != "by_vec" or body.get("k") != 5 or body.get("model") != "text-embed":
                return self._send(400, {"error": f"unexpected search body {body}"})

            return self._send(200, {"hits": [{"position": 7, "score": 0.9}, {"position": 3, "score": 0.5}]})

        if self.path == "/api/v1/query" and host.startswith("query-acme."):
            if (self.headers.get("Authorization") or "") != "Bearer tok-abc":
                return self._send(403, {"error": "no claims"})

            b = self._body()
            if b.get("namespace") and "FROM rows" in b.get("sql", ""):
                return self._send(200, {"columns": ["n"], "rows": [[3]], "scanned": TOTAL, "elapsed": "12ms"})

            return self._send(400, {"error": "body must be {namespace, sql}"})

        self._send(404, {"error": "nope"})

    def do_DELETE(self):
        if self.path.startswith("/api/v1/cluster/namespaces/"):
            return self._send(200, {"members": {"g-0": "deleted"}})

        self._send(404, {"error": "nope"})

    def do_PATCH(self):
        if self.path.startswith("/api/v1/cluster/namespaces/") and self.path.endswith("/indexes"):
            self._body()  # drain; the directory does the validating
            return self._send(200, {})

        self._send(404, {"error": "nope"})

    def do_GET(self):
        if refusal := self._misplaced_credential((self.headers.get("Host") or "").split(":")[0]):
            return self._send(403, refusal)

        if self.path.startswith("/api/v1/index/") or (
            self.path.startswith("/api/v1/state/") and "/rows" in self.path
        ):
            return self._handle_index_read()

        if self.path == "/api/v1/cluster/namespaces?deleted=true":
            return self._send(200, {"count": 1, "retention_days": 30, "namespaces": [{
                "namespace": "doomed", "display_name": "Doomed", "deleted_at": "2026-12-05T00:00:00Z",
                "purge_after": "2027-01-04T00:00:00Z", "days_left": 30,
            }]})

        if self.path == "/api/v1/query/endpoint":
            if (self.headers.get("Authorization") or "") != "Bearer tok-abc":
                return self._send(403, {"error": "no tenant claim"})

            return self._send(200, {"tenant": "acme", "url": "http://query-acme.statefs.localhost"})

        if self.path.startswith("/api/v1/cluster/route/"):
            return self._send(200, {
                "node_id": "g", "base_url": "http://leader.statefs.localhost",
                "primary": {"base_url": "http://leader.statefs.localhost"},
            })

        if self.path.startswith("/api/v1/state/"):
            # Paged read: rows carry exact big ints.
            from urllib.parse import parse_qs, urlsplit
            q = parse_qs(urlsplit(self.path).query)
            offset, limit = int(q["offset"][0]), int(q["limit"][0])
            STATE_ASKS.append(q)
            records = [
                {"i": k, "seq": 1785086675490691000 + k}
                for k in range(offset, min(offset + limit, TOTAL))
            ]
            STATE_SERVED.extend(rec["i"] for rec in records)
            return self._send(200, {
                # A member encodes an empty page as JSON null (a nil Go
                # slice), which is what a limit=0 read returns — keep the
                # stub faithful to that.
                "records": records or None, "total_rows": TOTAL,
                "has_more": offset + len(records) < TOTAL,
                "next_offset": offset + len(records),
            })

        if self.path.startswith("/api/v1/cluster/namespaces?"):
            auth = self.headers.get("Authorization") or ""
            if auth != "Bearer tok-abc":
                return self._send(403, {"error": "no claims"})

            return self._send(200, {"namespaces": [{"namespace": "ns-1", "scope": {"firm": "acme"}}]})

        if self.path.startswith("/auth/ticket"):
            return self._send(404, {"error": "ticket minting not enabled"})

        self._send(404, {"error": "nope"})

    def _handle_index_read(self):
        """GET /api/v1/index/{ns}[/{name}/{postings|range}] and
        GET /api/v1/state/{ns}/rows — the index read surface (RFC-0018 §2)."""
        parts = urlsplit(self.path)
        query = parse_qs(parts.query)
        segments = parts.path.strip("/").split("/")

        if segments[:3] == ["api", "v1", "state"] and segments[-1] == "rows":
            raw = query.get("positions", [""])[0]
            ROWS_ASKS.append(raw)
            asked = [int(p) for p in raw.split(",") if p]
            if asked == [4112, 7, 913]:
                # 7 is past the head: omitted from the answer, not an error.
                return self._send(200, {"rows": [
                    {"position": 4112, "record": {"id": "a", "big": BIG}},
                    {"position": 913, "record": {"id": "b", "big": 7}},
                ]})

            return self._send(200, {"rows": [{"position": p, "record": {"n": p}} for p in asked]})

        if len(segments) == 4:  # /api/v1/index/{ns}
            return self._send(200, {"by_id": {"state": "ready", "built_through": 42, "epoch": 3}})

        if len(segments) == 6:  # /api/v1/index/{ns}/{name}/{postings|range}
            name, verb = segments[4], segments[5]
            if name == "not-ready":
                return self._send(409, {"error": "index not ready", "state": "building"})

            if name == "unknown":
                return self._send(400, {"error": "unknown index"})

            if name == "stuck":  # a member whose cursor never advances
                return self._send(200, {"positions": [5], "next": 5})

            if verb == "postings":
                # The member names a cursor on every NON-EMPTY page, the
                # last one included, so the walk ends on the empty page.
                cursor = query.get("next", [""])[0]
                if not cursor:
                    return self._send(200, {"positions": [5, 20], "next": 20})

                if cursor == "20":
                    return self._send(200, {"positions": [35], "next": 35})

                return self._send(200, {"positions": [], "next": None})

            if verb == "range":
                if "next" in query:
                    return self._send(200, {"positions": [], "next": None})

                return self._send(200, {"positions": [1, 2, 3], "next": 3})

        self._send(404, {"error": "nope"})


@pytest.fixture(scope="module")
def stub():
    srv = ThreadingHTTPServer(("127.0.0.1", 0), StubHandler)
    t = threading.Thread(target=srv.serve_forever, daemon=True)
    t.start()
    yield f"127.0.0.1:{srv.server_port}"
    srv.shutdown()


@pytest.fixture()
def client(stub):
    # Ingress-style: every *.statefs.localhost host dials the stub.
    return Client("http://directory.statefs.localhost", ingress=stub)


def test_login_sets_bearer_and_scoped_find(client):
    claims = client.login("alice", "s3cret")
    assert claims["firm"] == "acme"
    assert client.find({"firm": "acme"})[0]["namespace"] == "ns-1"


def test_login_refused(client):
    with pytest.raises(AuthError):
        client.login("alice", "wrong")


def test_find_without_bearer_is_forbidden(client):
    with pytest.raises(AuthError):
        client.find({"firm": "acme"})


def test_append_follows_redirect(client):
    # Poison the leader cache with the follower; the 307 must redirect.
    client._leaders["ns"] = "http://follower.statefs.localhost"
    out = client.append("ns", [{"a": 1}, {"a": 2}])
    assert out["row_count"] == 2
    assert client._leaders["ns"] == "http://leader.statefs.localhost"


def test_append_over_budget_503_raises_without_retry(client):
    """A 503 carrying code "over_memory_budget" (2026-09-18 incident) must
    never be treated as leadership-in-motion: it is raised at once, the
    member sees exactly ONE request, and retry_after carries the member's
    own Retry-After header — see OverBudgetError's docstring."""
    calls = {"n": 0}

    class OverBudgetHandler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_POST(self):
            calls["n"] += 1
            body = json.dumps({"error": "over budget", "code": "over_memory_budget"}).encode()
            self.send_response(503)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Retry-After", "2")
            self.end_headers()
            self.wfile.write(body)

    srv = ThreadingHTTPServer(("127.0.0.1", 0), OverBudgetHandler)
    t = threading.Thread(target=srv.serve_forever, daemon=True)
    t.start()
    try:
        client._leaders["budget-ns"] = f"http://127.0.0.1:{srv.server_port}"
        with pytest.raises(OverBudgetError) as excinfo:
            client.append("budget-ns", [{"a": 1}])
        assert excinfo.value.retry_after == 2.0
    finally:
        srv.shutdown()

    assert calls["n"] == 1, "a budget refusal must never be retried"


def test_sync_202_raises_with_result(client):
    with pytest.raises(DurabilityNotConfirmed) as e:
        client.append("slow-ns", [{"a": 1}], sync=True)
    assert e.value.result == {"row_end": 9}


def test_cordoned_maps_to_error(client):
    with pytest.raises(CordonedError):
        client.append("frozen-ns", [{"a": 1}])


def test_scan_streams_exact_ints(client):
    rows = list(client.scan("ns", start=10, end=210, page=64))
    assert len(rows) == 200
    assert rows[0]["i"] == 10 and rows[-1]["i"] == 209
    # Python ints are exact — the Go CSV float-mangling class of bug
    # cannot happen here, but assert the round-trip anyway.
    assert rows[0]["seq"] == 1785086675490691000 + 10


def test_scan_unbounded_pins_head(client):
    assert len(list(client.scan("ns"))) == TOTAL


def test_scan_unbounded_learns_head_without_rows(client):
    """An unbounded scan must learn the head with a zero-limit request,
    never by fetching a page of rows and throwing it away: a discarded
    page is a whole sealed block decoded on the member for nothing."""
    STATE_ASKS.clear()
    STATE_SERVED.clear()
    yielded = [rec["i"] for rec in client.scan("ns", page=64)]

    assert STATE_ASKS, "the stub was never asked for anything"
    assert STATE_ASKS[0]["limit"] == ["0"], (
        f"first request asked for limit={STATE_ASKS[0]['limit']}, want ['0'] — any "
        "non-zero limit decodes a whole block on the member"
    )
    # Nothing the member served may be thrown away: what it sent is
    # exactly what the caller got, once each.
    assert STATE_SERVED == yielded == list(range(TOTAL))


def test_scan_empty_namespace_makes_one_headless_request(client):
    """An empty range (start at/past the head) stops after the head
    request, without a single row fetched."""
    STATE_ASKS.clear()
    assert list(client.scan("ns", start=TOTAL)) == []
    assert len(STATE_ASKS) == 1 and STATE_ASKS[0]["limit"] == ["0"]


def test_head_asks_for_zero_rows(client):
    """head() answers the row count from one zero-limit read, the same
    request an unbounded scan starts with, and fetches no rows."""
    STATE_ASKS.clear()
    STATE_SERVED.clear()
    assert client.head("ns") == TOTAL
    assert len(STATE_ASKS) == 1 and STATE_ASKS[0]["limit"] == ["0"]
    assert STATE_SERVED == []


def test_create_namespace(client):
    assert client.create_namespace(scope={"firm": "acme"}) == "uuid-1234"


def test_server_side_query_resolves_then_hits_tenant_url(client):
    """query() = resolve→direct: one endpoint resolve (cached), then the
    SQL posts to the TENANT service with the caller's own bearer."""
    client.login("alice", "s3cret")
    res = client.query("ns-1", "SELECT count(*) AS n FROM rows")
    assert res["columns"] == ["n"] and res["rows"] == [[3]]
    assert client._query_url == "http://query-acme.statefs.localhost"


def test_server_side_query_without_bearer_is_refused(client):
    with pytest.raises(AuthError):
        client.query("ns-1", "SELECT 1 FROM rows")


def test_delete_drops_cached_leader(client):
    """A deleted namespace's stale handle must not silently append to the
    old leader — the cache entry dies with the namespace (the 200k-orphan
    incident, 2026-08-12)."""
    client._leaders["doomed"] = "http://leader.statefs.localhost"
    client.delete_namespace("doomed")
    assert "doomed" not in client._leaders


def test_trash_lists_deleted_namespaces(client):
    recs = client.trash()
    assert [r["namespace"] for r in recs] == ["doomed"]
    assert recs[0]["days_left"] == 30


def test_restore_namespace(client):
    out = client.restore_namespace("doomed")
    assert out["restored"] is True and out["namespace"] == "doomed"


def test_restore_outside_the_trash_is_not_found(client):
    with pytest.raises(NotFoundError):
        client.restore_namespace("gone")


# ── the index read surface (RFC-0018 §2, §5) ───────────────────────────


def test_indexes_fetches_state(client):
    states = client.indexes("ns")
    assert states["by_id"] == {"state": "ready", "built_through": 42, "epoch": 3}


def test_lookup_walks_all_pages(client):
    assert client.lookup("ns", "by_id", "bash") == [5, 20, 35]


def test_range_sends_number_kind_and_walks(client):
    assert client.range("ns", "by_seq", 10, 20) == [1, 2, 3]


def test_lookup_refuses_a_stuck_cursor(client):
    # A member answering the same cursor twice would walk forever.
    with pytest.raises(StatefsError, match="did not advance"):
        client.lookup("ns", "stuck", "x")


def test_range_open_bound_sends_only_the_named_one(client):
    assert client.range("ns", "by_seq", high=20) == [1, 2, 3]


def test_range_needs_at_least_one_bound(client):
    with pytest.raises(StatefsError):
        client.range("ns", "by_seq")


def test_range_kind_mismatch_refused_locally(client):
    with pytest.raises(StatefsError):
        client.range("ns", "by_seq", "10", 20)


def test_lookup_unready_index_is_refused(client):
    # 409 (not ready) has no dedicated StatefsError subclass, same as the
    # Go client's bare "HTTP 409" — see client/index_test.go.
    with pytest.raises(StatefsError):
        client.lookup("ns", "not-ready", "x")


def test_lookup_unknown_index_is_bad_request(client):
    with pytest.raises(StatefsError):
        client.lookup("ns", "unknown", "x")


def test_search_sends_body_and_read_verb(client):
    hits = client.search("ns", "by_vec", [0.1, 0.2], k=5, model="text-embed", filter=[3, 7, 9])
    assert hits == [{"position": 7, "score": 0.9}, {"position": 3, "score": 0.5}]


def test_search_refusal_surfaces(client):
    with pytest.raises(StatefsError):
        client.search("ns", "bad-vec", [0.1], k=1)


def test_rows_builds_comma_positions_and_preserves_big_ints(client):
    rows = client.rows("ns", [4112, 7, 913])
    assert [r["position"] for r in rows] == [4112, 913]
    assert rows[0]["record"]["big"] == BIG


def test_rows_empty_positions_skips_the_call(client):
    assert client.rows("ns", []) == []


def test_rows_splits_long_asks_and_keeps_order(client):
    from statefs_client.client import ROWS_PER_REQUEST

    positions = list(range(ROWS_PER_REQUEST * 2 + 3))
    ROWS_ASKS.clear()
    rows = client.rows("ns", positions)

    assert [len(ask.split(",")) for ask in ROWS_ASKS] == [ROWS_PER_REQUEST, ROWS_PER_REQUEST, 3]
    assert [r["position"] for r in rows] == positions


def test_rows_df_matches_read_df_shape(client):
    pd = pytest.importorskip("pandas")
    frame = client.rows_df("ns", [4112, 7, 913])
    assert list(frame.columns) == ["id", "big"]
    assert frame.iloc[0]["id"] == "a"


def test_set_indexes_patches_the_directory(client):
    # The stub plays the directory route so the call's shape is exercised
    # end to end (the real handler validates and fans out).
    client.set_indexes("ns", [{"name": "by_id", "type": "hash", "column": "id"}])


def test_encode_kind_checks_bool_before_int():
    from statefs_client.client import _encode_kind

    assert _encode_kind("bash") == ("bash", "string")
    assert _encode_kind(True) == ("true", "bool")
    assert _encode_kind(False) == ("false", "bool")
    assert _encode_kind(42) == ("42", "number")
    assert _encode_kind(3.5) == ("3.5", "number")
    with pytest.raises(StatefsError):
        _encode_kind(["nope"])


def test_encode_kind_narrows_subclasses():
    """A subclass must go on the wire as the value it stands for, not as
    its own repr — an IntEnum key would otherwise be sent as
    '<Kind.TOOL: 1>' and refused by the member as not a number."""
    from enum import IntEnum

    from statefs_client.client import _encode_kind

    class Kind(IntEnum):
        TOOL = 1

    class Tag(str):
        pass

    assert _encode_kind(Kind.TOOL) == ("1", "number")
    assert _encode_kind(Tag("bash")) == ("bash", "string")


def test_credentials_stay_on_their_plane(stub):
    """OPS-1 / SR-37: a client holding a cluster token sends it to the
    directory only; a member's data plane (ticket-signed) sees neither it
    nor the bearer; the query service sees the bearer and not the cluster
    token. The stub refuses a misplaced credential outright, so the old
    everything-everywhere behaviour fails every call below."""
    SEEN.clear()
    c = Client("http://directory.statefs.localhost", ingress=stub, cluster_token="ct-1")
    c.login("alice", "s3cret")

    # Directory: the cluster token rides along.
    c.find({"firm": "acme"})
    assert SEEN.get("cluster_token_on_directory") == "ct-1"

    # Member data plane: refused by the stub if anything control-plane leaks.
    out = c.append("ns-1", [{"i": 1}, {"i": 2}])
    assert out["row_count"] == 2
    assert c.rows("ns-1", [0, 1]) is not None
    assert c.lookup("ns-1", "by_name", "bash") is not None

    # Query service: bearer only.
    res = c.query("ns-1", "SELECT count(*) AS n FROM rows")
    assert res["rows"] == [[3]]
