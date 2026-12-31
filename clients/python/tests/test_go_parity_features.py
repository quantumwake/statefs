"""The Go client's features that are not Client methods: replica reads,
in-cluster member URLs, the in-process id-token source, the sign-in
helpers, ``printable`` and the error classes. Cases follow the Go tests
(client/readmode_test.go, signin_test.go, printable_test.go)."""

from collections import Counter

import pytest

import statefs_client
from statefs_client import (
    AuthError,
    Client,
    LeadershipUnsettled,
    NoProviderError,
    NotServableError,
    Pick,
    ReadMode,
    Replica,
    StatefsError,
    Target,
    UnauthenticatedError,
    account_orgs,
    choose_tenants,
    parse_invitation,
    pick_org,
    pick_provider,
    printable,
    same_issuer,
)
from test_go_parity_calls import Stub, rows_frame

# A port nothing listens on: a read sent there fails at once.
DEAD = "http://127.0.0.1:9"


@pytest.fixture
def stub():
    s = Stub()
    yield s
    s.close()


# ── replica reads (Go: Target.ReadURLFor) ──────────────────────────────

def read_target():
    """A leader and three replicas at different positions, one suspect."""
    return Target(namespace="ns", node_id="g", base_url="http://group", primary="http://leader",
                  replicas=(Replica(base_url="http://r-ahead", position=90),
                            Replica(base_url="http://r-suspect", position=95, suspect=True),
                            Replica(base_url="http://r-behind", position=40)))


def picks(t, mode, at_least=0, draws=400):
    return Counter(t.read_url_for(mode, at_least) for _ in range(draws))


@pytest.mark.parametrize("mode", [ReadMode.PRIMARY_ONLY, "primary-only", "", None, "nonsense"])
def test_primary_only_and_unknown_modes_read_the_leader(mode):
    assert picks(read_target(), mode) == {"http://leader": 400}


def test_replica_first_spreads_over_eligible_replicas():
    got = picks(read_target(), "replica-first", draws=2000)
    assert set(got) == {"http://r-ahead", "http://r-behind"}
    assert min(got.values()) > 800


def test_at_least_excludes_replicas_behind():
    assert picks(read_target(), ReadMode.REPLICA_FIRST, 50) == {"http://r-ahead": 400}


def test_replica_first_falls_back_to_the_leader_then_the_group():
    t = read_target()
    assert picks(t, ReadMode.REPLICA_FIRST, 1000) == {"http://leader": 400}
    assert Target(primary="http://leader").read_url_for(ReadMode.REPLICA_FIRST) == "http://leader"
    assert Target(base_url="http://group").read_url_for(ReadMode.REPLICA_FIRST, 5) == "http://group"
    assert Target().read_url_for(ReadMode.ANY) == ""


def test_any_includes_the_leader():
    assert set(picks(read_target(), ReadMode.ANY, draws=2000)) == {"http://leader", "http://r-ahead",
                                                                    "http://r-behind"}


def test_in_cluster_urls_prefer_the_control_url():
    t = Target(primary="http://leader", primary_control="http://leader.pod",
               replicas=(Replica(base_url="http://r", control_url="http://r.pod", position=9),
                         Replica(base_url="http://s", position=9)))
    assert t.in_cluster_read_url() == "http://leader.pod"
    assert {t.in_cluster_read_url_for("replica-first") for _ in range(400)} == {"http://r.pod", "http://s"}
    assert {t.read_url_for("replica-first") for _ in range(400)} == {"http://r", "http://s"}
    assert Target(primary="http://leader").in_cluster_read_url() == "http://leader"


def test_target_from_the_route_answer(stub):
    stub.on("GET", "/api/v1/cluster/route/ns", {
        "namespace": "ns", "node_id": "g", "base_url": "http://group",
        "primary": {"base_url": "http://leader", "control_url": "http://leader.pod"},
        "replicas": [{"base_url": "http://r1", "control_url": "http://r1.pod", "status": "SUSPECT", "position": 7},
                     {"base_url": "http://r2", "status": "ACTIVE", "position": 3}],
    })
    t = stub.client().target("ns")
    assert t == Target(namespace="ns", node_id="g", base_url="http://group", primary="http://leader",
                       primary_control="http://leader.pod",
                       replicas=(Replica("http://r1", "http://r1.pod", 7, True), Replica("http://r2", "", 3, False)))


