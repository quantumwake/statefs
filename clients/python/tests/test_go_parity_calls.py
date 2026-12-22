"""The calls that mirror the Go client: each test asserts the exact request
(method, path, query, body, credential) and the parsed answer."""

import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit

import pytest

from statefs_client import (
    AuthError,
    Client,
    ConflictError,
    CordonedError,
    DirectoryError,
    EventsUnsupportedError,
    NoAccountsError,
    NoProvidersRouteError,
    NotFoundError,
    PassphraseRequiredError,
    StatefsError,
    UnauthenticatedError,
)

BIG = 1785086675490691000


class Stub:
    """A server that records each request and answers from a queue per
    ``(method, path)``. The last answer of a queue repeats. An unknown
    route answers Go's own 404."""

    def __init__(self):
        self.seen = []
        self.routes = {}
        stub = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def _serve(self):
                parts = urlsplit(self.path)
                n = int(self.headers.get("Content-Length") or 0)
                raw = self.rfile.read(n) if n else b""
                stub.seen.append({
                    "method": self.command, "path": parts.path, "query": parts.query,
                    "body": json.loads(raw) if raw else None, "headers": dict(self.headers),
                })
                queue = stub.routes.get((self.command, parts.path))
                if not queue:
                    return self._send(404, b"404 page not found", {})

                status, body, headers = queue.pop(0) if len(queue) > 1 else queue[0]
                self._send(status, body, headers)

            def _send(self, status, body, headers):
                data = body if isinstance(body, bytes) else json.dumps(body).encode()
                self.send_response(status)
                for k, v in headers.items():
                    self.send_header(k, v)

                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = _serve

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}"
        threading.Thread(target=self.server.serve_forever, args=(0.01,), daemon=True).start()

    def on(self, method, path, body=None, status=200, headers=None):
        self.routes.setdefault((method, path), []).append(
            (status, {} if body is None else body, headers or {}))

    def client(self, **kw):
        kw.setdefault("token", "tok")
        kw.setdefault("cluster_token", "cluster")
        return Client(self.url, **kw)

    def one(self):
        """The only request seen."""
        assert len(self.seen) == 1, self.seen
        return self.seen[0]

    def close(self):
        self.server.shutdown()
        self.server.server_close()


@pytest.fixture
def stub():
    s = Stub()
    yield s
    s.close()


def assert_request(req, method, path, query=None, body=None):
    assert (req["method"], req["path"]) == (method, path)
    assert parse_qs(req["query"], keep_blank_values=True) == {k: [v] for k, v in (query or {}).items()}
    assert req["body"] == body


def assert_control(req):
    """The directory's control plane: the acting token and the cluster token."""
    assert req["headers"]["Authorization"] == "Bearer tok"
    assert req["headers"]["X-Cluster-Token"] == "cluster"


