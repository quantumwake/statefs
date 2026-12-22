"""Allowed kinds (RFC-0035): the ticket's kinds and the member's refusal."""

import time

import pytest

from statefs_client import AuthError, KindNotAllowedError, StatefsError

from test_go_parity_calls import stub  # noqa: F401  (the recording server)


def ticket(stub, **kinds):
    stub.on("GET", "/auth/ticket", {"ticket": "a.c2ln", "verbs": ["write"], "exp": int(time.time()) + 300, **kinds})


def mints(stub):
    return [r for r in stub.seen if r["path"] == "/auth/ticket"]


@pytest.mark.parametrize("answer, want", [
    ({}, None),
    ({"kinds": []}, []),
    ({"kinds": ["post.comment", "post.claim"]}, ["post.comment", "post.claim"]),
])
def test_write_kinds(stub, answer, want):  # noqa: F811
    ticket(stub, **answer)
    client = stub.client()
    assert client.write_kinds("ns") == want
    assert client.write_kinds("ns") == want
    assert len(mints(stub)) == 1, "the second call uses the cached ticket"
    assert mints(stub)[0]["query"] == "ns=ns&verbs=write"


def test_write_kinds_answers_a_copy(stub):  # noqa: F811
    ticket(stub, kinds=["a"])
    client = stub.client()
    client.write_kinds("ns").append("b")
    assert client.write_kinds("ns") == ["a"]


def test_write_kinds_when_the_directory_mints_none(stub):  # noqa: F811
    stub.on("GET", "/auth/ticket", {"error": "ticket minting not enabled"}, status=404)
    assert stub.client().write_kinds("ns") is None


def test_write_kinds_without_write_access(stub):  # noqa: F811
    stub.on("GET", "/auth/ticket", {"error": "no grant covers write"}, status=403)
    with pytest.raises(AuthError):
        stub.client().write_kinds("ns")


def append_to(stub, answer, status=403):  # noqa: F811
    """One append that the member answers with ``answer``."""
    ticket(stub, kinds=["post.comment"])
    stub.on("POST", "/api/v1/state/ns", answer, status=status, headers={"Content-Type": "application/json"})
    client = stub.client()
    client._leaders["ns"] = stub.url
    client.append("ns", [{"kind": "post.decision"}])


def test_append_raises_the_kind_refusal(stub):  # noqa: F811
    # The member's shape, with a message longer than the error text keeps.
    answer = {"code": "kind_not_allowed", "error": "x" * 300, "kind": "post.\u202edecision", "row": 2}
    with pytest.raises(KindNotAllowedError) as refused:
        append_to(stub, answer)

    err = refused.value
    assert (err.row, err.kind, err.status) == (2, "post.\u202edecision", 403)
    assert str(err).startswith('HTTP 403: {"code": "kind_not_allowed"')
    assert len([r for r in stub.seen if r["method"] == "POST"]) == 1, "not retried"


def test_the_refusal_text_is_printable(stub):  # noqa: F811
    body = '{"code":"kind_not_allowed","error":"a\u202eb","kind":"","row":0}'.encode()
    with pytest.raises(KindNotAllowedError) as refused:
        append_to(stub, body)

    assert "\u202e" not in str(refused.value) and "\\u202e" in str(refused.value)
    assert (refused.value.row, refused.value.kind) == (0, "")


@pytest.mark.parametrize("status, answer", [
    (403, {"error": "forbidden"}),
    (403, b"not json"),
    (400, {"code": "kind_not_allowed", "row": 1}),
])
def test_another_refusal_is_not_a_kind_refusal(stub, status, answer):  # noqa: F811
    with pytest.raises(StatefsError) as refused:
        append_to(stub, answer, status)

    assert not isinstance(refused.value, KindNotAllowedError)


@pytest.mark.parametrize("call", [
    lambda c: c.grant_namespace("bob", "ns", "write", kinds="post.x"),
    lambda c: c.set_team_grant("t", "ns", "write", kinds="post.x"),
    lambda c: c.set_allowed_kinds("ns", "post.x", []),
])
def test_one_string_is_not_a_list_of_kinds(stub, call):  # noqa: F811
    with pytest.raises(TypeError):
        call(stub.client())

    assert not stub.seen


def test_set_allowed_kinds_needs_both_lists(stub):  # noqa: F811
    client = stub.client()
    for everyone, by_grant in ((None, []), (["a"], None)):
        with pytest.raises(TypeError, match="both lists"):
            client.set_allowed_kinds("ns", everyone, by_grant)

    assert not stub.seen


def test_a_kind_refusal_drops_the_write_ticket(stub):  # noqa: F811
    client = stub.client()
    client._tickets.put("ns|read", "r", int(time.time()) + 300)
    with pytest.raises(KindNotAllowedError):
        ticket(stub, kinds=["post.comment"])
        stub.on("POST", "/api/v1/state/ns", {"code": "kind_not_allowed", "error": "no", "kind": "x", "row": 0},
                status=403, headers={"Content-Type": "application/json"})
        client._leaders["ns"] = stub.url
        client.append("ns", [{"kind": "x"}])

    assert len(mints(stub)) == 1, "the append is not sent again"
    assert client._tickets.get("ns|write") is None
    assert client._tickets.get("ns|read") == "r", "the read ticket has no kinds and stays"
    assert client.write_kinds("ns") == ["post.comment"]
    assert len(mints(stub)) == 2, "write_kinds gets a new ticket"


def test_another_refusal_keeps_the_write_ticket(stub):  # noqa: F811
    client = stub.client()
    with pytest.raises(AuthError) as refused:
        ticket(stub, kinds=["post.comment"])
        stub.on("POST", "/api/v1/state/ns", {"error": "forbidden"}, status=403,
                headers={"Content-Type": "application/json"})
        client._leaders["ns"] = stub.url
        client.append("ns", [{"kind": "post.comment"}])

    assert not isinstance(refused.value, KindNotAllowedError)
    assert client.write_kinds("ns") == ["post.comment"]
    assert len(mints(stub)) == 1


@pytest.mark.parametrize("row, kind", [("2", 5), (None, None), (1.5, ["x"])])
def test_a_strange_row_or_kind_still_maps(stub, row, kind):  # noqa: F811
    with pytest.raises(KindNotAllowedError) as refused:
        append_to(stub, {"code": "kind_not_allowed", "error": "no", "kind": kind, "row": row})

    assert (refused.value.row, refused.value.kind) == (0, "")