def route_with_replica(stub, leader, replica, position=5):
    stub.on("GET", "/api/v1/cluster/route/ns", {
        "node_id": "g", "primary": {"base_url": leader},
        "replicas": [{"base_url": replica, "status": "ACTIVE", "position": position}]})


def test_scan_reads_from_a_replica(stub):
    route_with_replica(stub, DEAD, stub.url)
    stub.on("GET", "/api/v1/state/ns", {"total_rows": 2})
    stub.on("GET", "/api/v1/state/ns", {"records": [{"a": 1}, {"a": 2}]})
    c = stub.client(token=None, cluster_token=None)
    assert list(c.scan("ns", read_mode=ReadMode.REPLICA_FIRST)) == [{"a": 1}, {"a": 2}]
    reads = [r["query"] for r in stub.seen if r["path"] == "/api/v1/state/ns"]
    assert reads == ["offset=0&limit=0", "offset=0&limit=2"]


def test_a_replica_behind_at_least_is_not_read(stub):
    route_with_replica(stub, stub.url, DEAD, position=5)
    stub.on("GET", "/api/v1/state/ns", {"total_rows": 7})
    c = stub.client(token=None, cluster_token=None)
    assert c.head("ns", read_mode="replica-first", at_least=6) == 7


def test_a_replica_read_asks_the_directory_each_time(stub):
    route_with_replica(stub, DEAD, stub.url)
    stub.on("GET", "/api/v1/state/ns", {"total_rows": 1})
    c = stub.client(token=None, cluster_token=None)
    c.head("ns", read_mode="replica-first")
    c.head("ns", read_mode="replica-first")
    assert len([r for r in stub.seen if r["path"] == "/api/v1/cluster/route/ns"]) == 2


def test_events_from_a_replica(stub):
    route_with_replica(stub, DEAD, stub.url)
    stub.on("GET", "/api/v1/state/ns/events", rows_frame(1, 0, [{"a": 1}]).encode(),
            headers={"Content-Type": "text/event-stream"})
    stream = stub.client(token=None, cluster_token=None).events("ns", read_mode=ReadMode.REPLICA_FIRST)
    assert list(stream) == [(0, [{"a": 1}])]


def test_a_replica_scan_keeps_one_member_for_the_head_and_every_page(stub):
    """Two live replicas: the scan asks the route once, and the head and
    all three pages go to the member it picked."""
    other = Stub()
    try:
        replicas = [{"base_url": s.url, "status": "ACTIVE", "position": 6} for s in (stub, other)]
        stub.on("GET", "/api/v1/cluster/route/ns", {"node_id": "g", "primary": {"base_url": DEAD},
                                                    "replicas": replicas})
        for s in (stub, other):
            s.on("GET", "/api/v1/state/ns", {"total_rows": 6})
            for page in range(3):
                s.on("GET", "/api/v1/state/ns", {"records": [{"a": 2 * page}, {"a": 2 * page + 1}]})

        c = stub.client(token=None, cluster_token=None)
        rows = list(c.scan("ns", page=2, read_mode=ReadMode.REPLICA_FIRST))
        assert rows == [{"a": i} for i in range(6)]
        assert len([r for r in stub.seen if r["path"] == "/api/v1/cluster/route/ns"]) == 1
        reads = [[r["query"] for r in s.seen if r["path"] == "/api/v1/state/ns"] for s in (stub, other)]
        assert sorted(reads, key=len) == [[], ["offset=0&limit=0", "offset=0&limit=2", "offset=2&limit=2",
                                              "offset=4&limit=2"]]
    finally:
        other.close()