# (call, method, path, query, body, answer, result)
DIRECTORY_CALLS = {
    "resolve": (lambda c: c.resolve("ns"), "POST", "/api/v1/cluster/resolve/ns", None, None,
                {"node_id": "g"}, {"node_id": "g"}),
    "groups": (lambda c: c.groups(), "GET", "/api/v1/cluster/nodes", None, None,
               [{"node_id": "g", "status": "up"}], [{"node_id": "g", "status": "up"}]),
    "group_instances": (lambda c: c.group_instances("g 1"), "GET", "/api/v1/cluster/groups/g%201/instances",
                        None, None, {"term": 3}, {"term": 3}),
    "group_namespaces": (lambda c: c.group_namespaces("g"), "GET", "/api/v1/cluster/groups/g/namespaces",
                         None, None, {"namespaces": [{"namespace": "a"}]}, [{"namespace": "a"}]),
    "create_namespace_with": (
        lambda c: c.create_namespace_with(display_name="Sales", scope={"u": "1"}, durability="sync"),
        "POST", "/api/v1/cluster/namespaces", None,
        {"namespace": "", "display_name": "Sales", "scope": {"u": "1"}, "durability": "sync"},
        {"namespace": "id", "node_id": "g"}, {"namespace": "id", "node_id": "g"}),
    "find_by_owner": (lambda c: c.find_by_owner("m 1", q="a&b", limit=5, offset=10), "GET",
                      "/api/v1/cluster/namespaces", {"limit": "5", "offset": "10", "q": "a&b", "owner": "m 1"},
                      None, {"namespaces": [{"namespace": "a"}]}, [{"namespace": "a"}]),
    "enrich_scope": (lambda c: c.enrich_scope("ns", {"k": "v"}), "PATCH", "/api/v1/cluster/namespaces/ns",
                     None, {"scope": {"k": "v"}}, {"namespace": "ns"}, {"namespace": "ns"}),
    "index_detail": (lambda c: c.index_detail("ns"), "GET", "/api/v1/cluster/namespaces/ns/indexes",
                     None, None, {"indexes": []}, {"indexes": []}),
    "add_index": (lambda c: c.add_index("ns", {"name": "n", "type": "hash", "column": "u"}), "POST",
                  "/api/v1/cluster/namespaces/ns/indexes", None,
                  {"name": "n", "type": "hash", "column": "u"}, {}, None),
    "drop_index": (lambda c: c.drop_index("ns", "a/b"), "DELETE", "/api/v1/cluster/namespaces/ns/indexes/a%2Fb",
                   None, None, {}, None),
    "rebuild_index": (lambda c: c.rebuild_index("ns", "n"), "POST",
                      "/api/v1/cluster/namespaces/ns/indexes/n/rebuild", None, None, {}, None),
    "namespace_columns": (lambda c: c.namespace_columns("ns"), "GET", "/api/v1/cluster/namespaces/ns/columns",
                          None, None, {"source": "none"}, {"source": "none"}),
    "register_public_key": (
        lambda c: c.register_public_key("bob", "PK", alg="ed25519", label="l", caps=["read"]),
        "POST", "/api/v1/tenant/authenticators", None,
        {"kind": "public_key", "public_key": "PK", "alg": "ed25519", "label": "l", "username": "bob",
         "caps": ["read"]}, {"id": "a1"}, {"id": "a1"}),
    "mint_invitation": (
        lambda c: c.mint_invitation(kind="agent", caps=["read"], uses=0, ttl_seconds=60),
        "POST", "/api/v1/tenant/invitations", None,
        {"kind": "agent", "caps": ["read"], "uses": 0, "ttl_seconds": 60},
        {"token": "in_x", "enroll_url": "u", "invitation": {"id": "i"}}, ("in_x", "u", {"id": "i"})),
    "invitations": (lambda c: c.invitations(), "GET", "/api/v1/tenant/invitations", None, None,
                    {"invitations": [{"id": "i"}]}, [{"id": "i"}]),
    "revoke_invitation": (lambda c: c.revoke_invitation("i1"), "DELETE", "/api/v1/tenant/invitations/i1",
                          None, None, {}, None),
    "grant_namespace": (lambda c: c.grant_namespace("bob", "ns", "read"), "POST", "/api/v1/tenant/grants",
                        None, {"username": "bob", "namespace": "ns", "access": "read"}, {}, None),
    "grant_namespace_with": (
        lambda c: c.grant_namespace("bob", "ns", "write", kinds=["post.ask_merge"]), "POST",
        "/api/v1/tenant/grants", None,
        {"username": "bob", "namespace": "ns", "access": "write", "kinds": ["post.ask_merge"]}, {}, None),
    "grant_namespace_no_kinds_left": (
        lambda c: c.grant_namespace("bob", "ns", "write", kinds=[]), "POST", "/api/v1/tenant/grants", None,
        {"username": "bob", "namespace": "ns", "access": "write", "kinds": []}, {}, None),
    "allowed_kinds": (
        lambda c: c.allowed_kinds("a/b"), "GET", "/api/v1/cluster/namespaces/a%2Fb", None, None,
        {"namespace": "a/b", "allowed_kinds": {"everyone": ["x"], "by_grant": []}},
        {"everyone": ["x"], "by_grant": []}),
    "allowed_kinds_none": (
        lambda c: c.allowed_kinds("ns"), "GET", "/api/v1/cluster/namespaces/ns", None, None,
        {"namespace": "ns"}, None),
    "set_allowed_kinds": (
        lambda c: c.set_allowed_kinds("a/b", ["x"], []), "PUT", "/api/v1/cluster/namespaces/a%2Fb/allowed-kinds",
        None, {"everyone": ["x"], "by_grant": []}, {"namespace": "a/b", "allowed_kinds": {}}, None),
    "clear_allowed_kinds": (
        lambda c: c.clear_allowed_kinds("ns"), "DELETE", "/api/v1/cluster/namespaces/ns/allowed-kinds",
        None, None, {"namespace": "ns", "allowed_kinds": None}, None),
    "revoke_namespace": (lambda c: c.revoke_namespace("b&b", "ns"), "DELETE", "/api/v1/tenant/grants",
                         {"username": "b&b", "namespace": "ns"}, None, {}, None),
    "list_grants": (lambda c: c.list_grants(), "GET", "/api/v1/tenant/grants", None, None,
                    {"grants": [{"username": "bob"}]}, [{"username": "bob"}]),
    "list_grants_where": (lambda c: c.list_grants_where(ns="ns"), "GET", "/api/v1/tenant/grants",
                          {"namespace": "ns", "username": ""}, None, {"grants": None}, []),
    "list_teams": (lambda c: c.list_teams(), "GET", "/api/v1/tenant/teams", None, None,
                   {"teams": [{"name": "t"}]}, [{"name": "t"}]),
    "create_team": (lambda c: c.create_team("t"), "POST", "/api/v1/tenant/teams", None, {"name": "t"}, {}, None),
    "rename_team": (lambda c: c.rename_team("a b", "c"), "PATCH", "/api/v1/tenant/teams/a%20b", None,
                    {"name": "c"}, {}, None),
    "delete_team": (lambda c: c.delete_team("t"), "DELETE", "/api/v1/tenant/teams/t", None, None, {}, None),
    "add_team_member": (lambda c: c.add_team_member("t", "bob"), "PUT", "/api/v1/tenant/teams/t/members/bob",
                        None, None, {}, None),
    "remove_team_member": (lambda c: c.remove_team_member("t", "bob"), "DELETE",
                           "/api/v1/tenant/teams/t/members/bob", None, None, {}, None),
    "set_team_grant": (lambda c: c.set_team_grant("t", "ns", "write", kinds=[]), "PUT",
                       "/api/v1/tenant/teams/t/grants", None,
                       {"namespace": "ns", "access": "write", "kinds": []}, {}, None),
    "delete_team_grant": (lambda c: c.delete_team_grant("t", "ns"), "DELETE", "/api/v1/tenant/teams/t/grants",
                          {"namespace": "ns"}, None, {}, None),
    "tenants": (lambda c: c.tenants(), "GET", "/api/v1/cluster/tenants", None, None,
                {"tenants": [{"slug": "a"}]}, [{"slug": "a"}]),
    "create_tenant": (lambda c: c.create_tenant("a", "A", "root", "pw"), "POST", "/api/v1/cluster/tenants", None,
                      {"slug": "a", "display_name": "A", "admin": {"username": "root", "password": "pw"}},
                      {"slug": "a"}, {"slug": "a"}),
    "delete_tenant": (lambda c: c.delete_tenant("a"), "DELETE", "/api/v1/cluster/tenants/a", None, None, {}, None),
    # existing calls that had no test of their own
    "route": (lambda c: c.route("ns"), "GET", "/api/v1/cluster/route/ns", None, None,
              {"node_id": "g"}, {"node_id": "g"}),
    "set_durability": (lambda c: c.set_durability("ns", "sync"), "POST",
                       "/api/v1/cluster/namespaces/ns/durability", None, {"mode": "sync"}, {}, None),
    "cordon": (lambda c: c.cordon("ns", False), "POST", "/api/v1/cluster/namespaces/ns/uncordon",
               None, None, {}, None),
    "find_by_name": (lambda c: c.find_by_name("x", limit=3), "GET", "/api/v1/cluster/namespaces",
                     {"limit": "3", "q": "x"}, None, {"namespaces": []}, []),
    "query_endpoint": (lambda c: c.query_endpoint(), "GET", "/api/v1/query/endpoint", None, None,
                       {"url": "u"}, {"url": "u"}),
}


