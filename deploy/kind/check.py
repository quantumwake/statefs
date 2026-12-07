"""check.py: prove the kind demo works, from outside the cluster.

Signs in to the demo tenant as admin, creates a namespace, appends rows,
reads them back and runs SQL through the query service. Then it signs in
the way the console's "Sign in with SSO" does, over plain HTTP: the mock
identity provider's authorization-code flow with PKCE, the code handed
to the directory's POST /auth/oidc/code (which redeems it at the provider
and exchanges the id_token) for an acting token in demo, twice as the same
user, which must land on the same seat. That user is "check", the mock
provider's one seeded user (the chart's devIdp.seedUser): only a
registered user signs in there, and only check's row carries the demo seat
scope (an ordinary sign-in arrives as an account with no seat). Its
password is IDP_CHECK_PASSWORD in secrets.env. Then it prints PASS. Run it
through check.sh, which sets up the Python client first.

    python check.py <state dir> <port>

The demo's host names (*.statefs.localhost) are resolved to 127.0.0.1
inside this process only, so nothing on the machine needs to change.
"""
import base64
import hashlib
import json
import secrets as rand
import socket
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

_getaddrinfo = socket.getaddrinfo


def _resolve_demo_names(host, *args, **kwargs):
    if isinstance(host, str) and host.endswith(".statefs.localhost"):
        host = "127.0.0.1"
    return _getaddrinfo(host, *args, **kwargs)


socket.getaddrinfo = _resolve_demo_names

from statefs_client import Client  # noqa: E402  (after the resolver above)


def main() -> int:
    state, port = sys.argv[1], sys.argv[2]
    secrets = dict(line.strip().split("=", 1) for line in open(f"{state}/secrets.env") if "=" in line)
    url = "http://directory.statefs.localhost" + ("" if port == "80" else f":{port}")

    client = Client(url, username="admin", password=secrets["ADMIN_PASSWORD"])
    print(f"signed in      admin at {url}")

    ns = client.create_namespace(display_name=f"check-{int(time.time())}-{rand.token_hex(3)}")
    print(f"namespace      {ns}")

    rows = [{"sym": "AAPL", "px": 191.0}, {"sym": "MSFT", "px": 415.0}, {"sym": "AAPL", "px": 193.0}]
    client.append(ns, rows)
    got = list(client.scan(ns))
    if len(got) != len(rows):
        print(f"FAIL: appended {len(rows)} rows, read back {len(got)}")
        return 1
    print(f"append + scan  {len(got)} rows")

    # The query service can answer a moment behind the append it follows
    # (seen as "column not found" right after the first append), so give it
    # up to ten seconds and say when it needed them.
    want, averages, tries, err = {"AAPL": 192.0, "MSFT": 415.0}, None, 0, None
    while tries < 10 and averages != want:
        tries += 1
        try:
            df = client.query_df(ns, "SELECT sym, avg(px) AS avg_px FROM rows GROUP BY sym ORDER BY sym")
            averages, err = {r["sym"]: r["avg_px"] for r in df.to_dict("records")}, None
        except Exception as e:  # noqa: BLE001  (reported below if it never clears)
            err = e
        if averages != want:
            time.sleep(1)
    if averages != want:
        print(f"FAIL: SQL answered {averages if err is None else err}")
        return 1
    lag = "" if tries == 1 else f"   (caught up after {tries - 1}s)"
    print(f"SQL            {averages}{lag}")

    home = "http://home.statefs.localhost" + ("" if port == "80" else f":{port}")
    password = secrets.get("IDP_CHECK_PASSWORD")
    if not password:
        print("FAIL: secrets.env has no IDP_CHECK_PASSWORD; re-run the idp step (make install-idp) to seed the check user")
        return 1
    first = sso_sign_in(home, "check", password)
    if first is None:
        return 1
    again = sso_sign_in(home, "check", password)
    if again is None:
        return 1
    if (again["identity"], again["membership"]) != (first["identity"], first["membership"]):
        print(f"FAIL: the same username signed in as another seat: {first} then {again}")
        return 1
    print(f"SSO again      check is the same seat ({first['sub']})")

    print("PASS: the demo works")
    return 0


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


_http = urllib.request.build_opener(_NoRedirect)


def _call(url, data=None, json_body=None):
    """Answers (status, headers, body bytes); never follows a redirect."""
    headers = {}
    if json_body is not None:
        data = json.dumps(json_body).encode()
        headers["Content-Type"] = "application/json"
    elif data is not None:
        data = urllib.parse.urlencode(data).encode()
        headers["Content-Type"] = "application/x-www-form-urlencoded"
    req = urllib.request.Request(url, data=data, headers=headers)
    try:
        with _http.open(req, timeout=30) as resp:
            return resp.status, resp.headers, resp.read()
    except urllib.error.HTTPError as e:
        return e.code, e.headers, e.read()


