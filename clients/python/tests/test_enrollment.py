"""An enrollment sends no credential of the caller. An enrollment and a token
exchange follow no redirect.

The server here is a real one that records each request, because `requests`
adds credentials of its own (the session's, ``~/.netrc``) after this client
has made the call."""

import http.server
import json
import threading

import pytest
import requests

pytest.importorskip("cryptography")

from statefs_client import Client  # noqa: E402
from statefs_client.client import StatefsError, _redirect_target  # noqa: E402
from statefs_client.credentials import IdentityFile  # noqa: E402


@pytest.fixture
def server():
    """serve(status, body, headers) -> (base URL, the requests it got)."""
    running = []

    def serve(status=200, body='{"authenticator":{"username":"helper"}}', headers=None):
        got = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                sent = self.rfile.read(int(self.headers.get("Content-Length", 0))).decode()
                got.append((self.path, dict(self.headers), sent))
                self.send_response(status)
                for k, v in (headers or {}).items():
                    self.send_header(k, v)

                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body.encode())

            def log_message(self, *a):
                pass

        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        running.append(srv)
        return f"http://127.0.0.1:{srv.server_port}", got

    yield serve
    for srv in running:
        srv.shutdown()
        srv.server_close()


def _with_header():
    s = requests.Session()
    s.headers.update({"Authorization": "Bearer SECRET", "X-Cluster-Token": "SECRET"})
    return s


def _with_auth():
    s = requests.Session()
    s.auth = ("ana", "SECRET")
    return s


def _with_everything():
    s = _with_header()
    s.headers.update({"X-Api-Key": "SECRET", "Cookie": "a=SECRET", "User-Agent": "SECRET"})
    s.cookies.set("b", "SECRET")
    s.params = {"key": "SECRET"}
    s.auth = ("ana", "SECRET")
    return s


CALLERS = {
    "nothing": lambda tmp: {},
    "api key": lambda tmp: {"api_key": "sk_SECRET", "tenant": "acme"},
    "password": lambda tmp: {"username": "ana", "password": "SECRET"},
    "key file": lambda tmp: {"key_file": _key_file(tmp)},
    "id token": lambda tmp: {"id_token": "SECRET"},
    "id token command": lambda tmp: {"id_token_command": "echo SECRET"},
    "acting token": lambda tmp: {"token": "SECRET"},
    "cluster token": lambda tmp: {"cluster_token": "SECRET"},
    "cluster token and api key": lambda tmp: {"cluster_token": "SECRET", "api_key": "sk_SECRET"},
    "header of the session": lambda tmp: {"session": _with_header()},
    "auth of the session": lambda tmp: {"session": _with_auth()},
    "all of the session": lambda tmp: {"session": _with_everything()},
}


def _key_file(tmp):
    path = str(tmp / "person")
    IdentityFile.generate("person").write(path)
    return path


@pytest.mark.parametrize("name", CALLERS)
def test_an_enrollment_carries_only_the_enrollment(name, server, tmp_path):
    base, got = server()
    helper = IdentityFile.generate("helper")
    out = Client(base, **CALLERS[name](tmp_path)).redeem("en_abc", helper, label="host-1", caps=["read"])
    assert out["authenticator"]["username"] == "helper"
    _only_the_enrollment(got, helper)


def test_an_enrollment_connects_as_the_session_does():
    """The adapters, proxies and TLS settings of the session are used, and
    the session itself does not change."""
    seen = []

    class Adapter(requests.adapters.HTTPAdapter):
        def send(self, request, **kw):
            seen.append((request.url, kw["proxies"].get("https"), kw["verify"], kw["cert"]))
            r = requests.Response()
            r.status_code, r._content, r.url, r.request = 200, b'{"authenticator":{}}', request.url, request
            return r

    s = _with_everything()
    s.mount("https://", Adapter())
    s.proxies, s.verify, s.cert = {"https": "http://proxy.example:3128"}, "/ca.pem", "/client.pem"
    before = dict(s.headers)
    s.trust_env = False
    Client("https://directory.example.com", session=s).redeem("en_abc", IdentityFile.generate("helper"))
    assert seen == [("https://directory.example.com/auth/enroll", "http://proxy.example:3128", "/ca.pem", "/client.pem")]
    assert dict(s.headers) == before and s.auth == ("ana", "SECRET") and s.params == {"key": "SECRET"}


