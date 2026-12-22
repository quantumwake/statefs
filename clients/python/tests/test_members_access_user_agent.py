"""The calls the parley Python package needs that the Go client does not
have: the tenant's members, the seat access view, a caller-set User-Agent,
and the 426 a directory answers a client below its floor."""

import pytest

from statefs_client import ClientTooOldError, NotFoundError, StatefsError
from test_go_parity_calls import Stub, assert_control, assert_request, rows_frame

UA = "parley/0.10.0 (python)"


@pytest.fixture
def stub():
    s = Stub()
    yield s
    s.close()


# ── tenant_members ─────────────────────────────────────────────────────

FULL_ROWS = [
    {"id": "m1", "identity_id": "i1", "username": "alice", "kind": "person", "tenant": "acme", "is_admin": True,
     "created_at": "2026-12-01T00:00:00Z", "act_as": False},
    {"id": "m2", "identity_id": "i2", "username": "bot", "kind": "agent", "tenant": "acme", "is_admin": False,
     "created_at": "2026-12-02T00:00:00Z", "sponsor": "alice", "retired_at": "2026-12-20T00:00:00Z",
     "act_as": False},
]


def test_tenant_members_answers_the_rows(stub):
    stub.on("GET", "/api/v1/tenant/members", {"members": FULL_ROWS})
    assert stub.client().tenant_members() == FULL_ROWS
    req = stub.one()
    assert_request(req, "GET", "/api/v1/tenant/members")
    assert_control(req)


def test_tenant_members_names_the_tenant_for_an_operator(stub):
    stub.on("GET", "/api/v1/tenant/members", {"members": []})
    assert stub.client().tenant_members(tenant="a&b") == []
    assert_request(stub.one(), "GET", "/api/v1/tenant/members", {"tenant": "a&b"})


def test_tenant_members_of_an_empty_answer(stub):
    stub.on("GET", "/api/v1/tenant/members", {"members": None})
    assert stub.client().tenant_members() == []


def test_tenant_members_refused(stub):
    stub.on("GET", "/api/v1/tenant/members", {"error": "forbidden"}, status=403)
    with pytest.raises(StatefsError) as e:
        stub.client().tenant_members()

    assert e.value.status == 403


# ── access_seat ────────────────────────────────────────────────────────

def item(ns, owner):
    return {"namespace": ns, "display_name": ns.upper(), "kind": "", "owner": owner,
            "effective": {"access": "write", "kinds": None}, "routes": [{"type": "owner", "access": "write",
                                                                         "replaced": False}]}


def test_access_seat_walks_every_page(stub):
    path = "/api/v1/tenant/access/seat"
    stub.on("GET", path, {"items": [item("a", "alice"), item("b", "bob")], "next": "b"})
    stub.on("GET", path, {"items": [item("c", "carol")], "next": "c"})
    stub.on("GET", path, {"items": [], "next": ""})
    got = list(stub.client().access_seat(username="bob", limit=2))
    assert [(i["namespace"], i["owner"]) for i in got] == [("a", "alice"), ("b", "bob"), ("c", "carol")]
    assert [r["query"] for r in stub.seen] == ["username=bob&limit=2", "username=bob&cursor=b&limit=2",
                                              "username=bob&cursor=c&limit=2"]
    for req in stub.seen:
        assert_control(req)


def test_access_seat_names_the_tenant_for_an_operator(stub):
    stub.on("GET", "/api/v1/tenant/access/seat", {"items": [item("a", "alice")], "next": ""})
    assert [i["namespace"] for i in stub.client().access_seat(username="alice", tenant="acme")] == ["a"]
    assert stub.one()["query"] == "username=alice&tenant=acme"


def test_access_seat_of_the_acting_seat_sends_no_query(stub):
    stub.on("GET", "/api/v1/tenant/access/seat", {"items": [item("a", "me")], "next": ""})
    assert [i["namespace"] for i in stub.client().access_seat()] == ["a"]
    assert_request(stub.one(), "GET", "/api/v1/tenant/access/seat")


def test_access_seat_is_lazy(stub):
    stub.on("GET", "/api/v1/tenant/access/seat", {"items": [item("a", "x")], "next": "a"})
    stub.on("GET", "/api/v1/tenant/access/seat", {"items": [item("b", "x")], "next": ""})
    pages = stub.client().access_seat()
    assert stub.seen == []
    assert next(pages)["namespace"] == "a"
    assert len(stub.seen) == 1


def test_access_seat_stops_at_max_pages(stub):
    stub.on("GET", "/api/v1/tenant/access/seat", {"items": [item("a", "x")], "next": "1"})
    stub.on("GET", "/api/v1/tenant/access/seat", {"items": [item("b", "x")], "next": "2"})
    stub.on("GET", "/api/v1/tenant/access/seat", {"items": [item("c", "x")], "next": "3"})
    got = []
    with pytest.raises(StatefsError, match="more than 2 pages"):
        for it in stub.client().access_seat(max_pages=2):
            got.append(it["namespace"])

    assert got == ["a", "b"]
    assert len(stub.seen) == 2


