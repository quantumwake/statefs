# statefs-localdev-idp: mock identity provider for local development (do not deploy)

> **Local development only. Never run it where a real credential is trusted.** Every token it signs says `local_development_only`, and the directory accepts such tokens only from an issuer configured with `allow_insecure_http`.

`statefs-localdev-idp` is a fake OpenID Connect identity provider. It lets a statefs directory on a laptop or a kind cluster sign people in through "Sign in with SSO" without a real provider. It serves discovery and a JWKS, and it signs ES256 `id_token`s for the users registered with it. A browser sign-in (authorization code with PKCE, on a page marked MOCK), the device grant and refresh tokens are served too. Its admin page, at `/admin`, shows and manages the users.

The kind cluster runs it for you (`make install`). The logic lives in [`pkg/localdevidp`](../../pkg/localdevidp), where tests run it in-process.

**The use guide is [`docs/guides/local-dev-idp.md`](../../docs/guides/local-dev-idp.md):** configuration, the seed file format, signing in from the user console, parley and the Python client, managing users, seeing tokens, resetting, and troubleshooting.

## What it supports

| Supported | Not supported |
|---|---|
| Discovery, JWKS (one ES256 key) | Client secrets, `client_credentials` |
| Authorization code with PKCE S256 (browser clients) | Implicit and hybrid flows |
| Native clients: loopback redirects on any port (RFC 8252) | `userinfo`, access tokens a server accepts |
| Device authorization grant (RFC 8628) | Revocation, introspection, logout endpoints |
| Rotating refresh tokens (`offline_access`) | More than one replica |
| Sign-up page (`-allow-signup`), mint form (`-allow-mint`) | |
| Admin page (`-dev-admin`) | |

## How it authenticates