def test_in_cluster_replica_reads_use_the_control_url(stub):
    stub.on("GET", "/api/v1/cluster/route/ns", {
        "node_id": "g", "primary": {"base_url": DEAD},
        "replicas": [{"base_url": DEAD, "control_url": stub.url, "status": "ACTIVE", "position": 5}]})
    stub.on("GET", "/api/v1/state/ns", {"total_rows": 4})
    c = stub.client(token=None, cluster_token=None, in_cluster=True)
    assert c.head("ns", read_mode=ReadMode.REPLICA_FIRST) == 4


def test_in_cluster_reads_and_writes_use_the_control_url(stub):
    stub.on("GET", "/api/v1/cluster/route/ns", {"primary": {"base_url": DEAD, "control_url": stub.url}})
    stub.on("GET", "/api/v1/state/ns", {"total_rows": 3})
    stub.on("POST", "/api/v1/state/ns", {"offset": 3, "count": 1})
    c = stub.client(token=None, cluster_token=None, in_cluster=True)
    assert c.head("ns") == 3
    assert c.append("ns", [{"a": 1}]) == {"offset": 3, "count": 1}


def test_in_cluster_append_asks_the_directory_after_a_307(stub):
    """A 307 names the leader's EXTERNAL URL, which a caller inside the
    cluster cannot reach: it asks the directory for the control URL."""
    stub.on("GET", "/api/v1/cluster/route/ns", {"primary": {"base_url": DEAD, "control_url": stub.url}})
    stub.on("POST", "/api/v1/state/ns", {"leader_url": DEAD}, status=307)
    stub.on("POST", "/api/v1/state/ns", {"offset": 0, "count": 1})
    c = stub.client(token=None, cluster_token=None, in_cluster=True)
    assert c.append("ns", [{"a": 1}]) == {"offset": 0, "count": 1}
    assert len([r for r in stub.seen if r["path"] == "/api/v1/cluster/route/ns"]) == 2


def test_in_cluster_append_backs_off_before_asking_the_directory_again(stub, monkeypatch):
    """A directory that still names the old member while every member
    answers 307: the client waits 0.3 s, 0.6 s, ... before each new route
    lookup (as for a 503), then gives up after max_attempts."""
    slept = []
    monkeypatch.setattr("statefs_client.client.time.sleep", slept.append)
    stub.on("GET", "/api/v1/cluster/route/ns", {"primary": {"base_url": DEAD, "control_url": stub.url}})
    stub.on("POST", "/api/v1/state/ns", {"leader_url": DEAD}, status=307)
    c = stub.client(token=None, cluster_token=None, in_cluster=True)
    with pytest.raises(LeadershipUnsettled):
        c.append("ns", [{"a": 1}], max_attempts=4)

    assert slept == pytest.approx([0.3, 0.6, 0.9, 1.2])
    assert len([r for r in stub.seen if r["path"] == "/api/v1/state/ns"]) == 4
    assert len([r for r in stub.seen if r["path"] == "/api/v1/cluster/route/ns"]) == 4


# ── the in-process id-token source (Go: IDTokenSource) ─────────────────

def test_id_token_source_is_asked_on_every_exchange(stub):
    tokens = iter(["idt-1", "idt-2"])
    stub.on("POST", "/auth/token", {"token": "a1", "expires_in": 0})
    stub.on("POST", "/auth/token", {"token": "a2", "expires_in": 0})
    c = Client(stub.url, id_token_source=lambda: next(tokens), tenant="acme")
    assert (c.token, c.token) == ("a1", "a2")
    assert [r["body"] for r in stub.seen] == [{"tenant": "acme", "id_token": "idt-1"},
                                              {"tenant": "acme", "id_token": "idt-2"}]


def test_drop_token_signs_in_again(stub):
    stub.on("POST", "/auth/token", {"token": "a1", "expires_in": 900})
    stub.on("POST", "/auth/token", {"token": "a2", "expires_in": 900})
    c = Client(stub.url, id_token_source=lambda: "idt", tenant="acme")
    assert (c.token, c.token) == ("a1", "a1")
    c.drop_token()
    assert c.token == "a2"

    fixed = Client(stub.url, token="pre-issued")
    fixed.drop_token()
    assert fixed.token == "pre-issued"
    assert len(stub.seen) == 2


