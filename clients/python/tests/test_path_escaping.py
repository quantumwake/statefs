"""A name goes into a directory path as ONE escaped segment: a ``/``,
``?``, ``#`` or space in a namespace, team or invitation id cannot reach
another route. A name that is empty or only dots is refused before any
request: requests decodes ``%2E`` and removes dot segments, so it would
climb the path."""

import pytest

from statefs_client import StatefsError
from statefs_client.paths import segment
from test_go_parity_calls import Stub

# name -> how it must appear in the path the server receives
NAMES = {
    "a/b": "a%2Fb",
    "x/../../tenants/t": "x%2F..%2F..%2Ftenants%2Ft",
    "a?b=c": "a%3Fb%3Dc",
    "a#b": "a%23b",
    "a b": "a%20b",
    "50%": "50%25",
}

NS = "/api/v1/cluster/namespaces/"

# (call, method, path template) — {} is where the escaped name goes
CALLS = {
    # the six older directory methods
    "namespace": (lambda c, n: c.namespace(n), "GET", NS + "{}"),
    "set_durability": (lambda c, n: c.set_durability(n, "sync"), "POST", NS + "{}/durability"),
    "cordon": (lambda c, n: c.cordon(n), "POST", NS + "{}/cordon"),
    "uncordon": (lambda c, n: c.cordon(n, on=False), "POST", NS + "{}/uncordon"),
    "restore_namespace": (lambda c, n: c.restore_namespace(n), "POST", NS + "{}/restore"),
    "route": (lambda c, n: c.route(n), "GET", "/api/v1/cluster/route/{}"),
    "set_indexes": (lambda c, n: c.set_indexes(n, []), "PATCH", NS + "{}/indexes"),
    # the namespace path of the newer methods
    "enrich_scope": (lambda c, n: c.enrich_scope(n, {"k": "v"}), "PATCH", NS + "{}"),
    "delete_namespace_result": (lambda c, n: c.delete_namespace_result(n), "DELETE", NS + "{}"),
    "index_detail": (lambda c, n: c.index_detail(n), "GET", NS + "{}/indexes"),
    "drop_index": (lambda c, n: c.drop_index("ns", n), "DELETE", NS + "ns/indexes/{}"),
    # the team path
    "rename_team": (lambda c, n: c.rename_team(n, "new"), "PATCH", "/api/v1/tenant/teams/{}"),
    "delete_team": (lambda c, n: c.delete_team(n), "DELETE", "/api/v1/tenant/teams/{}"),
    "add_team_member": (lambda c, n: c.add_team_member(n, n), "PUT", "/api/v1/tenant/teams/{0}/members/{0}"),
    "set_team_grant": (lambda c, n: c.set_team_grant(n, "ns", "read"), "PUT", "/api/v1/tenant/teams/{}/grants"),
    # the operator plane
    "resolve": (lambda c, n: c.resolve(n), "POST", "/api/v1/cluster/resolve/{}"),
    "delete_tenant": (lambda c, n: c.delete_tenant(n), "DELETE", "/api/v1/cluster/tenants/{}"),
    "group_instances": (lambda c, n: c.group_instances(n), "GET", "/api/v1/cluster/groups/{}/instances"),
    # the invitation id
    "revoke_invitation": (lambda c, n: c.revoke_invitation(n), "DELETE", "/api/v1/tenant/invitations/{}"),
}


@pytest.fixture
def stub():
    s = Stub()
    yield s
    s.close()


@pytest.mark.parametrize("name", NAMES)
@pytest.mark.parametrize("call", CALLS)
def test_a_name_is_one_escaped_segment(stub, call, name):
    run, method, template = CALLS[call]
    path = template.format(NAMES[name])
    stub.on(method, path, {})
    run(stub.client(), name)
    req = stub.one()
    assert (req["method"], req["path"], req["query"]) == (method, path, "")


@pytest.mark.parametrize("name", ["", ".", ".."])
@pytest.mark.parametrize("call", CALLS)
def test_an_empty_or_dot_name_is_refused_before_any_request(stub, call, name):
    with pytest.raises(StatefsError, match="cannot be a name"):
        CALLS[call][0](stub.client(), name)

    assert stub.seen == []


@pytest.mark.parametrize("name,want", list(NAMES.items()) + [("...", "..."), ("a.b", "a.b"), (".a", ".a")])
def test_segment(name, want):
    assert segment(name) == want