def test_an_enrollment_takes_nothing_from_netrc(server, tmp_path, monkeypatch):
    base, got = server()
    netrc = tmp_path / "netrc"
    netrc.write_text("machine 127.0.0.1 login ana password SECRET\n")
    netrc.chmod(0o600)
    monkeypatch.setenv("NETRC", str(netrc))
    assert requests.utils.get_netrc_auth(base) == ("ana", "SECRET")  # it would be used
    helper = IdentityFile.generate("helper")
    Client(base).redeem("en_abc", helper, label="host-1", caps=["read"])
    _only_the_enrollment(got, helper)


@pytest.mark.parametrize("var,value", [("STATEFS_API_KEY", "sk_SECRET"), ("STATEFS_ID_TOKEN", "SECRET")])
def test_an_enrollment_takes_nothing_from_the_environment(var, value, server, monkeypatch):
    base, got = server()
    monkeypatch.setenv(var, value)
    helper = IdentityFile.generate("helper")
    Client(base).redeem("en_abc", helper, label="host-1", caps=["read"])
    _only_the_enrollment(got, helper)


def _only_the_enrollment(got, identity):
    assert [path for path, _, _ in got] == ["/auth/enroll"]  # and no query
    _, headers, body = got[0]
    assert "SECRET" not in str(headers)
    assert set(headers) <= {"Host", "User-Agent", "Accept-Encoding", "Accept", "Connection", "Content-Type", "Content-Length"}
    assert json.loads(body) == {"token": "en_abc", "public_key": identity.public_key, "alg": identity.alg,
                                "label": "host-1", "caps": ["read"]}


@pytest.mark.parametrize("status", [301, 302, 303, 307, 308])
def test_an_enrollment_follows_no_redirect(status, server):
    there, reached = server()
    here, got = server(status, "", {"Location": there + "/auth/enroll"})
    with pytest.raises(StatefsError, match="does not follow") as e:
        Client(here).redeem("en_abc", IdentityFile.generate("helper"))

    assert there in str(e.value)
    assert len(got) == 1 and reached == []


def test_a_redirect_names_only_the_place(server):
    secret = "https://ada:s3cret@leader.example:8443/auth/enroll?token=en_secret#frag"
    here, got = server(302, "", {"Location": secret})
    with pytest.raises(StatefsError, match="does not follow") as e:
        Client(here).redeem("en_abc", IdentityFile.generate("helper"))

    text = str(e.value)
    assert "https://leader.example:8443/auth/enroll" in text
    for hidden in ("ada", "s3cret", "en_secret", "frag", "token="):
        assert hidden not in text
    assert len(got) == 1
    assert _redirect_target("https://ada:s3cret@[2001:db8::1]:8443/auth/enroll?token=en_secret#frag") == "https://[2001:db8::1]:8443/auth/enroll"
    assert _redirect_target("/auth/enroll?token=en_secret#frag") == "/auth/enroll"


def test_a_redirect_that_cannot_be_read_names_nothing(server):
    for secret, hidden in (("https://h:s3cret/p", "s3cret"), ("https://[bad/p", "bad")):
        here, got = server(302, "", {"Location": secret})
        with pytest.raises(StatefsError, match="does not follow") as e:
            Client(here).redeem("en_abc", IdentityFile.generate("helper"))

        assert hidden not in str(e.value)
        assert e.value.__cause__ is None and e.value.__context__ is None
        assert len(got) == 1


@pytest.mark.parametrize("status", [301, 302, 303, 307, 308])
@pytest.mark.parametrize("name", ["api key", "password", "key file", "id token", "id token command"])
def test_a_token_exchange_follows_no_redirect(name, status, server, tmp_path):
    there, reached = server(body='{"token":"x"}')
    here, got = server(status, "", {"Location": there + "/auth/token"})
    with pytest.raises(StatefsError, match="does not follow") as e:
        Client(here, **CALLERS[name](tmp_path)).namespace("ns")

    assert there in str(e.value)
    assert [path for path, _, _ in got] == ["/auth/token"] and reached == []