Only registered users sign in, each with their own password. Users live in a SQLite file (`-db`, created 0600; `:memory:` keeps them in memory only). They come from a `-seed` file (written into the store on every start), from the `user` subcommand (password from a hidden prompt or stdin's first line, never a flag), from the admin page, or from the MOCK `/signup` page when `-allow-signup` is on. The store keeps a bcrypt hash of each password, never the password. The signing key is `-key-file` (a PEM file, created if absent) or a fresh key each start. Two switches sign without a password: `-allow-mint` serves a form at `POST /token` that signs any user and scope asked for, and `-mint` prints one token and exits. Both are off by default.

A person signs in with a username or with the account's email. On the sign-up page, an email in the username box is accepted. The page makes the username from the part before `@` and adds `-2`, `-3` when that name is taken. When the email box is empty, the typed email becomes the account's email. A refused username shows its error under the username field.

## The admin page

`-dev-admin` serves a web page at `/admin` for the person running the provider:

- **Users:** every user, with the `sub`, scope, groups and claims a sign-in puts in their `id_token`. Add, edit and remove a user, each in a dialog.
- **Sign-ins:** the last 200 `id_token`s issued (by grant and client) and refused sign-ins. It shows decoded claims only: the provider keeps no token.
- **Test id_token** (only with `-admin-tokens`): a signed token for one user, shown once, for a script or the Python client's `id_token_command`.
- **Export seed.json:** the users in the seed file format, each password as its bcrypt hash (`password_hash`). Paste it into the chart's `devIdp.seedUsers`, or run `STATEFS_DEMO_IDP_SEED=seed.json make install`.
- **Reset to the seed:** remove every user, then write the seed again.

The Users and Sign-ins lists update on their own. While the tab is visible, the page gets them again every 5 seconds, and at once after each change on the page. A hidden tab does not poll. The header shows **Live** and the time of the last update.

**Where changes live.** Each change is written to the `-db` file at once. On kind that file is on a volume, so users survive a pod restart. A new kind cluster, `-db :memory:` with a restart, and a reset all return to the seed. On every start the seed is written over its own users, so a change to a seed user lasts until the next start. Export to keep users.

**Protection.** Even for local development the page is not open to whoever reaches the host:

- without `-dev-admin`, every `/admin` path is 404;
- `-dev-admin` needs a password (`-admin-password-file`, or `STATEFS_LOCALDEV_IDP_ADMIN_PASSWORD`, at least 12 characters), or the binary refuses to start; `-admin-password-file`, `-admin-tokens` and `-admin-user` without `-dev-admin` are refused too;
- every `/admin` path, the page included, needs HTTP Basic authentication as `-admin-user` (default `admin`), compared in constant time; a wrong password is 401;
- a change also needs the header `X-Localdev-Idp-Admin: 1`, which a cross-site form cannot send;
- the page's Content-Security-Policy allows its own scripts only;
- the binary logs a `WARNING` at start-up while the page is on.

The kind chart generates the password into the Secret `statefs-localdev-idp-admin` and keeps it; `up.sh` prints the command that reads it.

The page is React on [`@quantumwake/terminal-ux-components`](https://www.npmjs.com/package/@quantumwake/terminal-ux-components), the library the statefs consoles use, in [`adminui/`](adminui). Vite builds it into `adminui/dist`, which is never tracked; the build tag `adminui` embeds it ([`assets_adminui.go`](assets_adminui.go)). A binary built without the tag serves the admin API and a page that says how to build the page.

## Build and run

```bash
make devidp                                                        # bin/statefs-localdev-idp, with the admin page (needs Node and npm)
go build -o bin/statefs-localdev-idp ./cmd/statefs-localdev-idp   # without the admin page
docker build -f deploy/docker/Dockerfile.localdev-idp -t statefs-localdev-idp:dev .   # always with the admin page
make install-idp                                                   # rebuild it on the kind demo
```

The admin page alone, against a running provider started with `-dev-admin` (the browser asks for the password):

```bash
cd cmd/statefs-localdev-idp/adminui && npm ci && IDP_PROXY=http://127.0.0.1:5556 npm run dev   # http://localhost:5174/admin/
npm test                                                                                       # vitest
```

It is not a release asset.

## Configuration

| Flag | Default | Meaning |
|---|---|---|
| `-issuer` | `http://127.0.0.1:5556` | issuer URL (`iss`), also the base of the advertised endpoints |
| `-audience` | `statefs` | `aud` of every token |
| `-listen` | `127.0.0.1:5556` | listen address; `STATEFS_LOCALDEV_IDP_LISTEN` overrides the default |
| `-db` | `statefs-localdev-idp.db` | SQLite user store; `:memory:` keeps users in memory only |
| `-seed` | (none) | JSON seed file of users, written into `-db` on every start |
| `-key-file` | (a fresh key per start) | PEM file holding the ES256 key; created when absent |
| `-client` | (none) | a sign-in client, repeatable: `<id>=<redirect_uri>[,...]` (browser, exact URIs) or `<id>=native[,...]` (a CLI: loopback on any port, device grant) |
| `-login-scope` | (none) | added to `openid` for a user with no scope of its own; `{user}` is the username |
| `-login-ttl` | `1h` | a sign-in's `id_token` lifetime (at most 720h) |
| `-allow-signup` | off | serve the MOCK `/signup` page |
| `-allow-mint` | off | serve the mint form (`POST /token` with no `grant_type`) |
| `-trust-forwarded-for` | off | count `/device` wrong entries per last `X-Forwarded-For` entry (behind a proxy that sets it) |
| `-dev-admin` | off | serve the admin page at `/admin` (needs an admin password) |
| `-admin-password-file` | (none) | the admin password's file (first line); `STATEFS_LOCALDEV_IDP_ADMIN_PASSWORD` when unset |
| `-admin-user` | `admin` | the admin page's Basic-auth username |
| `-admin-tokens` | off | the admin page may sign a test `id_token` for a user |
| `-mint` | off | print one token and exit; with `-user`, `-scope`, `-firm`, `-group`, `-claim name=value`, `-name <seed user>`, `-ttl` (default `1h`) |

`user add|list|remove [-db file]` manages the store, even while the server runs. `add` takes `-email` (required) and optionally `-given-name`, `-family-name`, `-scope`, `-firm`, `-group` and `-subject`. `list` never prints a hash.

Routes: `GET /.well-known/openid-configuration`, `GET /jwks.json`, `GET/POST /authorize`, `POST /token`, `POST /device_authorization`, `/device`, `/signup` when allowed, and `/admin/...` with `-dev-admin` (the API is listed in the guide and in [`pkg/localdevidp/admin.go`](../../pkg/localdevidp/admin.go)).

## Seed file

```json
{
  "check": {"user": "check", "password": "a-password-of-8-or-more", "scope": "openid statefs:demo:check:active",
            "claims": {"email": "check@localdev.test"}},
  "ana":   {"password_hash": "$2a$10$...", "given_name": "Ana", "groups": ["statefs-read"],
            "claims": {"email": "ana@example.test", "team": "core"}}
}
```

Each key is a username. Give `password` or `password_hash` (bcrypt), not both. The guide lists every field.

## Examples

```bash
bin/statefs-localdev-idp user add -db idp.db -email ana@example.test ana
bin/statefs-localdev-idp -db idp.db -key-file idp.pem -issuer http://127.0.0.1:5556 \
  -client statefs=http://127.0.0.1:8080/sso/callback
bin/statefs-localdev-idp -db idp.db -issuer http://idp.statefs.localhost -client parley=native
bin/statefs-localdev-idp -db idp.db -dev-admin -admin-password-file admin.pw -admin-tokens   # then open /admin
bin/statefs-localdev-idp -mint -key-file idp.pem -user alice -scope 'openid statefs:tenant:demo'
```

## Related

- [`docs/guides/local-dev-idp.md`](../../docs/guides/local-dev-idp.md): the use guide.
- [`INSTALL.md`](../../INSTALL.md): the kind demo and signing in with SSO.
- [`deploy/charts/statefs`](../../deploy/charts/statefs): the umbrella chart's `devIdp` values.
- [`deploy/oidc/`](../../deploy/oidc): directory trust files for this provider (`AUTH_OIDC_CONFIG`).
- [`statefs-node-cluster`](../../cluster/cmd/statefs-node-cluster/README.md): the directory that validates its tokens; its `check-token` subcommand dry-runs one.
