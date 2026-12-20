"""The identity provider token rung of the credential ladder."""
import pytest

from statefs_client.credentials import Credentials


def test_a_static_id_token_is_the_exchange_body():
    body = Credentials(id_token="  idp-token-1\n", tenant="demo").exchange_body()
    assert body == {"tenant": "demo", "id_token": "idp-token-1"}


def test_the_command_runs_on_every_exchange(tmp_path):
    token_file = tmp_path / "token"
    token_file.write_text("first\n")
    creds = Credentials(id_token_command=f"cat {token_file}")
    assert creds.exchange_body()["id_token"] == "first"

    token_file.write_text("second\n")
    assert creds.exchange_body()["id_token"] == "second"


def test_an_id_token_outranks_the_other_credentials():
    body = Credentials(id_token="idp", api_key="sk_key", username="u", password="p").exchange_body()
    assert body == {"id_token": "idp"}


@pytest.mark.parametrize("cmd", [
    "echo secret-token-xyz; echo boom >&2; exit 3",
    "true",
    "echo secret-token-xyz other-token",
    "printf 'secret-token-xyz\\nother\\n'",
])
def test_a_bad_command_is_an_error_that_never_spells_the_token(cmd):
    with pytest.raises(ValueError) as err:
        Credentials(id_token_command=cmd).exchange_body()
    assert "secret-token-xyz" not in str(err.value)


def test_id_token_credentials_come_from_the_environment(monkeypatch):
    for name in ("STATEFS_API_KEY", "STATEFS_KEY_FILE", "STATEFS_PRIVATE_KEY", "STATEFS_ID_TOKEN"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setenv("STATEFS_ID_TOKEN_COMMAND", "statefs-localdev-idp -mint -user alice")
    creds = Credentials.from_env()
    assert creds.configured()
    assert creds.id_token_command == "statefs-localdev-idp -mint -user alice"


def test_the_client_takes_id_token_arguments():
    from statefs_client import Client

    c = Client("http://directory.example", id_token_command="echo t")
    assert c.credentials.id_token_command == "echo t"


@pytest.mark.parametrize("cmd", ["sleep 5 | cat", "sleep 5; echo token", "echo token; sleep 5 &"])
def test_the_command_is_bounded_even_when_its_children_linger(cmd, monkeypatch):
    import time

    from statefs_client import credentials as cr
    monkeypatch.setattr(cr, "ID_TOKEN_COMMAND_TIMEOUT", 0.3)
    monkeypatch.setattr(cr, "ID_TOKEN_WAIT_DELAY", 0.2)
    start = time.monotonic()
    with pytest.raises(ValueError):
        Credentials(id_token_command=cmd).fresh_id_token()
    assert time.monotonic() - start < 2.0


def test_oversize_output_is_an_error_not_a_cut_token():
    with pytest.raises(ValueError, match="more than a token"):
        Credentials(id_token_command="head -c 70000 /dev/zero | tr '\\0' a").fresh_id_token()


@pytest.mark.parametrize("tok", ["   \n", "two tokens"])
def test_a_blank_or_double_static_token_is_refused(tok):
    with pytest.raises(ValueError):
        Credentials(id_token=tok, api_key="k").exchange_body()


def test_the_failing_commands_stderr_reaches_the_error():
    with pytest.raises(ValueError, match="boom-from-stderr"):
        Credentials(id_token_command="echo boom-from-stderr >&2; exit 3").fresh_id_token()


def test_an_id_token_from_the_environment_outranks_an_api_key(monkeypatch):
    monkeypatch.setenv("STATEFS_ID_TOKEN", "idp-from-env")
    monkeypatch.setenv("STATEFS_API_KEY", "sk_from_env")
    monkeypatch.delenv("STATEFS_ID_TOKEN_COMMAND", raising=False)
    assert Credentials.from_env().exchange_body() == {"id_token": "idp-from-env"}


class _FakeSession:
    """A requests.Session stand-in that answers /auth/token."""

    def __init__(self, status=200, text="{}"):
        self.status, self.text, self.sent = status, text, []

    def request(self, method, url, json=None, **kw):
        self.sent.append(json)

        class R:
            status_code = self.status
            headers = {}
            text = self.text

            def json(inner):
                return {"token": "acting", "expires_in": 60}

        return R()


def test_the_client_sends_the_id_token_at_the_exchange():
    from statefs_client import Client

    s = _FakeSession()
    c = Client("http://directory.example", id_token="idp-token", session=s)
    assert c._exchange() == "acting"
    assert s.sent[-1] == {"id_token": "idp-token"}


def test_the_api_key_fallback_never_replaces_an_id_token():
    from statefs_client import Client

    c = Client("http://directory.example", id_token="idp", api_key="sk_key", session=_FakeSession(404, "404 page not found\n"))
    try:
        got = c._exchange()
    except Exception:
        got = None
    assert got != "sk_key" and c._acting is None
