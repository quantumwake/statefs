"""accounts_check.py: RFC-0031's accounts end to end on the kind demo, with
the MOCK identity provider and no real provider at all.

Drives, from outside the cluster, over plain HTTP through the demo's
ingress (the same paths the console and parley use):

   1  sign up person A at the mock provider (/signup: username, email,
      password) -> id_token
   2  POST /api/v1/account (A's account is created at sign-in)
   3  A creates organization "acme" (A is its admin)
   4  A mints a person invitation in acme
   5  B signs up and redeems it: a NON-admin seat in acme
   6  B cannot see A's namespace without a grant (search, record, ticket),
      and can once A grants it (positive control)
   7  B gets an acting token and a write ticket for B's own namespace
   8  C signs up, holds no seat: 403 no_seat, no acting token, no ticket
   9  cross-organization probes are refused, and uniformly
  10  the tenant quota refuses A's 4th organization
  11  a parley-style device sign-in (RFC 8628) through the mock provider
      exchanges into acme
  12  review follow-ups, on the live cluster: an allowlisted slug ("demo")
      is not creatable; a self-service admin seating an existing name
      creates <slug>.<name> and leaves the existing identity alone; a
      removed admin's links and token are dead
  13  closing sign-up (the trust file plus a directory restart, through
      deploy/kind/up.sh directory with STATEFS_DEMO_SIGNUP=closed): A
      still signs in to acme and invites, and A's next organization meets
      the quota (not the closed sign-up); a new person gets no account
      and no seat; then sign-up is opened again
  14  the mock provider refuses an unknown username (browser sign-in and
      the device page): no more tokens for any name
  15  a wrong password gets the very same refusal (status and message), so
      the provider says nothing about which names exist
  16  the mint form (POST /token with no grant_type) is 404: the demo runs
      the provider without -allow-mint
  17  an invitation bound to an email: A mints one for X's address (in
      upper case); Y redeems it and gets 403 invitation_email_mismatch; X
      redeems it and is a NON-admin member; the single use is spent
  18  a signed-up user survives a provider restart (deploy/kind/up.sh idp:
      a rollout restart; the users live on a volume): A signs in again with
      its password and exchanges into acme
  19  sponsored agents (RFC-0031 phase 2): F, an admin of acme signed in
      through the provider, mints an agent invitation and a sponsored
      api key (the key names F's seat and exchanges, 200); an agent enrolls its own key,
      exchanges a signed assertion, creates a namespace and appends a row
  20  F leaves acme: F's agent no longer exchanges, its live token gets no
      ticket, F's api key is refused (403 no_tenant), and F's invitation
      no longer redeems
  21  more than one audience: the trust file is narrowed to [parley] (a
      parley device token, aud [parley, statefs] azp parley, is accepted;
      a console token, aud statefs, is refused), then to [statefs] (the
      parley token is refused: its azp is not registered; the console
      token is accepted), then restored (both accepted)
  22  an issuer of ACCOUNTS ONLY (no scopes rule, no tenants:
      STATEFS_DEMO_ISSUER_SHAPE=accounts) with sign-up closed: the
      directory starts with it; A still signs in to acme; a new person's
      console-style POST /api/v1/account gets 403 signup_closed and no
      account
  23  the same issuer with sign-up by invitation (STATEFS_DEMO_SIGNUP=
      invite): a new person signs up at the mock provider; the console's
      POST /api/v1/account, a tenant create and the exchange get 403
      signup_closed ("signup": "invite"); an invitation for another email
      creates nothing; A's invitation creates the account and seats it in
      acme, a NON-admin; A still works; then the default trust file
      (open, mapped) is restored
  24  the console's code exchange (POST /auth/oidc/code, the directory
      redeems the code): A's code with tenant acme answers an acting
      token in acme and the id_token, never the provider's access or
      refresh token; a replayed code and a wrong verifier are 401
      oidc_code_rejected (invalid_grant); a redirect_uri off the trust
      file's redirect_uris is 400; an unknown issuer is 401

Every console-style sign-in above (sign_up, sign_in) goes the way the
console goes: the code to the directory's POST /auth/oidc/code, through
the console's origin, never to the provider's token endpoint. Step 21
alone redeems at the provider (via="provider"): it tests the audience
rule of /auth/token, which a console client the trust file no longer
lists could not reach through the code route.

and prints one PASS or FAIL line per step, then the verdict. Exit 0 only
when every step passed.

    python3 -I accounts_check.py <state dir> <port>

The demo's host names (*.statefs.localhost) are resolved to 127.0.0.1
inside this process only. Every person is new on every run (a random
suffix), so the drill can be re-run on the same demo. It takes the shared
kind lock (/tmp/statefs-e2e.lock) for its whole run, unless
STATEFS_E2E_LOCK_HELD=1 says the caller already holds it.
"""
import base64
import fcntl
import os
import subprocess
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


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


_http = urllib.request.build_opener(_NoRedirect)


def call(method, url, bearer=None, json_body=None, form=None):
    """Answers (status, headers, parsed JSON or {}); never follows a redirect."""
    headers, data = {}, None
    if json_body is not None:
        data, headers["Content-Type"] = json.dumps(json_body).encode(), "application/json"
    elif form is not None:
        data, headers["Content-Type"] = urllib.parse.urlencode(form).encode(), "application/x-www-form-urlencoded"
    if bearer:
        headers["Authorization"] = "Bearer " + bearer
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with _http.open(req, timeout=30) as resp:
            status, hdrs, raw = resp.status, resp.headers, resp.read()
    except urllib.error.HTTPError as e:
        status, hdrs, raw = e.code, e.headers, e.read()
    try:
        body = json.loads(raw) if raw else {}
    except ValueError:
        body = {"_raw": raw.decode(errors="replace")}
    return status, hdrs, body


def b64url(raw: bytes) -> str:
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode()


def claims_of(jwt: str) -> dict:
    part = jwt.split(".")[1]
    return json.loads(base64.urlsafe_b64decode(part + "=" * (-len(part) % 4)))


