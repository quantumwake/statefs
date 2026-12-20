"""One 404 at the credential exchange must not make the API key the bearer for
the life of the client."""

import pytest

from statefs_client.client import Client, NotFoundError, StatefsError


class _Answer:
    headers = {}

    def __init__(self, status, text):
        self.status_code, self.text = status, text

    def json(self):
        return {"token": "acting", "expires_in": 900}


def _client(monkeypatch, status, text):
    """A client with an API key. Its directory answers the first exchange with
    status and text, and each one after it with a token."""
    answers = [_Answer(status, text)]
    c = Client("http://directory.example", api_key="sk_key")
    monkeypatch.setattr(c, "_request", lambda *a, **kw: answers.pop() if answers else _Answer(200, "{}"))
    return c


@pytest.mark.parametrize("status,text,error", [
    (404, '{"error":"not found"}', NotFoundError),
    (404, "<html>404 Not Found</html>", NotFoundError),
    (404, "", NotFoundError),
    (503, '{"error":"identity not enabled"}', StatefsError),
    (502, "404 page not found", StatefsError),
])
def test_one_missing_exchange_fails_only_that_call(monkeypatch, status, text, error):
    c = _client(monkeypatch, status, text)
    with pytest.raises(error):
        c._bearer()

    assert [c._bearer(), c._bearer()] == ["acting", "acting"]


def test_no_exchange_route_sends_the_key_for_one_call(monkeypatch):
    c = _client(monkeypatch, 404, "404 page not found\n")
    assert [c._bearer(), c._bearer(), c._bearer()] == ["sk_key", "acting", "acting"]