def test_id_token_source_feeds_the_account_routes(stub):
    stub.on("GET", "/api/v1/account", {"exists": True})
    assert Client(stub.url, id_token_source=lambda: " idt \n").read_account() == {"exists": True}
    assert stub.one()["headers"]["Authorization"] == "Bearer idt"


def test_id_token_precedence():
    c = Client("http://d", id_token="given", id_token_source=lambda: "source", id_token_command="echo command")
    assert c.credentials.fresh_id_token() == "given"
    c = Client("http://d", id_token_source=lambda: "source", id_token_command="echo command")
    assert c.credentials.fresh_id_token() == "source"


@pytest.mark.parametrize("source,words", [
    (lambda: (_ for _ in ()).throw(RuntimeError("idp down")), "idp down"),
    (lambda: "", "empty"),
    (lambda: "two tokens", "exactly one token"),
    (lambda: None, "must answer a str"),
])
def test_id_token_source_failures(source, words):
    with pytest.raises(ValueError, match=words):
        Client("http://d", id_token_source=source).credentials.fresh_id_token()


# ── sign-in helpers (Go: signin_test.go) ───────────────────────────────

@pytest.mark.parametrize("slugs,asked,current,want", [
    ([], "", "", ("", Pick.NONE)),
    (["a"], "", "", ("a", Pick.ONE)),
    (["a", "b"], "", "", ("", Pick.ASK)),
    (["a", "b"], "", "b", ("b", Pick.ONE)),
    (["a", "b"], "a", "b", ("a", Pick.ONE)),
    (["a", "b"], "", "z", ("", Pick.ASK)),
])
def test_pick_org(slugs, asked, current, want):
    assert pick_org(slugs, asked, current) == want


def test_pick_org_refuses_an_org_not_held():
    with pytest.raises(StatefsError, match="its organizations: a, b"):
        pick_org(["a", "b"], "z")

    with pytest.raises(StatefsError, match="it holds none"):
        pick_org([], "z")


def test_account_orgs():
    account = {"tenants": [{"slug": "c", "is_admin": True}, {"slug": "a"}], "mapped_tenants": ["b", "a"]}
    assert account_orgs(account) == [{"slug": "a", "mapped": False}, {"slug": "b", "mapped": True},
                                     {"slug": "c", "is_admin": True, "mapped": False}]
    assert account_orgs({}) == []


def test_choose_tenants_from_a_real_exchange(stub):
    stub.on("POST", "/auth/token", {"error": "choose a tenant", "memberships": ["acme", "other"]}, status=400)
    with pytest.raises(StatefsError) as e:
        Client(stub.url, api_key="sk_x").token

    assert choose_tenants(e.value) == ["acme", "other"]


def test_choose_tenants_of_other_errors():
    assert choose_tenants(StatefsError('token exchange: HTTP 400: {"error":"choose a tenant","memberships":["a"]}')) \
        == ["a"]
    assert choose_tenants(StatefsError("HTTP 401: {}")) == []
    assert choose_tenants(None) == []


@pytest.mark.parametrize("text,code", [("inv_abc", "inv_abc"), ("https://home.example/join#inv_abc", "inv_abc"),
                                       ("  https://home.example/join# inv-1_x \n", "inv-1_x")])
def test_parse_invitation(text, code):
    assert parse_invitation(text) == code


@pytest.mark.parametrize("bad", ["", "https://home.example/join", "a b", "https://home.example/join#"])
def test_parse_invitation_refuses(bad):
    with pytest.raises(StatefsError):
        parse_invitation(bad)


def test_pick_provider():
    one = {"issuer": "https://idp.example.test/", "client_id": "cli"}
    two = {"issuer": "https://other.example.test", "client_id": "cli2"}
    assert pick_provider([one]) == one
    assert pick_provider([one, two], "https://idp.example.test") == one
    assert same_issuer("https://a/", "https://a") and not same_issuer("https://a", "https://b")
    with pytest.raises(NoProviderError):
        pick_provider([])

    with pytest.raises(StatefsError, match="several"):
        pick_provider([one, two])

    with pytest.raises(StatefsError, match="does not list issuer"):
        pick_provider([one], "https://nope.example.test")

    with pytest.raises(StatefsError, match="no issuer or client_id"):
        pick_provider([{"issuer": "https://idp.example.test"}])