class Drill:
    def __init__(self, port, state):
        self.state = state
        suffix = "" if port == "80" else f":{port}"
        self.home = "http://home.statefs.localhost" + suffix
        self.idp = "http://idp.statefs.localhost" + suffix
        self.directory = "http://directory.statefs.localhost" + suffix
        self.run = rand.token_hex(3)
        self.failed = 0
        self.results = []

    def step(self, n, name, ok, detail=""):
        verdict = "PASS" if ok else "FAIL"
        line = f"{verdict}  {n:>2}  {name}" + (f"  ({detail})" if detail else "")
        print(line, flush=True)
        self.results.append(line)
        if not ok:
            self.failed += 1
        return ok

    # ── the mock provider ─────────────────────────────────────────────

    @staticmethod
    def email_of(username):
        return f"{username}@drill.example.test"

    def sign_up(self, username, password, email=None):
        """Signs up on the MOCK sign-up page with the console's client (code + PKCE); answers the id_token."""
        return self._authorize("/signup", {"username": username, "password": password,
                                           "email": email or self.email_of(username)})

    def sign_in(self, username, password, via="directory"):
        """Signs in on the MOCK sign-in page (code + PKCE); answers the id_token."""
        return self._authorize("/authorize", {"username": username, "password": password}, via)

    def code_for(self, username, password):
        """Signs in on the MOCK page and stops at the callback: answers
        (code, verifier, params) for a test of the code route itself."""
        verifier, params = self.auth_params()
        status, headers, _ = call("POST", self.idp + "/authorize", form={**params, "username": username, "password": password})
        location = headers.get("Location", "") if headers else ""
        if status != 302 or not location.startswith(params["redirect_uri"] + "?"):
            raise RuntimeError(f"/authorize did not redirect (HTTP {status})")
        return urllib.parse.parse_qs(urllib.parse.urlparse(location).query)["code"][0], verifier, params

    def redeem_at_directory(self, code, verifier, params, **over):
        """The console's POST /auth/oidc/code through its own origin;
        answers (status, body)."""
        body = {"issuer": self.idp, "client_id": params["client_id"], "code": code, "code_verifier": verifier,
                "redirect_uri": params["redirect_uri"], "nonce": params["nonce"], **over}
        return self.api("POST", "/auth/oidc/code", body={k: v for k, v in body.items() if v is not None})

    def auth_params(self):
        verifier = b64url(rand.token_bytes(48))
        params = {"response_type": "code", "client_id": "statefs", "redirect_uri": self.home + "/sso/callback",
                  "scope": "openid", "state": rand.token_urlsafe(12), "nonce": rand.token_urlsafe(12),
                  "code_challenge_method": "S256", "code_challenge": b64url(hashlib.sha256(verifier.encode()).digest())}
        return verifier, params

    def page_post(self, path, form):
        """POSTs a MOCK page; answers (status, the page's error line)."""
        status, _, body = call("POST", self.idp + path, form=form)
        raw = body.get("_raw", "") if isinstance(body, dict) else ""
        err = raw.split('<div class="err">', 1)[1].split("</div>", 1)[0] if '<div class="err">' in raw else ""
        return status, err

    def _authorize(self, path, fields, via="directory"):
        """Runs the mock page and redeems the code: at the directory's
        POST /auth/oidc/code, as the console does (via "directory"), or
        at the provider's token endpoint (via "provider"). Answers the
        id_token. The code route answers it on every exchange outcome
        under 500 (a seat, no seat, sign-up closed), as the console needs."""
        verifier, params = self.auth_params()
        redirect_uri, nonce = params["redirect_uri"], params["nonce"]
        status, headers, _ = call("POST", self.idp + path, form={**params, **fields})
        location = headers.get("Location", "") if headers else ""
        if status != 302 or not location.startswith(redirect_uri + "?"):
            raise RuntimeError(f"{path} did not redirect (HTTP {status})")
        code = urllib.parse.parse_qs(urllib.parse.urlparse(location).query)["code"][0]
        if via == "directory":
            status, out = self.redeem_at_directory(code, verifier, params)
        else:
            status, _, out = call("POST", self.idp + "/token", form={
                "grant_type": "authorization_code", "code": code, "redirect_uri": redirect_uri,
                "client_id": "statefs", "code_verifier": verifier})
        token = out.get("id_token", "")
        if status >= 500 or not token or claims_of(token).get("nonce") != nonce:
            raise RuntimeError(f"code redemption ({via}) answered HTTP {status} {out.get('code', '')}")
        return token

    def restart_idp(self):
        """Restarts the mock provider (deploy/kind/up.sh idp: apply, rollout
        restart, rollout status; pinned to this demo's own kubeconfig and
        context). Answers None, or what went wrong."""
        repo = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
        env = {k: v for k, v in os.environ.items() if k != "KUBECONFIG"}
        env.update(STATEFS_DEMO_NAME=os.path.basename(os.path.normpath(self.state)))
        started = time.time()
        done = subprocess.run(["deploy/kind/up.sh", "idp"], cwd=repo, env=env, capture_output=True, text=True)
        if done.returncode != 0:
            return f"up.sh idp exited {done.returncode}: {done.stderr[-300:]}"
        for _ in range(60):  # the ingress may answer 502 for a moment after the rollout
            status, _, _ = call("GET", self.idp + "/.well-known/openid-configuration")
            if status == 200:
                break
            time.sleep(2)
        print(f"      (provider restarted in {time.time() - started:.0f}s)", flush=True)
        return None

    def device_sign_in(self, username, password):
        """parley's path: the device grant with the native client "parley"."""
        status, _, start = call("POST", self.idp + "/device_authorization", form={"client_id": "parley", "scope": "openid"})
        if status != 200:
            raise RuntimeError(f"device_authorization answered HTTP {status}")
        status, _, _ = call("POST", self.idp + "/device", form={
            "user_code": start["user_code"], "username": username, "password": password, "action": "approve"})
        if status not in (200, 303):
            raise RuntimeError(f"approving the code answered HTTP {status}")
        status, _, out = call("POST", self.idp + "/token", form={
            "grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": start["device_code"],
            "client_id": "parley"})
        if status != 200 or not out.get("id_token"):
            raise RuntimeError(f"the device grant answered HTTP {status}: {out}")
        return out["id_token"]

    def flip_signup(self, signup, shape="mapped"):
        """Re-renders the directory's trust file with signup (and the
        issuer's shape: mapped, or accounts only) and restarts it
        (deploy/kind/up.sh directory). Answers None, or what went wrong."""
        return self.redeploy_directory({"STATEFS_DEMO_SIGNUP": signup, "STATEFS_DEMO_ISSUER_SHAPE": shape},
                                       f"sign-up flipped to {signup}, issuer {shape}")

    def flip_audiences(self, audiences):
        """Re-renders the trust file with these audiences (None: the demo's
        default, the console's and parley's) and restarts the directory."""
        env = {} if audiences is None else {"STATEFS_DEMO_AUDIENCES": audiences}
        return self.redeploy_directory(env, f"audiences set to {audiences or 'the default'}")

    def redeploy_directory(self, extra_env, what):
        """deploy/kind/up.sh directory with extra_env, pinned to this demo's
        own kubeconfig and context; waits for the API. Answers None, or what
        went wrong."""
        repo = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
        env = {k: v for k, v in os.environ.items()
               if k not in ("KUBECONFIG", "STATEFS_DEMO_SIGNUP", "STATEFS_DEMO_AUDIENCES", "STATEFS_DEMO_ISSUER_SHAPE")}
        env.update(STATEFS_DEMO_NAME=os.path.basename(os.path.normpath(self.state)), **extra_env)
        started = time.time()
        done = subprocess.run(["deploy/kind/up.sh", "directory"], cwd=repo, env=env, capture_output=True, text=True)
        if done.returncode != 0:
            return f"up.sh directory ({what}) exited {done.returncode}: {done.stderr[-300:]}"
        for _ in range(60):  # the ingress may answer 502 for a moment after the rollout
            status, _, _ = call("GET", self.home + "/api/v1/account")
            if status == 401:
                break
            time.sleep(2)
        print(f"      ({what} in {time.time() - started:.0f}s)", flush=True)
        return None

    # ── an agent's own key (RFC-0031 phase 2) ─────────────────────────

    @staticmethod
    def new_agent_key():
        """An Ed25519 key pair for an agent; needs the cryptography package."""
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
        from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat
        priv = Ed25519PrivateKey.generate()
        return priv, priv.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw)

    def enroll_agent(self, token, priv, pub):
        """/auth/enroll with an invitation: proof = ed25519(sha256(token) || public key)."""
        proof = b64url(priv.sign(hashlib.sha256(token.encode()).digest() + pub))
        return self.api("POST", "/auth/enroll", body={"token": token, "public_key": base64.b64encode(pub).decode(),
                                                       "label": "drill agent", "proof": proof})

    def agent_exchange(self, username, priv):
        """/auth/token with a signed assertion {sub, aud, iat, nonce}."""
        body = json.dumps({"sub": username, "aud": "statefs/token", "iat": int(time.time()),
                           "nonce": rand.token_hex(8)}, separators=(",", ":")).encode()
        return self.api("POST", "/auth/token", body={"assertion": b64url(body) + "." + b64url(priv.sign(body))})

    def agent_posts(self, acting):
        """Creates a namespace and appends one row with the statefs Python
        client from this checkout. Answers (namespace, rows read back)."""
        repo = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
        sys.path.insert(0, os.path.join(repo, "clients", "python"))
        from statefs_client import Client  # noqa: E402  (needs requests)
        client = Client(self.directory, token=acting)
        ns = client.create_namespace(display_name=f"agent-{self.run}")
        client.append(ns, [{"from": "agent", "run": self.run}])
        return ns, len(list(client.scan(ns)))

    # ── the directory, through the console's origin ───────────────────

    def api(self, method, path, bearer=None, body=None):
        status, _, out = call(method, self.home + path, bearer=bearer, json_body=body)
        return status, out

    def acting(self, id_token, tenant=None):
        body = {"id_token": id_token}
        if tenant:
            body["tenant"] = tenant
        return self.api("POST", "/auth/token", body=body)

    # ── the steps ─────────────────────────────────────────────────────

    def main(self):
        r = self.run
        pw = {"a": "pw-a-" + r, "b": "pw-b-" + r, "c": "pw-c-" + r}
        acme = f"acme-{r}"

        # 1. sign up A
        try:
            a = self.sign_up(f"ana-{r}", pw["a"])
            ca = claims_of(a)
            self.step(1, "sign up A at the mock provider", ca.get("email_verified") is True and ca.get("scope") == "openid",
                      f"sub {ca.get('sub')}, email {ca.get('email')}")
        except RuntimeError as e:
            return self.step(1, "sign up A at the mock provider", False, str(e))

        # 2. the account at sign-in
        status, acct = self.api("POST", "/api/v1/account", a)
        again_status, again = self.api("POST", "/api/v1/account", a)
        self.step(2, "POST /api/v1/account creates A's account (idempotent)",
                  status == 200 and acct.get("exists") is True and again_status == 200 and again.get("username") == acct.get("username"),
                  f"HTTP {status}, username {acct.get('username')}, signup {acct.get('signup')}")

        # 3. A creates acme
        status, made = self.api("POST", "/api/v1/account/tenants", a, {"display_name": "Acme", "slug": acme})
        a_status, a_out = self.acting(a, acme)
        a_claims = a_out.get("claims") or {}
        a_tok = a_out.get("token", "")
        self.step(3, "A creates organization acme and is its admin",
                  status == 201 and a_status == 200 and a_claims.get("is_admin") is True and "manage" in (a_claims.get("caps") or []),
                  f"create HTTP {status}, exchange HTTP {a_status}, caps {a_claims.get('caps')}")

        # 4. A invites
        status, inv = self.api("POST", "/api/v1/tenant/person-invitations", a_tok, {"uses": 1})
        invite_token, invite_id = inv.get("token", ""), (inv.get("invitation") or {}).get("id", "")
        self.step(4, "A mints a person invitation in acme", status == 201 and invite_token.startswith("pi_"),
                  f"HTTP {status}, id {invite_id}")

        # 5. B signs up and redeems
        b = self.sign_up(f"bob-{r}", pw["b"])
        self.api("POST", "/api/v1/account", b)
        status, red = self.api("POST", "/api/v1/account/invitations/redeem", b, {"token": invite_token})
        b_status, b_out = self.acting(b, acme)
        b_claims, b_tok = b_out.get("claims") or {}, b_out.get("token", "")
        reuse_status, _ = self.api("POST", "/api/v1/account/invitations/redeem", self.sign_up(f"dup-{r}", "pw-dup-" + r), {"token": invite_token})
        self.step(5, "B signs up, redeems, and is a NON-admin seat in acme",
                  status == 200 and b_status == 200 and b_claims.get("is_admin") is False
                  and "manage" not in (b_claims.get("caps") or []) and reuse_status == 404,
                  f"redeem HTTP {status}, caps {b_claims.get('caps')}, a second redeem of the single-use link HTTP {reuse_status}")

        # 6. B cannot see A's namespace without a grant
        a_name = f"a-private-{r}"
        create_status, created = self.api("POST", "/api/v1/cluster/namespaces", a_tok, {"namespace": "", "display_name": a_name})
        a_ns = created.get("namespace", "")
        s_status, found = self.api("GET", f"/api/v1/cluster/namespaces?q={a_name}", b_tok)
        rec_status, _ = self.api("GET", f"/api/v1/cluster/namespaces/{a_ns}", b_tok)
        t_status, _ = self.api("GET", f"/auth/ticket?ns={a_ns}&verbs=read", b_tok)
        hidden = create_status in (200, 201) and s_status == 200 and int(found.get("count", -1)) == 0 and rec_status in (403, 404) and t_status in (403, 404)
        g_status, _ = self.api("POST", "/api/v1/tenant/grants", a_tok, {"username": b_claims.get("sub"), "namespace": a_ns, "access": "read"})
        t2_status, _ = self.api("GET", f"/auth/ticket?ns={a_ns}&verbs=read", b_tok)
        self.step(6, "B cannot see A's namespace without a grant; can after one",
                  hidden and g_status == 200 and t2_status == 200,
                  f"namespace {a_ns}, search count {found.get('count')}, record HTTP {rec_status}, ticket HTTP {t_status}; after grant ticket HTTP {t2_status}")

        # 7. B's own namespace: acting token and a write ticket
        c_status, b_created = self.api("POST", "/api/v1/cluster/namespaces", b_tok, {"namespace": "", "display_name": f"b-own-{r}"})
        b_ns = b_created.get("namespace", "")
        w_status, ticket = self.api("GET", f"/auth/ticket?ns={b_ns}&verbs=write", b_tok)
        self.step(7, "B gets an acting token and a write ticket for its own namespace",
                  c_status in (200, 201) and w_status == 200 and bool(ticket.get("ticket") or ticket.get("token")),
                  f"create HTTP {c_status}, ticket HTTP {w_status}")

        # 8. C holds no seat
        c = self.sign_up(f"cat-{r}", pw["c"])
        self.api("POST", "/api/v1/account", c)
        n_status, n_out = self.acting(c)
        n2_status, n2_out = self.acting(c, acme)
        tk_status, _ = self.api("GET", f"/auth/ticket?ns={a_ns}&verbs=read", c)
        self.step(8, "C (no seat) gets 403 no_seat and no ticket",
                  n_status == 403 and n_out.get("code") == "no_seat" and "token" not in n_out
                  and n2_status == 403 and n2_out == n_out and tk_status == 401,
                  f"exchange HTTP {n_status} {n_out.get('code')}, naming acme HTTP {n2_status}, ticket with the id_token HTTP {tk_status}")

        # 9. cross-organization probes, uniformly refused
        globex = f"globex-{r}"
        self.api("POST", "/api/v1/account/tenants", c, {"display_name": "Globex", "slug": globex})
        _, c_out = self.acting(c, globex)
        c_tok = c_out.get("token", "")
        probes = {
            "C lists invitations (sees only globex's)": self.api("GET", "/api/v1/tenant/person-invitations", c_tok),
            "C lists acme's via ?tenant=": self.api("GET", f"/api/v1/tenant/person-invitations?tenant={acme}", c_tok),
            "C revokes acme's invitation": self.api("DELETE", f"/api/v1/tenant/person-invitations/{invite_id}", c_tok),
            "C revokes an unknown id": self.api("DELETE", "/api/v1/tenant/person-invitations/00000000-0000-4000-8000-000000000000", c_tok),
            "C leaves acme (not a member)": self.api("DELETE", f"/api/v1/account/tenants/{acme}", c),
            "C leaves a tenant that does not exist": self.api("DELETE", f"/api/v1/account/tenants/nope-{r}", c),
            "C exchanges into acme": self.acting(c, acme),
            "B exchanges into globex": self.acting(b, globex),
            "B (member) lists acme's invitations": self.api("GET", "/api/v1/tenant/person-invitations", b_tok),
            "B (member) mints in acme": self.api("POST", "/api/v1/tenant/person-invitations", b_tok, {}),
            "C's token searches for acme's namespace": self.api("GET", f"/api/v1/cluster/namespaces?q={a_name}", c_tok),
            "C's ticket for acme's namespace": self.api("GET", f"/auth/ticket?ns={a_ns}&verbs=read", c_tok),
            "an acting token on the account routes": self.api("GET", "/api/v1/account", a_tok),
            "no credential on the account routes": self.api("GET", "/api/v1/account"),
        }
        own_list = probes["C lists invitations (sees only globex's)"]
        via_query = probes["C lists acme's via ?tenant="]
        checks = [
            own_list[0] == 200 and own_list[1].get("invitations") == [],
            via_query[0] == 200 and via_query[1].get("invitations") == [],
            probes["C revokes acme's invitation"] == probes["C revokes an unknown id"] and probes["C revokes an unknown id"][0] == 404,
            probes["C leaves acme (not a member)"] == probes["C leaves a tenant that does not exist"] and probes["C leaves acme (not a member)"][0] == 404,
            probes["C exchanges into acme"][0] == 401 and probes["B exchanges into globex"][0] == 401
            and probes["C exchanges into acme"][1] == probes["B exchanges into globex"][1],
            probes["B (member) lists acme's invitations"][0] == 403 and probes["B (member) mints in acme"][0] == 403,
            probes["C's token searches for acme's namespace"][0] == 200 and int(probes["C's token searches for acme's namespace"][1].get("count", -1)) == 0,
            probes["C's ticket for acme's namespace"][0] in (403, 404),
            probes["an acting token on the account routes"][0] == 401 and probes["no credential on the account routes"][0] == 401
            and probes["an acting token on the account routes"][1] == probes["no credential on the account routes"][1],
        ]
        self.step(9, "cross-organization probes refused uniformly", all(checks),
                  ", ".join(f"{k}: {v[0]}" for k, v in probes.items()))

        # 10. the quota (3): acme counted; two more; the 4th refused
        made = [self.api("POST", "/api/v1/account/tenants", a, {"display_name": f"Extra {i}"})[0] for i in (1, 2)]
        q_status, q_out = self.api("POST", "/api/v1/account/tenants", a, {"display_name": "One too many"})
        _, view = self.api("GET", "/api/v1/account", a)
        self.step(10, "the quota refuses A's 4th organization",
                  made == [201, 201] and q_status == 403 and q_out.get("code") == "tenant_quota_exceeded" and view.get("can_create") is False,
                  f"creates {made}, 4th HTTP {q_status} {q_out.get('code')}, quota {view.get('quota')}")

        # 11. parley-style device sign-in
        try:
            d = self.device_sign_in(f"bob-{r}", pw["b"])
            d_status, d_out = self.acting(d, acme)
            wrong = None
            try:
                self.device_sign_in(f"bob-{r}", "wrong")
            except RuntimeError as e:
                wrong = str(e)
            self.step(11, "device sign-in (parley's flow) through the mock provider exchanges into acme",
                      d_status == 200 and (d_out.get("claims") or {}).get("identity") == b_claims.get("identity") and wrong is not None,
                      f"exchange HTTP {d_status}, same identity as B's browser sign-in: {(d_out.get('claims') or {}).get('identity') == b_claims.get('identity')}; a wrong password: refused")
        except RuntimeError as e:
            self.step(11, "device sign-in (parley's flow) through the mock provider exchanges into acme", False, str(e))

        # 12. review follow-ups
        squat_status, squat = self.api("POST", "/api/v1/account/tenants", c, {"display_name": "Demo", "slug": "demo"})
        seat_status, seated = self.api("POST", "/api/v1/tenant/members", a_tok, {"username": "admin", "kind": "service"})
        seated_name = (seated.get("member") or {}).get("username")
        secrets = dict(line.strip().split("=", 1) for line in open(f"{self.state}/secrets.env") if "=" in line)
        admin_status, _ = self.api("POST", "/auth/token", body={"username": "admin", "password": secrets["ADMIN_PASSWORD"]})
        d = self.sign_up(f"dee-{r}", "pw-d-" + r)
        _, adm_inv = self.api("POST", "/api/v1/tenant/person-invitations", a_tok, {"admin": True})
        self.api("POST", "/api/v1/account/invitations/redeem", d, {"token": adm_inv.get("token", "")})
        _, d_out = self.acting(d, acme)
        d_tok, d_user = d_out.get("token", ""), (d_out.get("claims") or {}).get("sub", "")
        _, d_link = self.api("POST", "/api/v1/tenant/person-invitations", d_tok, {})
        rm_status, _ = self.api("DELETE", f"/api/v1/tenant/members/{d_user}", a_tok)
        mint_after, _ = self.api("POST", "/api/v1/tenant/person-invitations", d_tok, {"admin": True})
        link_after, _ = self.api("POST", "/api/v1/account/invitations/redeem", self.sign_up(f"eli-{r}", "pw-eli-" + r), {"token": d_link.get("token", "")})
        self.step(12, "review follow-ups: no slug squat, no identity pull, a removed admin is out",
                  squat_status == 409 and squat.get("code") == "slug_taken"
                  and seat_status == 200 and seated_name == f"{acme}.admin" and admin_status == 200
                  and rm_status == 200 and mint_after == 403 and link_after == 404,
                  f"slug demo HTTP {squat_status} {squat.get('code')}; seating 'admin' made {seated_name}; demo admin still signs in "
                  f"HTTP {admin_status}; removed admin mints HTTP {mint_after}, its link redeems HTTP {link_after}")

        # 13. close sign-up, check, re-open
        flip = self.flip_signup("closed")
        if flip is not None:
            self.step(13, "closing sign-up keeps A and refuses a new person", False, flip)
        else:
            a_closed_status, a_closed = self.acting(a, acme)
            inv_status, _ = self.api("POST", "/api/v1/tenant/person-invitations", a_closed.get("token", ""), {})
            newbie = self.sign_up(f"new-{r}", "pw-new-" + r)
            new_acct, new_out = self.api("POST", "/api/v1/account", newbie)
            new_tok, _ = self.acting(newbie)
            new_tenant, new_tenant_out = self.api("POST", "/api/v1/account/tenants", newbie, {"display_name": "Closed"})
            # A already made 3 of 3 (step 10): the quota answers, not the closed sign-up.
            a_tenant, a_tenant_out = self.api("POST", "/api/v1/account/tenants", a, {"display_name": "Closed"})
            reopened = self.flip_signup("open")
            self.step(13, "closing sign-up keeps A and refuses a new person",
                      a_closed_status == 200 and (a_closed.get("claims") or {}).get("is_admin") is True and inv_status == 201
                      and new_acct == 403 and new_out.get("code") == "signup_closed" and new_tok == 401
                      and new_tenant == 403 and new_tenant_out.get("code") == "signup_closed"
                      and a_tenant == 403 and a_tenant_out.get("code") == "tenant_quota_exceeded" and reopened is None,
                      f"A into acme HTTP {a_closed_status}, A invites HTTP {inv_status}; new person: POST /account HTTP {new_acct} "
                      f"{new_out.get('code')}, exchange HTTP {new_tok}, tenant HTTP {new_tenant} {new_tenant_out.get('code')}; "
                      f"A's 4th tenant HTTP {a_tenant} {a_tenant_out.get('code')}; re-opened: {reopened or 'ok'}")

        # 14. an unknown username is refused, on both sign-in pages
        _, params = self.auth_params()
        unknown = f"nobody-{r}"
        u_status, u_err = self.page_post("/authorize", {**params, "username": unknown, "password": "pw-nobody-" + r})
        status, _, start = call("POST", self.idp + "/device_authorization", form={"client_id": "parley", "scope": "openid"})
        du_status, du_err = self.page_post("/device", {"user_code": start.get("user_code", ""), "username": unknown,
                                                       "password": "pw-nobody-" + r, "action": "approve"})
        self.step(14, "the mock provider refuses an unknown username",
                  u_status == 401 and bool(u_err) and status == 200 and du_status == 401 and bool(du_err),
                  f"/authorize HTTP {u_status} {u_err!r}; /device HTTP {du_status} {du_err!r}")

        # 15. a wrong password: the same refusal
        w_status, w_err = self.page_post("/authorize", {**params, "username": f"ana-{r}", "password": "wrong-" + r})
        dw_status, dw_err = self.page_post("/device", {"user_code": start.get("user_code", ""), "username": f"ana-{r}",
                                                       "password": "wrong-" + r, "action": "approve"})
        self.step(15, "a wrong password gets the same refusal as an unknown username",
                  (w_status, w_err) == (u_status, u_err) and (dw_status, dw_err) == (du_status, du_err),
                  f"/authorize HTTP {w_status} {w_err!r}; /device HTTP {dw_status} {dw_err!r}")

        # 16. the mint form is 404
        m_status, _, m_out = call("POST", self.idp + "/token", form={"user": f"mallory-{r}", "scope": "openid statefs:demo:mallory:active"})
        n_status, _, _ = call("POST", self.idp + "/token", form={"name": "check"})
        self.step(16, "the mint form is 404 (no -allow-mint)",
                  m_status == 404 and n_status == 404 and "id_token" not in m_out,
                  f"user= HTTP {m_status}, name= HTTP {n_status}")

        # 17. an invitation bound to an email
        try:
            x_name, y_name = f"xena-{r}", f"yuri-{r}"
            x = self.sign_up(x_name, "pw-x-" + r)
            y = self.sign_up(y_name, "pw-y-" + r)
            x_email = claims_of(x).get("email", "")
            self.api("POST", "/api/v1/account", x)
            self.api("POST", "/api/v1/account", y)
            _, a_now = self.acting(a, acme)
            a_now_tok = a_now.get("token", "")
            mint_status, bound = self.api("POST", "/api/v1/tenant/person-invitations", a_now_tok, {"email": x_email.upper()})
            bound_token, bound_id = bound.get("token", ""), (bound.get("invitation") or {}).get("id", "")
            y_status, y_out = self.api("POST", "/api/v1/account/invitations/redeem", y, {"token": bound_token})
            x_status, _ = self.api("POST", "/api/v1/account/invitations/redeem", x, {"token": bound_token})
            xa_status, xa_out = self.acting(x, acme)
            x_claims = xa_out.get("claims") or {}
            _, listed = self.api("GET", "/api/v1/tenant/person-invitations", a_now_tok)
            row = next((i for i in listed.get("invitations") or [] if i.get("id") == bound_id), {})
            again_status, _ = self.api("POST", "/api/v1/account/invitations/redeem", x, {"token": bound_token})
            self.step(17, "an email-bound invitation seats only its address (any case), once",
                      claims_of(x).get("email_verified") is True and mint_status == 201
                      and y_status == 403 and y_out.get("code") == "invitation_email_mismatch"
                      and x_status == 200 and xa_status == 200 and x_claims.get("is_admin") is False
                      and "manage" not in (x_claims.get("caps") or []) and row.get("uses_left") == 0 and again_status == 404,
                      f"minted for {x_email.upper()} HTTP {mint_status}; Y redeems HTTP {y_status} {y_out.get('code')}; "
                      f"X redeems HTTP {x_status}, exchange HTTP {xa_status}, is_admin {x_claims.get('is_admin')}, "
                      f"uses_left {row.get('uses_left')}, X again HTTP {again_status}")
        except RuntimeError as e:
            self.step(17, "an email-bound invitation seats only its address (any case), once", False, str(e))

        # 18. a signed-up user survives a provider restart
        restart = self.restart_idp()
        if restart is not None:
            self.step(18, "a signed-up user survives a provider restart", False, restart)
        else:
            try:
                a_again = self.sign_in(f"ana-{r}", pw["a"])
                ar_status, ar_out = self.acting(a_again, acme)
                self.step(18, "a signed-up user survives a provider restart",
                          claims_of(a_again).get("sub") == ca.get("sub") and ar_status == 200
                          and (ar_out.get("claims") or {}).get("is_admin") is True,
                          f"same sub {claims_of(a_again).get('sub') == ca.get('sub')}, exchange into acme HTTP {ar_status}")
            except RuntimeError as e:
                self.step(18, "a signed-up user survives a provider restart", False, str(e))

        self.sponsored_agents(a_name=f"ana-{r}", a_pw=pw["a"], acme=acme)
        self.audiences(b_name=f"bob-{r}", b_pw=pw["b"], acme=acme)
        self.accounts_issuer(a_name=f"ana-{r}", a_pw=pw["a"], acme=acme)
        self.code_route(a_name=f"ana-{r}", a_pw=pw["a"], acme=acme)

        print()
        print(("PASS" if self.failed == 0 else "FAIL") + f": accounts drill, {len(self.results) - self.failed}/{len(self.results)} steps passed")
        return self.failed == 0


    def sponsored_agents(self, a_name, a_pw, acme):
        """Steps 19 and 20: a sponsored agent, then its sponsor leaves."""
        r = self.run
        try:
            priv, pub = self.new_agent_key()
        except ImportError as e:
            self.step(19, "an id_token admin enrolls a sponsored agent that posts", False, f"needs cryptography: {e}")
            return
        try:
            a = self.sign_in(a_name, a_pw)
            _, a_out = self.acting(a, acme)
            a_tok = a_out.get("token", "")
            f = self.sign_up(f"fay-{r}", "pw-f-" + r)
            self.api("POST", "/api/v1/account", f)
            _, inv = self.api("POST", "/api/v1/tenant/person-invitations", a_tok, {"admin": True})
            self.api("POST", "/api/v1/account/invitations/redeem", f, {"token": inv.get("token", "")})
            f_status, f_out = self.acting(f, acme)
            f_claims, f_tok = f_out.get("claims") or {}, f_out.get("token", "")
            key_status, key_out = self.api("POST", "/api/v1/tenant/authenticators", f_tok, {"kind": "api_key", "label": "x"})
            auth = key_out.get("authenticator") or {}
            raw_key = key_out.get("key") or ""
            key_ex, _ = self.api("POST", "/auth/token", body={"api_key": raw_key})
            mint_status, minted = self.api("POST", "/api/v1/tenant/invitations", f_tok, {"kind": "agent", "name_prefix": "bot", "uses": 2})
            agent_inv = minted.get("token", "")
            policy = minted.get("invitation") or {}
            en_status, enrolled = self.enroll_agent(agent_inv, priv, pub)
            agent_name = (enrolled.get("identity") or {}).get("username", "")
            seat = enrolled.get("membership") or {}
            ex_status, ex_out = self.agent_exchange(agent_name, priv)
            agent_tok = ex_out.get("token", "")
            ns, rows = self.agent_posts(agent_tok)
            self.step(19, "an id_token admin enrolls a sponsored agent that posts",
                      f_status == 200 and f_claims.get("via") == "id_token" and f_claims.get("is_admin") is True
                      and key_status == 200 and auth.get("kind") == "api_key" and bool(raw_key)
                      and auth.get("sponsor_id") == f_claims.get("membership") and key_ex == 200
                      and mint_status == 200 and policy.get("sponsor_signin") is True and policy.get("sponsor") == f_claims.get("sub")
                      and en_status == 200 and seat.get("sponsor") == f_claims.get("sub") and seat.get("sponsor_signin") is True
                      and ex_status == 200 and (ex_out.get("claims") or {}).get("sponsor_signin") is True and rows == 1,
                      f"F's api key HTTP {key_status} sponsor {auth.get('sponsor_id')} exchange HTTP {key_ex}; agent invitation HTTP {mint_status}, sponsor "
                      f"{policy.get('sponsor')}; {agent_name} enrolled HTTP {en_status}, exchanged HTTP {ex_status}, "
                      f"appended to {ns} and read back {rows} row")
        except Exception as e:  # noqa: BLE001  (the step reports it)
            self.step(19, "an id_token admin enrolls a sponsored agent that posts", False, repr(e))
            return

        leave_status, _ = self.api("DELETE", f"/api/v1/account/tenants/{acme}", f)
        after_status, after = self.agent_exchange(agent_name, priv)
        tk_status, tk_out = self.api("GET", f"/auth/ticket?ns={ns}&verbs=write", agent_tok)
        key_after, key_body = self.api("POST", "/auth/token", body={"api_key": raw_key})
        priv2, pub2 = self.new_agent_key()
        again_status, _ = self.enroll_agent(agent_inv, priv2, pub2)
        self.step(20, "F leaves acme: F's agent, F's api key and F's invitation stop",
                  leave_status == 204 and after_status == 401 and tk_status == 403 and tk_out.get("code") == "seat_retired"
                  and bool(raw_key) and key_after == 403 and (key_body or {}).get("code") == "no_tenant" and again_status == 401,
                  f"leave HTTP {leave_status}; agent exchange HTTP {after_status}; live token's ticket HTTP {tk_status} "
                  f"{tk_out.get('code')}; api key exchange HTTP {key_after} {(key_body or {}).get('code')}; the invitation's second use HTTP {again_status}")

    def audiences(self, b_name, b_pw, acme):
        """Step 21: the directory accepts any REGISTERED audience, and a
        multi-audience token only when its azp is registered."""
        def both():
            device = self.device_sign_in(b_name, b_pw)
            console = self.sign_in(b_name, b_pw, via="provider")  # /auth/token's audience rule (see the doc)
            return self.acting(device, acme)[0], self.acting(console, acme)[0], device, console

        try:
            device_aud = claims_of(self.device_sign_in(b_name, b_pw))
            results = {}
            for label, audiences in (("[parley]", "parley"), ("[statefs]", "statefs"), ("default", None)):
                flip = self.flip_audiences(audiences)
                if flip is not None:
                    raise RuntimeError(flip)
                results[label] = both()[:2]
            ok = (device_aud.get("aud") == ["parley", "statefs"] and device_aud.get("azp") == "parley"
                  and results["[parley]"] == (200, 401) and results["[statefs]"] == (401, 200)
                  and results["default"] == (200, 200))
            self.step(21, "more than one audience: any registered audience, azp registered on a multi-audience token", ok,
                      f"device token aud {device_aud.get('aud')} azp {device_aud.get('azp')}; (device, console) exchange: "
                      + ", ".join(f"{k} {v}" for k, v in results.items()))
        except Exception as e:  # noqa: BLE001  (the step reports it; try to restore the default)
            self.flip_audiences(None)
            self.step(21, "more than one audience: any registered audience, azp registered on a multi-audience token", False, repr(e))

    def accounts_issuer(self, a_name, a_pw, acme):
        """Steps 22 and 23: an issuer of accounts only, closed, then by
        invitation; then the default trust file is restored."""
        r = self.run
        try:
            flip = self.flip_signup("closed", "accounts")
            if flip is not None:
                raise RuntimeError(flip)
            a = self.sign_in(a_name, a_pw)
            a_status, a_out = self.acting(a, acme)
            newbie = self.sign_up(f"gil-{r}", "pw-gil-" + r)
            post_status, post_out = self.api("POST", "/api/v1/account", newbie)
            _, view = self.api("GET", "/api/v1/account", newbie)
            self.step(22, "an accounts-only issuer closes: A keeps acme, a new person gets no account",
                      a_status == 200 and (a_out.get("claims") or {}).get("is_admin") is True
                      and post_status == 403 and post_out.get("code") == "signup_closed" and post_out.get("signup") == "closed"
                      and view.get("exists") is False and view.get("signup") == "closed",
                      f"A into acme HTTP {a_status}; new person: POST /account HTTP {post_status} {post_out.get('code')} "
                      f"signup {post_out.get('signup')}, exists {view.get('exists')}")
        except Exception as e:  # noqa: BLE001  (the step reports it)
            self.step(22, "an accounts-only issuer closes: A keeps acme, a new person gets no account", False, repr(e))

        try:
            flip = self.flip_signup("invite", "accounts")
            if flip is not None:
                raise RuntimeError(flip)
            a = self.sign_in(a_name, a_pw)
            a_status, a_out = self.acting(a, acme)
            a_tok = a_out.get("token", "")
            _, inv = self.api("POST", "/api/v1/tenant/person-invitations", a_tok, {"uses": 1})
            _, other = self.api("POST", "/api/v1/tenant/person-invitations", a_tok, {"email": f"someone-else-{r}@drill.example.test"})
            hal = self.sign_up(f"hal-{r}", "pw-hal-" + r)
            post_status, post_out = self.api("POST", "/api/v1/account", hal)
            ten_status, ten_out = self.api("POST", "/api/v1/account/tenants", hal, {"display_name": "Hal"})
            ex_status, ex_out = self.acting(hal)
            mis_status, mis_out = self.api("POST", "/api/v1/account/invitations/redeem", hal, {"token": other.get("token", "")})
            _, before = self.api("GET", "/api/v1/account", hal)
            red_status, red_out = self.api("POST", "/api/v1/account/invitations/redeem", hal, {"token": inv.get("token", "")})
            h_status, h_out = self.acting(hal, acme)
            h_claims = h_out.get("claims") or {}
            _, after = self.api("POST", "/api/v1/account", hal)
            refused = (post_status == 403 and post_out.get("code") == "signup_closed" and post_out.get("signup") == "invite"
                       and ten_status == 403 and ten_out.get("code") == "signup_closed"
                       and ex_status == 403 and ex_out.get("code") == "signup_closed" and "token" not in ex_out)
            created = (mis_status == 403 and mis_out.get("code") == "invitation_email_mismatch" and before.get("exists") is False
                       and red_status == 200 and (red_out.get("tenant") or {}).get("slug") == acme
                       and h_status == 200 and h_claims.get("is_admin") is False and after.get("exists") is True)
            self.step(23, "invite: a new person's account comes only from a valid invitation, seated in one go",
                      a_status == 200 and refused and created,
                      f"A into acme HTTP {a_status}; new person: POST /account HTTP {post_status} {post_out.get('code')} "
                      f"signup {post_out.get('signup')}, tenant HTTP {ten_status}, exchange HTTP {ex_status} {ex_out.get('code')}; "
                      f"another's invitation HTTP {mis_status} {mis_out.get('code')}, exists after {before.get('exists')}; "
                      f"A's invitation HTTP {red_status}, into acme HTTP {h_status} is_admin {h_claims.get('is_admin')}, "
                      f"account exists {after.get('exists')}")
        except Exception as e:  # noqa: BLE001  (the step reports it)
            self.step(23, "invite: a new person's account comes only from a valid invitation, seated in one go", False, repr(e))
        finally:
            restored = self.flip_signup("open")
            if restored is not None:
                self.step(23, "restore the default trust file (open, mapped)", False, restored)

    def code_route(self, a_name, a_pw, acme):
        """Step 24: POST /auth/oidc/code itself, against the live provider."""
        name = "the console's code exchange: the directory redeems, answers the acting token, refuses the rest"
        try:
            code, verifier, params = self.code_for(a_name, a_pw)
            ok_status, ok_out = self.redeem_at_directory(code, verifier, params, tenant=acme)
            leaked = "access_token" in ok_out or "refresh_token" in ok_out
            replay_status, replay_out = self.redeem_at_directory(code, verifier, params, tenant=acme)
            code2, _, params2 = self.code_for(a_name, a_pw)
            wrong_status, wrong_out = self.redeem_at_directory(code2, b64url(rand.token_bytes(48)), params2)
            code3, verifier3, params3 = self.code_for(a_name, a_pw)
            redir_status, redir_out = self.redeem_at_directory(code3, verifier3, params3,
                                                               redirect_uri="http://elsewhere.statefs.localhost/sso/callback")
            iss_status, iss_out = self.redeem_at_directory(code3, verifier3, params3, issuer="http://nobody.statefs.localhost")
            ok = (ok_status == 200 and ok_out.get("tenant") == acme and ok_out.get("token") and ok_out.get("id_token") and not leaked
                  and replay_status == 401 and replay_out.get("code") == "oidc_code_rejected" and replay_out.get("provider_error") == "invalid_grant"
                  and wrong_status == 401 and wrong_out.get("code") == "oidc_code_rejected"
                  and redir_status == 400 and redir_out.get("code") == "redirect_uri_not_allowed"
                  and iss_status == 401 and iss_out.get("code") == "issuer_not_trusted")
            self.step(24, name, ok,
                      f"code HTTP {ok_status} tenant {ok_out.get('tenant')} keys {sorted(ok_out)}; replay HTTP {replay_status} "
                      f"{replay_out.get('code')}/{replay_out.get('provider_error')}; wrong verifier HTTP {wrong_status} {wrong_out.get('code')}; "
                      f"redirect HTTP {redir_status} {redir_out.get('code')}; issuer HTTP {iss_status} {iss_out.get('code')}")
        except Exception as e:  # noqa: BLE001  (the step reports it)
            self.step(24, name, False, repr(e))


def main():
    state, port = sys.argv[1], sys.argv[2]
    if os.environ.get("STATEFS_E2E_LOCK_HELD") == "1":
        print(f"accounts drill against {state} (port {port}), the caller holds the lock")
        return 0 if Drill(port, state).main() else 1
    with open("/tmp/statefs-e2e.lock", "a+") as lock:
        deadline = time.time() + 600
        while True:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.time() > deadline:
                    print("FAIL: could not take /tmp/statefs-e2e.lock within 10 minutes")
                    return 1
                time.sleep(2)
        print(f"accounts drill against {state} (port {port}), lock held")
        return 0 if Drill(port, state).main() else 1


if __name__ == "__main__":
    sys.exit(main())