def test_access_seat_refuses_a_cursor_that_does_not_move(stub):
    stub.on("GET", "/api/v1/tenant/access/seat", {"items": [item("a", "x")], "next": "a"})
    with pytest.raises(StatefsError, match="cursor 'a' again"):
        list(stub.client().access_seat())

    assert len(stub.seen) == 2


def test_access_seat_refusals(stub):
    stub.on("GET", "/api/v1/tenant/access/seat", {"error": "no such seat"}, status=404)
    with pytest.raises(NotFoundError):
        list(stub.client().access_seat(username="nobody"))

    with pytest.raises(StatefsError, match="max_pages"):
        list(stub.client().access_seat(max_pages=0))


# ── User-Agent ─────────────────────────────────────────────────────────

def test_the_user_agent_rides_on_every_call(stub):
    """Exchange, directory, ticket, member, enrollment, providers, account
    and live tail: each carries the caller's User-Agent."""
    stub.on("POST", "/auth/token", {"token": "acting", "expires_in": 900})
    stub.on("GET", "/api/v1/tenant/members", {"members": []})
    stub.on("GET", "/api/v1/cluster/route/ns", {"base_url": stub.url})
    stub.on("GET", "/auth/ticket", {"ticket": "h.c2ln", "exp": 4102444800})
    stub.on("GET", "/api/v1/state/ns", {"total_rows": 0})
    stub.on("POST", "/auth/enroll", {"authenticator": {}})
    stub.on("GET", "/auth/providers", {"providers": []})
    stub.on("GET", "/api/v1/account", {"exists": True})
    stub.on("GET", "/api/v1/state/ns/events", rows_frame(1, 0, [{"a": 1}]).encode(),
            headers={"Content-Type": "text/event-stream"})
    c = stub.client(token=None, cluster_token=None, api_key="sk_x", user_agent=UA)
    c.tenant_members()
    c.head("ns")
    c.enroll("en_t", "PK")
    c.providers()
    list(c.events("ns"))
    stub.client(token=None, cluster_token=None, id_token="idt", user_agent=UA).read_account()
    paths = {r["path"] for r in stub.seen}
    assert paths == {"/auth/token", "/api/v1/tenant/members", "/api/v1/cluster/route/ns", "/auth/ticket",
                     "/api/v1/state/ns", "/auth/enroll", "/auth/providers", "/api/v1/account",
                     "/api/v1/state/ns/events"}
    assert {r["headers"]["User-Agent"] for r in stub.seen} == {UA}


def test_the_default_user_agent_is_unchanged(stub):
    import requests

    stub.on("GET", "/api/v1/tenant/members", {"members": []})
    stub.client().tenant_members()
    assert stub.one()["headers"]["User-Agent"] == requests.utils.default_user_agent()


# ── 426 client_too_old ─────────────────────────────────────────────────

TOO_OLD = {
    "error": "client_too_old", "client": "parley", "version": "0.9.2", "min": "0.10.0",
    "message": "parley 0.9.2 is older than 0.10.0, the oldest version that this directory accepts. "
               "Upgrade parley, then try again: parley upgrade.",
    "upgrade": ["parley upgrade", "claude plugin update parley@parley"],
}


@pytest.mark.parametrize("call,method,path", [
    (lambda c: c.tenant_members(), "GET", "/api/v1/tenant/members"),
    (lambda c: c.token, "POST", "/auth/token"),
    (lambda c: c.providers(), "GET", "/auth/providers"),
    (lambda c: c.enroll("en_t", "PK"), "POST", "/auth/enroll"),
])
def test_client_too_old_raises_with_the_upgrade_steps(stub, call, method, path):
    stub.on(method, path, TOO_OLD, status=426)
    c = stub.client(token=None, cluster_token=None, api_key="sk_x", user_agent="parley/0.9.2")
    with pytest.raises(ClientTooOldError) as e:
        call(c)

    err = e.value
    assert isinstance(err, StatefsError)
    assert (err.status, err.client, err.version, err.min_version) == (426, "parley", "0.9.2", "0.10.0")
    assert err.upgrade == TOO_OLD["upgrade"]
    assert err.message == TOO_OLD["message"]
    assert str(err) == "HTTP 426: " + TOO_OLD["message"]
    assert stub.seen[-1]["headers"]["User-Agent"] == "parley/0.9.2"


def test_client_too_old_without_a_message_names_the_steps(stub):
    stub.on("GET", "/api/v1/tenant/members", dict(TOO_OLD, message="", upgrade=["parley\x1b[2J upgrade"]),
            status=426)
    with pytest.raises(ClientTooOldError) as e:
        stub.client().tenant_members()

    assert str(e.value) == ("HTTP 426: parley 0.9.2 is older than 0.10.0, the oldest this directory accepts; "
                            r"upgrade with: parley\x1b[2J upgrade")


def test_another_426_is_a_plain_error(stub):
    stub.on("GET", "/api/v1/tenant/members", {"error": "something else"}, status=426)
    with pytest.raises(StatefsError) as e:
        stub.client().tenant_members()

    assert not isinstance(e.value, ClientTooOldError)
    assert e.value.status == 426