@pytest.mark.parametrize("name", DIRECTORY_CALLS)
def test_directory_call(stub, name):
    call, method, path, query, body, answer, result = DIRECTORY_CALLS[name]
    stub.on(method, path, answer)
    assert call(stub.client()) == result
    assert_request(stub.one(), method, path, query, body)
    assert_control(stub.one())


@pytest.mark.parametrize("name", DIRECTORY_CALLS)
@pytest.mark.parametrize("status,error", [(403, AuthError), (404, NotFoundError)])
def test_directory_call_refused(stub, name, status, error):
    call, method, path = DIRECTORY_CALLS[name][:3]
    stub.on(method, path, {"error": "no"}, status=status)
    with pytest.raises(error):
        call(stub.client())


def test_conflict_and_cordon_are_told_apart(stub):
    stub.on("POST", "/api/v1/cluster/namespaces", {"error": "name taken"}, status=409)
    stub.on("POST", "/api/v1/cluster/resolve/ns", {"error": "cordoned"}, status=423)
    with pytest.raises(ConflictError):
        stub.client().create_namespace_with(display_name="x")

    with pytest.raises(CordonedError):
        stub.client().resolve("ns")


def test_a_401_is_exchanged_and_retried_once(stub):
    stub.on("POST", "/auth/token", {"token": "old", "expires_in": 900})
    stub.on("POST", "/auth/token", {"token": "new", "expires_in": 900})
    stub.on("POST", "/api/v1/tenant/teams", {"error": "expired"}, status=401)
    stub.on("POST", "/api/v1/tenant/teams", {})
    stub.client(token=None, api_key="sk_x").create_team("t")
    calls = [r for r in stub.seen if r["path"] == "/api/v1/tenant/teams"]
    assert [r["headers"]["Authorization"] for r in calls] == ["Bearer old", "Bearer new"]
    assert [r["body"] for r in calls] == [{"name": "t"}] * 2