def _b64url(raw: bytes) -> str:
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode()


def _claims(jwt: str) -> dict:
    part = jwt.split(".")[1]
    return json.loads(base64.urlsafe_b64decode(part + "=" * (-len(part) % 4)))


def sso_sign_in(home: str, username: str, password: str):
    """Signs in as the console's SSO button does; answers the acting claims or None."""
    status, _, body = _call(home + "/config.json")
    cfg = json.loads(body).get("oidc", {}) if status == 200 else {}
    if not cfg.get("issuer"):
        print(f"FAIL: the console has no SSO issuer configured ({home}/config.json: HTTP {status})")
        return None

    status, _, body = _call(cfg["issuer"] + "/.well-known/openid-configuration")
    if status != 200:
        print(f"FAIL: the identity provider's discovery answered HTTP {status}")
        return None
    doc = json.loads(body)

    verifier = _b64url(rand.token_bytes(48))
    state, nonce = rand.token_urlsafe(16), rand.token_urlsafe(16)
    redirect_uri = home + "/sso/callback"
    params = {
        "response_type": "code", "client_id": cfg["client_id"], "redirect_uri": redirect_uri, "scope": "openid",
        "state": state, "nonce": nonce, "code_challenge_method": "S256",
        "code_challenge": _b64url(hashlib.sha256(verifier.encode()).digest()),
    }
    status, _, body = _call(doc["authorization_endpoint"] + "?" + urllib.parse.urlencode(params))
    if status != 200 or b"MOCK sign-in" not in body:
        print(f"FAIL: the mock sign-in page answered HTTP {status}")
        return None

    status, headers, _ = _call(doc["authorization_endpoint"], {**params, "username": username, "password": password})
    location = headers.get("Location", "")
    if status != 302 or not location.startswith(redirect_uri + "?"):
        print(f"FAIL: signing in did not redirect to the console (HTTP {status}, {location!r})")
        return None
    back = urllib.parse.parse_qs(urllib.parse.urlparse(location).query)
    if back.get("state") != [state] or not back.get("code"):
        print(f"FAIL: the redirect carried no code or the wrong state: {location}")
        return None

    # The console's path: the code goes to the directory (same-origin
    # POST /auth/oidc/code through its nginx), which redeems it at the
    # provider and answers /auth/token's answer plus the id_token.
    status, _, body = _call(home + "/auth/oidc/code", json_body={
        "issuer": doc.get("issuer") or cfg["issuer"], "client_id": cfg["client_id"], "code": back["code"][0],
        "code_verifier": verifier, "redirect_uri": redirect_uri, "nonce": nonce, "tenant": cfg.get("tenant") or None,
    })
    out = json.loads(body) if body else {}
    id_token = out.get("id_token", "")
    if not id_token or _claims(id_token).get("nonce") != nonce or "access_token" in out or "refresh_token" in out:
        print(f"FAIL: /auth/oidc/code answered HTTP {status} with no id_token for this nonce: {out.get('code') or out.get('error')}")
        return None
    print(f"SSO sign-in    {username} at {cfg['issuer']} (code + PKCE, redeemed by the directory)")

    claims = out.get("claims") or {}
    if status != 200 or not out.get("token") or claims.get("tenant") != "demo":
        print(f"FAIL: /auth/oidc/code answered HTTP {status}: {out.get('error', out)}")
        return None

    # The demo's issuer has no caps rule, so a mock token gets the default
    # caps and never manage, whatever scope it carries.
    if sorted(claims.get("caps") or []) != ["own", "read", "write"]:
        print(f"FAIL: the SSO seat's caps are {claims.get('caps')}, want read write own")
        return None

    req = urllib.request.Request(home + "/api/v1/cluster/namespaces?limit=1", headers={"Authorization": "Bearer " + out["token"]})
    try:
        with _http.open(req, timeout=30) as resp:
            listed = resp.status
    except urllib.error.HTTPError as e:
        listed = e.code
    if listed != 200:
        print(f"FAIL: the SSO seat's acting token was refused listing namespaces (HTTP {listed})")
        return None
    print(f"SSO seat       {claims['sub']} in {claims['tenant']}, caps {' '.join(claims.get('caps') or [])}")
    return claims


if __name__ == "__main__":
    sys.exit(main())
