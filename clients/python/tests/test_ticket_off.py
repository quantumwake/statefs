"""One namespace that is gone must not turn the tickets off for the others."""

import pytest

from statefs_client.client import AuthError, Client, NotFoundError


class _Answer:
    def __init__(self, status, text):
        self.status_code, self.text, self.headers = status, text, {}

    def json(self):
        return {"ticket": "e30.AAAA", "exp": 4102444800}


def _client(monkeypatch, status, text):
    """A client whose directory answers status and text for "gone", and a
    ticket for any other namespace. asked is the list of what it was asked."""
    asked = []
    c = Client("http://directory.example", token="acting")

    def request(method, base, path, **kw):
        asked.append(path)
        return _Answer(status, text) if "ns=gone" in path else _Answer(200, "")

    monkeypatch.setattr(c, "_request", request)
    monkeypatch.setattr(c, "_bearer", lambda: "acting")
    return c, asked


@pytest.mark.parametrize("status,text,error", [
    (404, '{"error":"namespace not pinned"}', NotFoundError),
    (404, "<html>404 Not Found</html>", NotFoundError),
    (404, "", NotFoundError),
    (404, "[]", NotFoundError),
    (403, '{"error":"no access to this namespace"}', AuthError),
])
def test_one_missing_namespace_keeps_the_tickets_of_the_others(monkeypatch, status, text, error):
    c, _ = _client(monkeypatch, status, text)
    with pytest.raises(error):
        c._grant_ticket("gone", "read")

    assert c._grant_ticket("mine", "read") == "e30.AAAA"


@pytest.mark.parametrize("text", ['{"error":"ticket minting not enabled"}', "ticket minting not enabled\n"])
def test_minting_off_is_asked_once(monkeypatch, text):
    c, asked = _client(monkeypatch, 404, text)
    for _ in range(3):
        assert c._grant_ticket("gone", "read") is None

    assert len(asked) == 1


def test_no_ticket_route_is_not_remembered(monkeypatch):
    c, _ = _client(monkeypatch, 404, "404 page not found\n")
    assert c._grant_ticket("gone", "read") is None
    assert c._grant_ticket("mine", "read") == "e30.AAAA"
