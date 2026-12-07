# Use guide: the local-development identity provider

This guide tells you how to run, configure and use `statefs-localdev-idp`. In this guide, "the IdP" is `statefs-localdev-idp`.

The guide uses ASD-STE100 Simplified Technical English. Each step has one instruction. Each warning comes before its step. The kind cluster itself is in [`INSTALL.md`](../../INSTALL.md).

## 1. What the IdP is

The IdP is a fake OpenID Connect provider. It signs `id_token`s for the users that you register with it.

Use it only for local development: on your computer or on a kind cluster.

> **WARNING:** Do not use the IdP in production. It is a mock: it has no rate limits that protect real accounts, and its admin page can give any user any claim.

Every token that the IdP signs has the claim `"local_development_only": true`. The statefs directory accepts this claim only from an issuer with `allow_insecure_http: true`. Do not set `allow_insecure_http` on a shared or production directory.

The source is in [`cmd/statefs-localdev-idp`](../../cmd/statefs-localdev-idp) (the binary) and [`pkg/localdevidp`](../../pkg/localdevidp) (the logic).

## 2. What the IdP supports

| Function | Supported | Notes |
|---|---|---|
| Discovery (`/.well-known/openid-configuration`) | Yes | |
| JWKS (`/jwks.json`) | Yes | One ES256 key. |
| Authorization code flow with PKCE (S256) | Yes | For a browser client, such as the user console. |
| Native clients (RFC 8252 loopback redirects) | Yes | For a CLI, such as parley. Any port on `127.0.0.1` or `[::1]`. |
| Device authorization grant (RFC 8628) | Yes | For a CLI on a computer with no browser. |
| Refresh tokens | Yes | Only when the sign-in asks for `offline_access`. Each refresh token works one time. |
| Sign-up page (`/signup`) | Yes, when `-allow-signup` is set | The kind cluster sets it. |
| Mint form (`POST /token` with no `grant_type`) | Yes, when `-allow-mint` is set | It signs any claims. The kind cluster does not set it. |
| Admin page (`/admin`) | Yes, when `-dev-admin` is set | See [section 8](#8-manage-users). |
| Client secrets, `client_credentials` grant | No | Every client is a public client. |
| Implicit flow, hybrid flow, `response_type=id_token` | No | Only `response_type=code`. |
| `userinfo` endpoint, access tokens that a server accepts | No | The `access_token` is a placeholder. statefs uses the `id_token`. |
| Token revocation, introspection, logout endpoints | No | A restart of the IdP cancels all refresh tokens. |
| More than one replica | No | Codes and refresh tokens are in the memory of one process. |

## 3. Terms

- **User:** a person who can sign in. A user has a username, an email, a password and optional claims.
- **User store:** the SQLite file that keeps the users (`-db`). The IdP keeps only a bcrypt hash of each password.
- **Seed file:** a JSON file of users (`-seed`). On each start, the IdP writes the seed users into the user store.
- **Admin page:** the web page at `/admin` that shows and changes the users.
- **Activity log:** the list of recent sign-ins in the memory of the IdP. It keeps decoded claims, not tokens.

## 4. Configure the IdP

### 4.1 Flags

| Flag | Default | What it does |
|---|---|---|
| `-issuer` | `http://127.0.0.1:5556` | The issuer URL (`iss`). The IdP also uses it as the base of its endpoint URLs. |
| `-audience` | `statefs` | The `aud` claim of every token. |
| `-listen` | `127.0.0.1:5556` | The listen address. `STATEFS_LOCALDEV_IDP_LISTEN` changes the default. |
| `-db` | `statefs-localdev-idp.db` | The user store. The IdP creates it with mode 0600. `:memory:` keeps the users in memory only. |
| `-seed` | none | The seed file. |
| `-key-file` | none | The PEM file of the signing key. The IdP creates it when it does not exist. With no file, the IdP makes a new key on each start. |
| `-client` | none | A client, repeatable. `<id>=<redirect_uri>[,...]` is a browser client. `<id>=native` is a CLI. |
| `-login-scope` | empty | Text that the IdP adds to `openid` for a user with no scope. `{user}` is the username. |
| `-login-ttl` | `1h` | The lifetime of a sign-in's `id_token`. The maximum is `720h`. |
| `-allow-signup` | off | Serve the sign-up page at `/signup`. |
| `-allow-mint` | off | Serve the mint form. |
| `-trust-forwarded-for` | off | Count wrong device-code entries per `X-Forwarded-For` address. Use it only behind a proxy that sets that header. |
| `-dev-admin` | off | Serve the admin page at `/admin`. It needs an admin password. |
| `-admin-password-file` | none | The file that holds the admin password (first line). |
| `-admin-user` | `admin` | The username of the admin page. |
| `-admin-tokens` | off | Let the admin page sign a test `id_token` for a user. |
| `-mint` | off | Print one token and stop. Use it with `-key-file`, `-user`, `-scope`, `-claim name=value`, `-ttl`. |

### 4.2 Environment variables

| Variable | What it does |
|---|---|
| `STATEFS_LOCALDEV_IDP_LISTEN` | The default of `-listen`. |
| `STATEFS_LOCALDEV_IDP_ADMIN_PASSWORD` | The admin password, when `-admin-password-file` is not set. |

### 4.3 Rules at start-up

The IdP stops with an error in these conditions:

- `-dev-admin` is set, and there is no admin password.
- The admin password has fewer than 12 characters.
- `-admin-password-file`, `-admin-tokens` or `-admin-user` is set without `-dev-admin`.
- A seed user has no `password` and no `password_hash`, or has both.

When `-dev-admin` is set, the IdP writes a `WARNING` line to its log at start-up.

### 4.4 The seed file

The seed file is a JSON object. Each key is a username. Each value is one user.

```json
{
  "check": {
    "user": "check",
    "password": "a-password-of-8-or-more",
    "scope": "openid statefs:demo:check:active",
    "claims": { "email": "check@localdev.test" }
  },
  "ana": {
    "password_hash": "$2a$10$7pAsjefmtAocDNMjRnt/r..PXGmzWiFmprgVrYYJns8TtTT3uYj3K",
    "given_name": "Ana",
    "family_name": "Lima",
    "firm": "acme",
    "groups": ["statefs-read", "statefs-write"],
    "claims": { "email": "ana@example.test", "team": "core" }
  }
}
```

| Field | Required | What it does |
|---|---|---|
| key | yes | The username: 1 to 63 of `a-z`, `0-9`, `.`, `_`, `-`. |
| `password` | one of the two | The password, 8 to 72 bytes. The IdP stores only its bcrypt hash. |
| `password_hash` | one of the two | A bcrypt hash of the password. The admin page's export writes this field. |
| `user` | no | The `sub` claim. Empty: a stable value from the username (`localdev-<hex>`). |
| `scope` | no | The `scope` claim. Empty: `openid` plus `-login-scope`. |
| `groups` | no | The `groups` claim. |
| `firm` | no | The `firm` claim. |
| `given_name`, `family_name` | no | The name claims. The IdP also sets `name`. |
| `claims` | no | More string claims. `claims.email` is the user's email. Empty email: `<username>@localdev.test`. |

The IdP rejects a field that is not in this table.

In the example, the hash is of the password `ana-password-1`.

## 5. Run the IdP on kind

The umbrella chart ([`deploy/charts/statefs`](../../deploy/charts/statefs)) runs the IdP when `devIdp.enabled` is `true`. The file [`values-kind.yaml`](../../deploy/charts/statefs/values-kind.yaml) sets it. It also sets `devIdp.admin.enabled` and `devIdp.admin.tokens`.

1. Start the kind cluster from the repository root:

   ```bash
   make install
   ```

2. Find the line `mock IdP admin` in the output. It gives the admin page URL and a command for the password.
3. Open `http://idp.statefs.localhost/admin` in a browser. Add `:<port>` when you chose a port.
4. Type the username `admin`.
5. Get the password with this command:

   ```bash
   kubectl --kubeconfig .statefs/statefs-demo/kubeconfig --context kind-statefs-demo \
     get secret statefs-localdev-idp-admin -o jsonpath='{.data.password}' | base64 --decode
   ```

6. Type the password.

On kind, the chart does these things:

- It runs one pod, `statefs-localdev-idp`, with the issuer `http://idp.statefs.localhost`.
- It registers two clients: `statefs` (the user console) and `parley` (native).
- It keeps the user store and the key on a volume, at `/data/users.db` and `/data/idp-key.pem`.
- It makes the Secret `statefs-localdev-idp-seed` with one seed user, `check`, and a random password.
- It makes the Secret `statefs-localdev-idp-admin` with a random admin password. It keeps both Secrets on upgrade and uninstall.

To change only the IdP after you edit its code, do this step:

```bash
make install-idp
```

| Chart value | Default | What it does |
|---|---|---|
| `devIdp.enabled` | `false` | Run the IdP. |
| `devIdp.issuer`, `devIdp.host`, `devIdp.redirectUri` | `http://idp.statefs.localhost`, `idp.statefs.localhost`, `http://home.statefs.localhost/sso/callback` | The issuer, the Ingress host and the console's callback. |
| `devIdp.loginTTL` | `1h` | The `id_token` lifetime. `STATEFS_DEMO_IDP_LOGIN_TTL` sets it from `up.sh`. |
| `devIdp.seedUser` | `check` | The one generated seed user. |
| `devIdp.seedUsers` | `{}` | More seed users, in the seed file format. |
| `devIdp.admin.enabled` | `false` | Serve the admin page. |
| `devIdp.admin.tokens` | `false` | Let the admin page sign test tokens. |

## 6. Run the IdP without kind

### 6.1 Build the binary with the admin page

The admin page is a web application. Node and npm build it. A plain `go build` has no admin page; `/admin/` then shows how to build it.

1. Build the binary:

   ```bash
   make devidp
   ```

2. Find the binary at `bin/statefs-localdev-idp`.

### 6.2 Start the IdP

> **WARNING:** Keep the admin password out of shell history. Write it to a file with mode 0600.

1. Make an admin password file:

   ```bash
   (umask 077; openssl rand -base64 24 > admin.pw)
   ```

2. Start the IdP:

   ```bash
   bin/statefs-localdev-idp -db idp.db -key-file idp.pem -seed seed.json \
     -issuer http://127.0.0.1:5556 \
     -client statefs=http://127.0.0.1:5173/sso/callback -client parley=native \
     -dev-admin -admin-password-file admin.pw -admin-tokens
   ```

3. Open `http://127.0.0.1:5556/admin` in a browser.

To run from source without the admin page, use `go run`:

```bash
go run ./cmd/statefs-localdev-idp -db :memory: -seed seed.json -client parley=native
```

## 7. Sign in

### 7.1 From the user console

1. Open `http://home.statefs.localhost`.
2. Click **Sign in with SSO**.
3. Type the username or the email of a user, and the password.
4. Click **sign in (mock)**.

A user with no organization comes back to the account page. Create an organization there, or redeem an invitation.

### 7.2 From parley

Do these steps with the native client `parley`. The examples use the kind cluster on port 80.

1. Make a profile:

   ```bash
   parley profile create kind --directory http://directory.statefs.localhost \
     --auth oidc --issuer http://idp.statefs.localhost --client-id parley \
     --flow device --scopes offline_access --use
   ```

2. Start the sign-in:

   ```bash
   parley login
   ```

3. Open the `/device` URL that parley shows.
4. Type the code, the username (or the email) and the password.
5. Click **sign in the device (mock)**.

With a browser on the same computer, use `--flow pkce_loopback` in step 1. parley then opens the browser.

### 7.3 From the Python client

The Python client runs `id_token_command` each time that it needs a new `id_token`. The admin page's test tokens give that command a token for one user.

> **WARNING:** A test token is a signed token. Do not paste it into a ticket, a chat or a log.

1. Put the admin password in the environment:

   ```bash
   export IDP_ADMIN_PASSWORD="$(kubectl --kubeconfig .statefs/statefs-demo/kubeconfig --context kind-statefs-demo \
     get secret statefs-localdev-idp-admin -o jsonpath='{.data.password}' | base64 --decode)"
   ```

2. Give the client the command:

   ```python
   from statefs_client import Client

   client = Client(
       "http://directory.statefs.localhost",
       tenant="demo",
       id_token_command=(
           "curl -fsS -u admin:$IDP_ADMIN_PASSWORD -H 'X-Localdev-Idp-Admin: 1' -X POST "
           "'http://idp.statefs.localhost/admin/api/users/ana/token?format=raw'"
       ),
   )
   ```

The token has the same `sub` as a browser sign-in by `ana`. So the client acts as the same account.

Without `-admin-tokens`, use the mint mode of the binary in the pod. Its `sub` is the `-user` value:

```bash
kubectl --kubeconfig .statefs/statefs-demo/kubeconfig --context kind-statefs-demo exec deploy/statefs-localdev-idp -- \
  statefs-localdev-idp -mint -key-file /data/idp-key.pem -issuer http://idp.statefs.localhost -user ana -scope openid
```

### 7.4 Sign up

The sign-up page is at `/signup`. The IdP serves it only with `-allow-signup`.

1. Click **Create one (mock sign-up)** on the sign-in page.
2. Type a username. Use letters, digits, `.`, `_` and `-`. Start with a letter or a digit.
3. Type the email and the password.
4. Click **create the account (mock)**.

You can type your email in the username box:

- The IdP makes the username from the part before `@`. For example, `Ana.Li+x@example.test` gives `ana.li-x`.
- When that username is taken, the IdP adds `-2`, then `-3`, and so on.
- When the email box is empty, the IdP uses the typed email as the account's email.
- When the email box has an email, the IdP keeps that email.

When the IdP refuses a username, the error shows under the username field. The form keeps what you typed.

You can then sign in with the username or with the email.

## 8. Manage users

### 8.1 With the admin page

To add a user:

1. Open the admin page.
2. Click **Add a user**.
3. Type the username, the email and the password.
4. Optional: type the other claims. For an extra claim, type `name=value` and push Enter.
5. Click **Add user**.

To change a user:

1. Click the pencil icon on the user's row.
2. Change the fields.
3. Leave **Password** empty to keep the password.
4. Click **Save**.

You cannot change a username. Remove the user and add a new one.

> **CAUTION:** The IdP writes the seed over the seed users on each start. A change to a seed user lasts only until the next start.

To remove a user:

1. Click the bin icon on the user's row.
2. Click **Remove**.

The removed user cannot refresh a token. The directory keeps the user's account.

### 8.2 With the command line

The `user` subcommand changes the same user store, also while the IdP runs. It reads the password from the terminal or from the first line of stdin.

```bash
statefs-localdev-idp user add -db idp.db -email ana@example.test ana
statefs-localdev-idp user list -db idp.db
statefs-localdev-idp user remove -db idp.db ana
```

On kind, run the subcommand in the pod:

```bash
kubectl --kubeconfig .statefs/statefs-demo/kubeconfig --context kind-statefs-demo exec -i \
  deploy/statefs-localdev-idp -- statefs-localdev-idp user add -db /data/users.db -email ana@example.test ana
```

### 8.3 With the seed file

1. Add the user to the seed file.
2. Restart the IdP.

## 9. Keep the users

The IdP writes each change to the user store at once.

| Event | What happens to the users |
|---|---|
| The pod or the process restarts | Users stay. Seed users go back to the seed. |
| `-db :memory:` and a restart | Only the seed users stay. |
| `make down`, then `make install` (a new kind cluster) | Only the seed users stay. |
| **Reset to the seed** on the admin page | Only the seed users stay. |

To keep users for a new kind cluster:

1. Open the admin page.
2. Click **Export seed.json**.
3. Keep the downloaded file.
4. Start the next cluster with the file:

   ```bash
   STATEFS_DEMO_IDP_SEED=seed.json make install
   ```

`up.sh` copies the file to `.statefs/<name>/idp-seed.json` and uses it on later runs. Delete that copy to stop.

You can also put the file's users under `devIdp.seedUsers` in your chart values.

The export has a bcrypt hash of each password (`password_hash`), not the password. Each user signs in with the same password as before.

## 10. See the tokens that the IdP issues

1. Open the admin page.
2. Click **Sign-ins**.
3. Click a row with the outcome **Issued**.

The dialog shows the decoded claims of that `id_token`. The IdP does not keep tokens, so the page cannot show one.

The log keeps the last 200 entries. A restart clears it. Click **Clear** to clear it.

A refused sign-in shows the outcome **Refused**. The IdP gives one refusal for an unknown username, an unknown email and a wrong password.

The Users and Sign-ins lists update on their own. You do not have to reload the page:

- While the tab is visible, the page gets the lists again every 5 seconds.
- After each change on the page, the page gets the lists again at once.
- A hidden tab does not poll. When you show the tab again, the page gets the lists at once.

The header shows **Live** and the time of the last update. It shows **Not updating** when the IdP does not answer.

To get a signed test token, click the key icon on a user's row. The icon shows only with `-admin-tokens`. The dialog shows the token one time.

## 11. Reset the IdP

To reset the users:

1. Open the admin page.
2. Click **Reset to the seed**.
3. Click **Reset**.

To reset everything on kind, including the signing key:

> **CAUTION:** This step deletes the user store and the key. Tokens signed before it do not verify after it.

1. Delete the IdP's volume claim and pod:

   ```bash
   kubectl --kubeconfig .statefs/statefs-demo/kubeconfig --context kind-statefs-demo delete pvc statefs-localdev-idp-users --wait=false
   kubectl --kubeconfig .statefs/statefs-demo/kubeconfig --context kind-statefs-demo delete pod -l app=statefs-localdev-idp
   ```

2. Run the chart step again:

   ```bash
   make install-idp
   ```

## 12. How the admin page is protected

- The admin page exists only with `-dev-admin`. Without it, every `/admin` path gives 404.
- Every `/admin` path needs HTTP Basic authentication, the page included. A wrong password gives 401.
- A change (any method other than GET) also needs the header `X-Localdev-Idp-Admin: 1`. A cross-site form cannot send it.
- The page loads scripts only from the IdP (Content-Security-Policy).
- On kind, the chart makes a random password of 24 characters and keeps it in a Secret.
- The kind ports listen on `127.0.0.1` only.

## 13. Troubleshooting

| Symptom | Cause | Remedy |
|---|---|---|
| `/admin` gives 404. | The IdP runs without `-dev-admin`. | Set `devIdp.admin.enabled: true`, or add `-dev-admin`. |
| `/admin` asks for a password again and again. | The password is wrong. | Get it again from the Secret `statefs-localdev-idp-admin`. |
| `/admin/` says that the page was not built. | The binary was built without `-tags adminui`. | Run `make devidp`. On kind, run `make install-images install-idp`. |
| A change on the admin page gives 403. | The request has no `X-Localdev-Idp-Admin: 1` header. | Add the header to your script. |
| The IdP stops: "-dev-admin needs an admin password". | No password file and no environment variable. | Set `-admin-password-file` or `STATEFS_LOCALDEV_IDP_ADMIN_PASSWORD`. |
| The pod does not start after you add `devIdp.seedUsers`. | A seed user has an error. | Read the log: `kubectl ... logs deploy/statefs-localdev-idp`. |
| The sign-in page says "unknown username or wrong password". | The user does not exist, or the password is wrong. | Look for the user on the admin page. Set a new password there. |
| The sign-up page shows an error under the username field. | The username has a character that is not allowed, or the username is taken. | Use letters, digits, `.`, `_` and `-`, and start with a letter or a digit. Or type your email in the username box. |
| A user that you changed has the old values again. | The user is a seed user. The IdP wrote the seed again at start. | Change the seed, or export and use `STATEFS_DEMO_IDP_SEED`. |
| parley says `invalid_grant` on refresh. | The IdP restarted, or the user was removed. | Run `parley login` again. |
| The directory refuses the token: `local_development_only`. | The directory's issuer entry has no `allow_insecure_http: true`. | Use the kind values. Do not set it on a shared directory. |
| The directory refuses the token: wrong issuer. | `-issuer` is not the URL in the directory's trust file. | Use the same URL in both, with the port. |
| The device page says "too many wrong entries from here". | Five wrong entries in one minute from one address. | Wait one minute. |

## 14. Admin API reference

All routes need HTTP Basic authentication. A route with a method other than GET also needs `X-Localdev-Idp-Admin: 1`.

| Method and path | What it does |
|---|---|
| `GET /admin/` | The admin page. |
| `GET /admin/api/info` | The issuer, the clients, the switches and the user store. |
| `GET /admin/api/users` | All users, with their `sub` and scope as tokens show them. |
| `POST /admin/api/users` | Add a user. The body is JSON: `username`, `email`, `password`, and optional `given_name`, `family_name`, `subject`, `firm`, `scope`, `groups`, `claims`. |
| `PUT /admin/api/users/{username}` | Change a user. An empty `password` keeps the password. |
| `DELETE /admin/api/users/{username}` | Remove a user. |
| `POST /admin/api/users/{username}/token` | Sign a test `id_token`. Only with `-admin-tokens`. `?format=raw` gives the token as text. |
| `GET /admin/api/activity` | The activity log, newest first. |
| `DELETE /admin/api/activity` | Clear the activity log. |
| `GET /admin/api/export` | The users as `seed.json`. |
| `POST /admin/api/reset` | Remove all users, then write the seed again. |