def test_a_401_that_persists_is_retried_only_once(stub):
    """The second 401 is the answer: no third send, even when the next one
    would succeed."""
    stub.on("POST", "/auth/token", {"token": "acting", "expires_in": 900})
    for status in (401, 401, 200):
        stub.on("GET", "/api/v1/tenant/teams", {"teams": []} if status == 200 else {"error": "no"}, status=status)

    with pytest.raises(UnauthenticatedError):
        stub.client(token=None, api_key="sk_x").list_teams()

    assert len([r for r in stub.seen if r["path"] == "/api/v1/tenant/teams"]) == 2
    assert len([r for r in stub.seen if r["path"] == "/auth/token"]) == 2


def test_a_pre_issued_token_is_not_retried(stub):
    stub.on("GET", "/api/v1/tenant/teams", {"error": "expired"}, status=401)
    with pytest.raises(AuthError):
        stub.client().list_teams()

    stub.one()


def test_delete_namespace_result(stub):
    stub.on("DELETE", "/api/v1/cluster/namespaces/ns",
            {"namespace": "ns", "purge_after": "2027-01-04T00:00:00Z", "days_left": 30, "members": {"m": "ok"}})
    c = stub.client()
    c._leaders["ns"] = "http://old"
    out = c.delete_namespace_result("ns")
    assert (out["trashed"], out["days_left"], out["members"]) == (True, 30, {"m": "ok"})
    assert "ns" not in c._leaders
    assert_request(stub.one(), "DELETE", "/api/v1/cluster/namespaces/ns")
    assert_control(stub.one())


