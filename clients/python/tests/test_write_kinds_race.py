"""write_kinds reads a ticket and its kinds in one step. When another
thread drops the entry in between (a kind refusal, a 401, a wrong group),
the answer is fetched again: a dropped entry is never read as "no rules",
which would say that every kind is allowed."""
import time

import pytest

from statefs_client import StatefsError
from test_go_parity_calls import stub  # noqa: F401

TICKET = {"ticket": "a.c2ln", "verbs": ["write"], "kinds": []}


def answer():
    return dict(TICKET, exp=int(time.time()) + 300)


def test_a_drop_between_the_two_reads_is_fetched_again(stub):  # noqa: F811
    stub.on("GET", "/auth/ticket", answer())
    stub.on("GET", "/auth/ticket", answer())
    client = stub.client()
    real = client._grant_ticket
    drops = []

    def then_another_thread_drops_once(ns, verb):
        raw = real(ns, verb)
        if not drops:
            drops.append(1)
            client._tickets.drop(f"{ns}|{verb}")
        return raw

    client._grant_ticket = then_another_thread_drops_once
    assert client.write_kinds("ns") == [], "the rules say that nothing is allowed"


def test_a_ticket_that_is_always_dropped_is_an_error_not_no_rules(stub):  # noqa: F811
    for _ in range(3):
        stub.on("GET", "/auth/ticket", answer())
    client = stub.client()
    real = client._grant_ticket

    def always_dropped(ns, verb):
        raw = real(ns, verb)
        client._tickets.drop(f"{ns}|{verb}")
        return raw

    client._grant_ticket = always_dropped
    with pytest.raises(StatefsError, match="dropped while it was read"):
        client.write_kinds("ns")
