"""RFC-0022 D-M8/D-M9 client mapping — over_write_budget and row_too_large.

Unlike test_client.py's scripted-stub-server tests, these build a
``requests.Response`` directly and call ``Client._over_budget``/``Client._json``
on it: no network, no login/token exchange, so they are unaffected by
whatever pre-existing issue trips the stub-server fixture (confirmed present
on main before this branch's changes — see the PR description)."""

import json
from typing import Optional

import pytest
import requests

from statefs_client import Client, OverBudgetError, TooLargeError


def _response(status: int, body: dict, headers: Optional[dict] = None) -> requests.Response:
    resp = requests.Response()
    resp.status_code = status
    resp._content = json.dumps(body).encode()
    resp.headers.update(headers or {})
    return resp


def test_over_write_budget_maps_like_over_memory_budget():
    """RFC-0022 D-M8: "over_write_budget" must be wrapped exactly the way
    "over_memory_budget" already is — same typed error, same Retry-After
    handling."""
    resp = _response(503, {"error": "write budget in use", "code": "over_write_budget"},
                      {"Retry-After": "1"})
    err = Client._over_budget(resp)
    assert isinstance(err, OverBudgetError)
    assert err.retry_after == 1.0


def test_over_memory_budget_still_maps():
    resp = _response(503, {"error": "block budget in use", "code": "over_memory_budget"},
                      {"Retry-After": "2"})
    err = Client._over_budget(resp)
    assert isinstance(err, OverBudgetError)
    assert err.retry_after == 2.0


def test_plain_503_is_not_over_budget():
    """A leadership-in-motion 503 (no code, or an unrelated one) must NOT be
    mistaken for a budget refusal — see Client.append's docstring."""
    resp = _response(503, {"error": "leader unknown"})
    assert Client._over_budget(resp) is None


def test_row_too_large_raises_too_large_error():
    """RFC-0022 D-M9: a 413 "row_too_large" answer must raise TooLargeError,
    the Python equivalent of the Go client's IsTooLarge."""
    resp = _response(413, {"error": "record 3 is over the row limit", "code": "row_too_large"})
    with pytest.raises(TooLargeError):
        Client()._json(resp)


def test_append_too_large_still_raises_too_large_error():
    resp = _response(413, {"error": "append body exceeds the limit", "code": "append_too_large"})
    with pytest.raises(TooLargeError):
        Client()._json(resp)