def test_delete_namespace_result_without_a_trash_and_refused(stub):
    stub.on("DELETE", "/api/v1/cluster/namespaces/ns", {"deleted": "ns", "complete": True})
    stub.on("DELETE", "/api/v1/cluster/namespaces/no", {"error": "no"}, status=403)
    out = stub.client().delete_namespace_result("ns")
    assert (out["namespace"], out["trashed"]) == ("ns", False)

    c = stub.client()
    c._leaders["no"] = "http://old"
    with pytest.raises(AuthError):
        c.delete_namespace_result("no")

    assert "no" not in c._leaders


def test_token_is_the_acting_token(stub):
    stub.on("POST", "/auth/token", {"token": "acting", "expires_in": 900})
    assert stub.client(token=None, api_key="sk_x", cluster_token=None).token == "acting"
    assert Client(stub.url).token is None


# ── sign-in ────────────────────────────────────────────────────────────

def test_whoami_presents_only_the_credential(stub):
    stub.on("POST", "/auth/token", {"token": "secret", "tenant": "a", "memberships": ["a"]})
    out = stub.client(token=None, api_key="sk_x").whoami()
    assert out == {"tenant": "a", "memberships": ["a"]}
    req = stub.one()
    assert req["body"] == {"api_key": "sk_x"}
    assert "Authorization" not in req["headers"] and "X-Cluster-Token" not in req["headers"]


def test_whoami_refused(stub):
    stub.on("POST", "/auth/token", {"error": "bad"}, status=401)
    with pytest.raises(AuthError):
        stub.client(token=None, api_key="sk_x").whoami()


def test_providers_sends_no_credential(stub):
    stub.on("GET", "/auth/providers", {"providers": [{"issuer": "https://idp.example.test"}]})
    assert stub.client().providers() == [{"issuer": "https://idp.example.test"}]
    headers = stub.one()["headers"]
    assert "Authorization" not in headers and "X-Cluster-Token" not in headers


@pytest.mark.parametrize("status,error", [(404, NoProvidersRouteError), (500, StatefsError), (302, StatefsError)])
def test_providers_refused(stub, status, error):
    stub.on("GET", "/auth/providers", {}, status=status, headers={"Location": "/x"})
    with pytest.raises(error):
        stub.client().providers()


def test_enroll(stub):
    stub.on("POST", "/auth/enroll", {"authenticator": {"id": "a1"}})
    assert stub.client().enroll("en_t", "PK", label="box", caps=["read"]) == {"id": "a1"}
    req = stub.one()
    assert_request(req, "POST", "/auth/enroll",
                   body={"token": "en_t", "public_key": "PK", "label": "box", "caps": ["read"]})
    assert "Authorization" not in req["headers"] and "X-Cluster-Token" not in req["headers"]


def test_enroll_asks_for_a_passphrase(stub):
    stub.on("POST", "/auth/enroll", {"error": "needed", "code": "passphrase_required"}, status=401)
    with pytest.raises(PassphraseRequiredError):
        stub.client().enroll("en_t", "PK")


def test_enroll_refuses_locally(stub):
    with pytest.raises(StatefsError):
        stub.client().enroll("in_t", "PK")

    with pytest.raises(StatefsError):
        stub.client().enroll("", "PK")

    assert stub.seen == []


# ── accounts: the id_token is the bearer ───────────────────────────────

ACCOUNT_CALLS = {
    "ensure_account": (lambda c: c.ensure_account(), "POST", "/api/v1/account", None,
                       {"email": "a@example.test"}, {"email": "a@example.test"}),
    "read_account": (lambda c: c.read_account(), "GET", "/api/v1/account", None,
                     {"exists": False}, {"exists": False}),
    "create_org": (lambda c: c.create_org("Acme", slug="acme"), "POST", "/api/v1/account/tenants",
                   {"display_name": "Acme", "slug": "acme"}, {"tenant": {"slug": "acme"}}, {"slug": "acme"}),
    "redeem_invitation": (lambda c: c.redeem_invitation("code1"), "POST", "/api/v1/account/invitations/redeem",
                          {"token": "code1"}, {"tenant": {"slug": "a"}}, {"slug": "a"}),
}


