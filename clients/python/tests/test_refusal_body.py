"""A refusal's body is read only up to the 8 KiB an error keeps: a huge
body on a streamed answer costs no memory, and both readers of it (the
426 check and the error) see the same text."""

import io

import requests

from statefs_client.client import _BODY_KEPT, _http_error, _too_old


def streamed(status: int, body: bytes) -> requests.Response:
    resp = requests.Response()
    resp.status_code = status
    resp.raw = io.BytesIO(body)
    resp.encoding = "utf-8"
    return resp


def test_a_huge_refusal_body_is_not_read_past_the_kept_part():
    big = b"x" * (64 << 20)
    resp = streamed(500, big)
    err = _http_error(resp)
    assert resp.raw.tell() <= _BODY_KEPT
    assert err.body == "x" * _BODY_KEPT
    assert err.status == 500


def test_the_426_check_and_the_error_read_the_body_once():
    body = b'{"error": "other"}' + b" " * (1 << 20)
    resp = streamed(426, body)
    assert _too_old(resp) is None
    err = _http_error(resp)
    assert err.body.startswith('{"error": "other"}')
    assert resp.raw.tell() <= _BODY_KEPT