# ── printable and the error classes ────────────────────────────────────

@pytest.mark.parametrize("text,want", [
    ("", ""),
    ('{"error":"it\'s used \\ gone"}', '{"error":"it\'s used \\ gone"}'),
    ("Zoë 日本 · ok", "Zoë 日本 · ok"),
    ("a\nenrolled: b", r"a\nenrolled: b"),
    ("a\x1b[2Jb", r"a\x1b[2Jb"),
    ("\x1b]0;title\x07", r"\x1b]0;title\a"),
    ("a\u202eb", r"a\u202eb"),
    ("a\u009bb", r"a\u009bb"),
    ("a\r\tb", r"a\r\tb"),
    ("a\U000e0001b", r"a\U000e0001b"),
])
def test_printable(text, want):
    assert printable(text) == want


@pytest.mark.parametrize("status,error,not_error", [
    (401, UnauthenticatedError, None), (403, AuthError, UnauthenticatedError), (507, NotServableError, None)])
def test_errors_by_status(stub, status, error, not_error):
    stub.on("GET", "/api/v1/tenant/teams", b'{"error":"no\x1b[2J"}', status=status)
    with pytest.raises(error) as e:
        stub.client().list_teams()

    assert not_error is None or not isinstance(e.value, not_error)
    assert (e.value.status, e.value.body) == (status, '{"error":"no\x1b[2J"}')
    assert str(e.value) == f'HTTP {status}: {{"error":"no\\x1b[2J"}}'


def test_an_error_keeps_at_most_8_kib_of_the_body(stub):
    body = "x" * (20 << 10)
    stub.on("GET", "/api/v1/tenant/teams", body.encode(), status=500)
    with pytest.raises(StatefsError) as e:
        stub.client().list_teams()

    assert e.value.body == body[:8 << 10]
    assert str(e.value) == "HTTP 500: " + "x" * 200


def test_a_401_is_an_auth_error(stub):
    stub.on("GET", "/api/v1/tenant/teams", {"error": "expired"}, status=401)
    with pytest.raises(AuthError):
        stub.client().list_teams()


def test_invite_person_and_whoami_need_a_credential(stub):
    c = stub.client(token=None, cluster_token=None)
    with pytest.raises(StatefsError, match="acting token"):
        c.invite_person("a@example.test")

    with pytest.raises(StatefsError, match="needs a credential"):
        c.whoami()

    assert stub.seen == []


def test_providers_answer_that_is_not_json(stub):
    stub.on("GET", "/auth/providers", b"<html>")
    with pytest.raises(StatefsError, match="not a provider list"):
        stub.client().providers()


def test_the_ticket_names_the_namespace_escaped(stub):
    stub.on("GET", "/api/v1/cluster/route/a%26b", {"base_url": stub.url})
    stub.on("GET", "/auth/ticket", {"error": "ticket minting not enabled"}, status=404)
    stub.on("GET", "/api/v1/state/a&b", {"total_rows": 0})
    stub.client(cluster_token=None).head("a&b")
    ticket = next(r for r in stub.seen if r["path"] == "/auth/ticket")
    assert ticket["query"] == "ns=a%26b&verbs=read"


# ── what the package exported before stays importable ──────────────────

BEFORE = ["Client", "StatefsError", "AuthError", "NotFoundError", "CordonedError", "DurabilityNotConfirmed",
          "LeadershipUnsettled", "OverBudgetError", "TooLargeError"]


@pytest.mark.parametrize("name", BEFORE)
def test_old_imports_still_work(name):
    import statefs_client.client as client_module

    assert getattr(statefs_client, name) is getattr(client_module, name)
    assert name in statefs_client.__all__