@pytest.mark.parametrize("name", ACCOUNT_CALLS)
def test_account_call(stub, name):
    call, method, path, body, answer, result = ACCOUNT_CALLS[name]
    stub.on(method, path, answer)
    assert call(stub.client(token=None, id_token="idt")) == result
    req = stub.one()
    assert_request(req, method, path, body=body)
    assert req["headers"]["Authorization"] == "Bearer idt"
    assert "X-Cluster-Token" not in req["headers"]


@pytest.mark.parametrize("name", ACCOUNT_CALLS)
def test_account_call_refused(stub, name):
    call, method, path = ACCOUNT_CALLS[name][:3]
    stub.on(method, path, {"error": "closed", "code": "signup_closed", "signup": "invite"}, status=403)
    with pytest.raises(DirectoryError) as e:
        call(stub.client(token=None, id_token="idt"))

    assert (e.value.status, e.value.code, e.value.signup) == (403, "signup_closed", "invite")


@pytest.mark.parametrize("status,body", [(404, b"404 page not found"), (405, b""),
                                         (503, {"code": "accounts_disabled"})])
def test_a_directory_without_accounts(stub, status, body):
    stub.on("GET", "/api/v1/account", body, status=status)
    with pytest.raises(NoAccountsError):
        stub.client(token=None, id_token="idt").read_account()


def test_account_routes_need_an_id_token(stub):
    with pytest.raises(StatefsError):
        stub.client().read_account()

    assert stub.seen == []


def test_invite_person(stub):
    stub.on("POST", "/api/v1/tenant/person-invitations", {"invitation": {"id": "i"}, "token": "secret"})
    out = stub.client().invite_person("a@example.test", admin=True, uses=2)
    assert out == {"id": "i", "code": "secret"}
    req = stub.one()
    assert_request(req, "POST", "/api/v1/tenant/person-invitations",
                   body={"admin": True, "email": "a@example.test", "uses": 2})
    assert req["headers"]["Authorization"] == "Bearer tok"
    assert "X-Cluster-Token" not in req["headers"]


def test_invite_person_refused(stub):
    stub.on("POST", "/api/v1/tenant/person-invitations", {"error": "no", "code": "no_seat"}, status=403)
    with pytest.raises(DirectoryError) as e:
        stub.client().invite_person()

    assert e.value.code == "no_seat"


# ── the live tail ──────────────────────────────────────────────────────

def rows_frame(ident, offset, records):
    data = json.dumps({"offset": offset, "records": records})
    return f"id: {ident}\nevent: rows\ndata: {data}\n\n"


def tail(stub, *frames):
    """A directory that routes to itself and serves one tail per queued call."""
    stub.on("GET", "/api/v1/cluster/route/ns", {"base_url": stub.url})
    stub.on("GET", "/auth/ticket", {"ticket": "h.c2ln", "exp": 4102444800})
    stub.on("GET", "/api/v1/state/ns/events", "".join(frames).encode(),
            headers={"Content-Type": "text/event-stream"})


def test_events_delivers_rows_and_the_resume_position(stub):
    tail(stub, rows_frame(2, 0, [{"a": BIG}, {"a": 2}]), 'event: head\ndata: {"head":2}\n\n',
         "event: weather\ndata: {}\n\n", rows_frame(40, 2, [{"a": 3}]), "event: expired\ndata: {}\n\n",
         rows_frame(99, 40, [{"a": 4}]))
    ends = []
    stream = stub.client().events("ns", start=0, batch=8, on_end=lambda e, d: ends.append(e))
    assert list(stream) == [(0, [{"a": BIG}, {"a": 2}]), (2, [{"a": 3}])]
    assert stream.position == 40
    assert ends == ["expired"]

    req = stub.seen[-1]
    assert_request(req, "GET", "/api/v1/state/ns/events", {"from": "0", "batch": "8"})
    assert req["headers"]["X-Statefs-Ticket"] == "h.c2ln"
    assert "Authorization" not in req["headers"] and "X-Cluster-Token" not in req["headers"]
    assert req["headers"]["Accept"] == "text/event-stream"


