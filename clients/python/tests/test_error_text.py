"""Each error made from a server's answer shows the server's words through
``printable``: a control character (ESC, U+009B, the C1 CSI) or a mark that
turns the direction of the text (U+202E) reaches the message as its escape,
never as the character itself.

A JSON string cannot hold a raw ESC (the parser refuses it), so a path that
must first parse the body as JSON gets ESC through the JSON escape
``\\u001b`` where it reads a JSON field, and DEL (U+007F, a control
character that JSON may hold raw) where it shows the body's raw text."""

import json

import pytest

from statefs_client import DirectoryError, OverBudgetError, PassphraseRequiredError, StatefsError
from test_go_parity_calls import Stub, tail

HOSTILE = ("\x1b", "\x7f", "\u009b", "\u202e")
JSON = {"Content-Type": "application/json"}
TEXT = {"Content-Type": "text/plain; charset=utf-8"}


@pytest.fixture
def stub():
    s = Stub()
    yield s
    s.close()


def assert_shown_safely(text, *escapes):
    for ch in HOSTILE:
        assert ch not in text, f"{ch!r} reached the message: {text!r}"

    for escape in escapes:
        assert escape in text, f"{escape} missing from {text!r}"


def test_an_over_budget_refusal_shows_the_body_safely(stub):
    stub.on("GET", "/api/v1/cluster/route/ns", {"base_url": stub.url})
    body = '{"code":"over_memory_budget","error":"a\x7fb\u009bc\u202ed"}'.encode()
    stub.on("POST", "/api/v1/state/ns", body, status=503, headers=JSON)
    with pytest.raises(OverBudgetError) as e:
        stub.client(cluster_token=None, token=None).append("ns", [{"a": 1}])

    assert_shown_safely(str(e.value), r"\x7f", r"\u009b", r"\u202e")


def test_a_passphrase_refusal_shows_the_body_safely(stub):
    body = '{"code":"passphrase_required","error":"a\x7fb\u009bc\u202ed"}'.encode()
    stub.on("POST", "/auth/enroll", body, status=401, headers=JSON)
    with pytest.raises(PassphraseRequiredError) as e:
        stub.client().enroll("en_t", "PK")

    assert_shown_safely(str(e.value), r"\x7f", r"\u009b", r"\u202e")


def test_a_providers_refusal_shows_the_body_safely(stub):
    stub.on("GET", "/auth/providers", "no\x1b[2J \u009b2J \u202eeman".encode(), status=500, headers=TEXT)
    with pytest.raises(StatefsError) as e:
        stub.client().providers()

    assert_shown_safely(str(e.value), r"\x1b[2J", r"\u009b2J", r"\u202eeman")


@pytest.mark.parametrize("answer,escapes", [
    # The message field, ESC through its JSON escape.
    ({"error": "\x1b]0;title\x07 \u009b \u202e", "code": "no\x1bseat"}, (r"\x1b]0;title\a", r"\u009b", r"\u202e",
                                                                       r"no\x1bseat")),
    # No message field: the body's raw text.
    ("x\x7f \u009b \u202e".encode(), (r"\x7f", r"\u009b", r"\u202e")),
])
def test_a_directory_refusal_shows_the_answer_safely(stub, answer, escapes):
    stub.on("POST", "/api/v1/tenant/person-invitations", answer, status=403,
            headers=JSON if isinstance(answer, dict) else TEXT)
    with pytest.raises(DirectoryError) as e:
        stub.client().invite_person()

    assert_shown_safely(str(e.value), *escapes)
    if isinstance(answer, dict):
        assert (e.value.code, e.value.message) == (answer["code"], answer["error"])  # kept as they came


def test_a_live_tail_error_frame_shows_the_words_safely(stub):
    frame = {"code": "busy\x1b[2J", "message": "\x1b]0;title\x07 \u009b \u202e"}
    tail(stub, f"event: error\ndata: {json.dumps(frame)}\n\n")
    with pytest.raises(StatefsError) as e:
        list(stub.client().events("ns"))

    assert_shown_safely(str(e.value), r"busy\x1b[2J", r"\x1b]0;title\a", r"\u009b", r"\u202e")