def test_events_position_waits_for_the_consumer(stub):
    tail(stub, rows_frame(1, 0, [{"a": 1}]), rows_frame(2, 1, [{"a": 2}]))
    with stub.client().events("ns") as stream:
        next(stream)
        assert stream.position == 0
        next(stream)
        assert stream.position == 1


def test_events_a_cut_frame_is_not_delivered(stub):
    tail(stub, rows_frame(1, 0, [{"a": 1}]), 'id: 2\nevent: rows\ndata: {"offset":1')
    stream = stub.client().events("ns")
    assert len(list(stream)) == 1
    assert stream.position == 1


def test_events_error_frame_raises_with_the_code(stub):
    tail(stub, 'event: error\ndata: {"code":"over_memory_budget","message":"busy"}\n\n')
    with pytest.raises(StatefsError, match="over_memory_budget"):
        list(stub.client().events("ns"))


def test_events_moved_resumes_at_a_shorter_head(stub):
    tail(stub, 'event: moved\ndata: {"head":3}\n\n')
    c = stub.client()
    stream = c.events("ns", start=10)
    assert list(stream) == []
    assert stream.position == 3


def test_events_moved_to_another_group_drops_the_ticket(stub):
    tail(stub, 'event: moved\ndata: {"reason":"wrong_group"}\n\n')
    c = stub.client()
    list(c.events("ns"))
    assert "ns" not in c._leaders and c._tickets.get("ns|read") is None


def test_events_refusals(stub):
    stub.on("GET", "/api/v1/cluster/route/ns", {"base_url": stub.url})
    stub.on("GET", "/api/v1/state/ns/events", {"error": "no route"}, status=404)
    stub.on("GET", "/api/v1/state/ns/events", {"code": "wrong_group"}, status=421)
    c = stub.client(token=None, cluster_token=None)
    with pytest.raises(EventsUnsupportedError):
        list(c.events("ns"))

    with pytest.raises(StatefsError, match="421"):
        list(c.events("ns"))

    assert "ns" not in c._leaders


def test_events_rows_arrive_while_the_stream_stays_open():
    """A chunked stream that does not end: the first batch must arrive."""
    release = threading.Event()

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *_):
            pass

        def do_GET(self):
            self.send_response(200)
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            frame = rows_frame(1, 0, [{"a": 1}]).encode()
            self.wfile.write(b"%x\r\n%s\r\n" % (len(frame), frame))
            self.wfile.flush()
            release.wait(10)

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    url = f"http://127.0.0.1:{server.server_address[1]}"
    try:
        with Client(url).events("ns", member_url=url, timeout=3) as stream:
            assert next(stream) == (0, [{"a": 1}])
    finally:
        release.set()
        server.shutdown()
        server.server_close()


def test_events_a_cut_connection_is_an_error():
    """A chunked stream that stops without its last chunk is not a clean end."""

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *_):
            pass

        def do_GET(self):
            self.send_response(200)
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            self.wfile.write(b"40\r\nevent: head")
            self.close_connection = True

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, args=(0.01,), daemon=True).start()
    url = f"http://127.0.0.1:{server.server_address[1]}"
    try:
        with pytest.raises(StatefsError, match="cut"):
            list(Client(url).events("ns", member_url=url, timeout=3))
    finally:
        server.shutdown()
        server.server_close()


def test_a_query_401_is_exchanged_and_retried_once(stub):
    stub.on("POST", "/auth/token", {"token": "t", "expires_in": 900})
    stub.on("GET", "/api/v1/query/endpoint", {"url": stub.url})
    stub.on("POST", "/api/v1/query", {"error": "expired"}, status=401)
    stub.on("POST", "/api/v1/query", {"columns": [], "rows": []})
    out = stub.client(token=None, cluster_token=None, api_key="sk_x").query("ns", "SELECT 1 FROM rows")
    assert out == {"columns": [], "rows": []}
    assert len([r for r in stub.seen if r["path"] == "/api/v1/query"]) == 2
