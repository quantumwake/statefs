# Enrollment — how a service or agent registers its own public key

*Status: as built in v0.5.6 (RFC-0011 §12.3 / §12.4). Tested by
`cluster/pkg/api/identity_test.go`, including the reuse-refused case.*

Enrollment answers one question: **how does a machine that has never
talked to statefs get a credential without a human pasting a key or a
secret travelling to it?** The private key is born on the machine and
never leaves it. What travels is a short-lived, single-use *enrollment
token* minted by a tenant admin, and what comes back is the machine's
public key registered as an authenticator on the intended identity.

Enrollment is the keys-only path for **service** and **agent** members
(RFC-0011 §13). A person can also enroll a laptop key the same way; a
person's console session simply has the pasting alternative.

## 1. The flow

```mermaid
sequenceDiagram
    participant A as Tenant admin (console / API)
    participant D as Directory
    participant DB as Postgres
    participant H as Service host (statefs keygen / enroll)

    A->>D: POST /api/v1/tenant/enroll-tokens {username}<br/>(acting token, admin)
    D->>D: memberOf(username) — the identity must be seated in this tenant
    D->>D: raw = "en_" + 32 random bytes (base64url)
    D->>DB: INSERT statefs_enrollment_token<br/>(token_hash = SHA-256(raw), identity_id, created_by, expires_at = now + 15m)
    D-->>A: {token: raw, enroll_url: PUBLIC_URL + "/enroll#" + raw, username, expires_at}
    A-->>H: hand the enrollment URL to the host (once, out of band)

    H->>H: statefs keygen — Ed25519 keypair → ~/.statefs/identity (0600)
    H->>H: statefs enroll <url> — directory = scheme+host, token = fragment
    H->>D: POST /auth/enroll {token, public_key, alg, label, caps?}<br/>(NO bearer — the token IS the proof)
    D->>D: caps ⊆ {read, write, own, manage} (default read, write, own)<br/>alg supported (ed25519), key = 32 raw bytes
    D->>DB: UPDATE statefs_enrollment_token SET used_at = now()<br/>WHERE token_hash = SHA-256(token) AND used_at IS NULL AND expires_at > now()<br/>RETURNING identity_id
    alt no row (unknown · expired · already used)
        D-->>H: 401 invalid, expired, or used enrollment token
    else one row
        D->>DB: INSERT statefs_authenticator<br/>(identity_id, kind = public_key, alg, material = public_key, label, caps)
        D-->>H: 200 {authenticator}
    end

    Note over H,D: from now on the host proves itself with a signed assertion
    H->>D: POST /auth/token {assertion (signed with the private key), tenant?}
    D->>DB: PublicKeysOf(username) → verify signature against the enrolled key
    D-->>H: {token: acting token (15m), claims, memberships}
```

## 2. What the server looks up, step by step

| Step | Endpoint | Who | Lookup | Outcome |
|---|---|---|---|---|
| Mint | `POST /api/v1/tenant/enroll-tokens` `{username, caps?}` | tenant admin (acting token) | `memberOf(tenant, username)` — refuses a username not seated in the caller's tenant; `caps` (default read, write, own) are **bound to the token** | a raw token `en_…` and the **enrollment URL** `<PUBLIC_URL>/enroll#<token>` returned **once**; only the token's SHA-256 is stored, bound to the member's `identity_id`, expiring in 15 minutes |
| Burn + register | `POST /auth/enroll` | **unauthenticated** — the token is the credential | one atomic `UPDATE … WHERE token_hash = ? AND used_at IS NULL AND expires_at > now() RETURNING identity_id` | the row is marked used in the same statement that reads it, so two racing callers cannot both succeed; the returned `identity_id` is where the public key lands |
| Register | same request | — | `AddAuthenticator(identity, public_key, alg, material, label, caps)` | an `AUTHENTICATOR` row of kind `public_key`; the console lists it, the graph draws it |
| Use | `POST /auth/token` | the host, by signed assertion | `PublicKeysOf(username)` — every unexpired public-key authenticator on the identity is tried | an acting token whose `caps` are the enrolled key's (narrowing only). Every call must carry a FRESHLY signed assertion (a fresh `iat` and `nonce`) — a re-sent one, including one re-sent after the exchange answers "choose a tenant" (§1), is a replay of the same (sub, nonce) pair and is refused (401), never silently accepted a second time (RFC-0019 review F9). |

The token is bound to an identity and to the tenant where it was minted.
The enrolled key signs in to that tenant and to no other, also when the
identity has seats in several
([PERMISSIONS.md §1b](PERMISSIONS.md#1b-a-credential-acts-in-the-tenant-where-it-was-made)).
What the token does **not** carry: it is not bound to a host or an IP.
Anyone holding an unused token inside its 15-minute
window can register *a* public key on that identity — so the token is
handed over once, out of band, exactly like a one-time invite.

## 3. Properties

- **The private key never travels.** `statefs keygen` (or
  `python -m statefs_client keygen`) generates it on the host; only the
  base64 public half goes in the request.
- **Single use, atomically.** Consumption is one `UPDATE … RETURNING`
  under Postgres row semantics; a second presentation gets 401, and
  `identity_test.go` asserts that.
- **Short-lived.** `enrollmentTTL = 15 * time.Minute`
  (`cluster/pkg/api/identity.go`). An expired token is indistinguishable
  from an unknown one (401).
- **Never stored raw.** The table holds `token_hash` only
  (`statefs_enrollment_token`: `token_hash PK, identity_id, created_by,
  created_at, expires_at, used_at`). A database read cannot recover a
  usable token.
- **Capabilities are chosen by the admin at mint** (`read`, `write`,
  `own`, `manage`; default read + write + own) and bound to the token. The enrolled
  key carries them, and so does every acting token that key exchanges
  for — the session's rights are decided when the URL is minted. The host
  may ask for fewer at `/auth/enroll`, never more (403, token burnt). The whole tenant plane
  (`/api/v1/tenant/*` — members, credentials, grants, the graph) is
  `manage`-gated (`tenantActor`), so a default-caps key gets 403 there
  while reading and writing its namespaces normally.
- **Algorithms.** `ed25519` today (`supportedAlgs`, 32-byte raw key).
  The `alg` field is the seam for post-quantum schemes (RFC-0011 §12.4).
- **Auditable.** Mint and enrollment are logged with tenant, username,
  alg, and label; the authenticator row carries `created_at`,
  `last_used_at`, and — once the token is exchanged — sessions in the
  token-issue log (RFC-0012 §4).

## 4. The enrollment URL — one string names the installation

There can be many statefs installations (one per use case), so what an
admin hands a host must say **which** installation as well as the token:

```
https://directory.example.com/enroll#en_3kq…      ← <PUBLIC_URL>/enroll#<token>
```

- The base is the directory's public address (`PUBLIC_URL`, set by the
  chart from the ingress domain; the server falls back to the forwarded
  host). The CLI takes `scheme://host` from it, so `--directory` is not
  needed. A `--directory` that names another address is refused before
  anything is sent.
- The token rides in the **fragment**: browsers and proxies never send
  fragments, so it cannot land in an access log.
- `statefs enroll <url>` records the directory in the identity file
  (`directory` field), so the CLI on that host defaults to the
  installation it enrolled with. `DIRECTORY_URL`, `STATEFS_DOMAIN` and the
  default of the build come before it. When they name another directory,
  nothing is recorded, and the command says so.
- A key file that already names a directory keeps it: `statefs enroll`
  refuses a URL of another directory. `statefs login <url> --username
  <name>` makes a separate key for it.
- The URL must be `https://`. `http://` works for this machine, and with
  `--allow-http` on a private network that you trust: the token and the
  passphrase then travel in clear text.
- `statefs enroll` signs in as nobody: the token is the proof. The context
  of a person who uses that machine stays as it is.

## 5. Doing it

On either console: select the service or agent → **enrollment URL**; it
is minted inline in the inspector and shown once. On the host, one line
makes the key, enrolls it, and makes the member the current context of
`statefs` there:

```sh
statefs login "https://directory.example.com/enroll#en_…" --username etl
```

It prints where the key file is. `statefs context use` goes back to
another context.

To keep the current context, and to have the key where the SDKs look for
it, use two lines (`statefs` v0.7.7 or later; before it, `enroll` failed on
a new machine):

```sh
statefs keygen --username etl                          # writes ~/.statefs/identity (0600)
statefs enroll "https://directory.example.com/enroll#en_…" --label host-1
export STATEFS_KEY_FILE=~/.statefs/identity            # the SDKs pick it up
```

A bare token still works: `statefs enroll --directory <url> --enroll-token en_…`.
Without `--directory` it goes to the directory of the current context.

Or with the Python client (`pip install "statefs-client[keypair]"`):

```sh
python -m statefs_client keygen --username etl
curl -X POST https://directory.example.com/auth/enroll \
  -H 'content-type: application/json' \
  -d '{"token":"en_…","public_key":"<printed public key>","label":"host-1"}'
```

Thereafter `Client(directory, key_file=…)` (Python) or
`client.CredentialsFromEnv()` (Go) exchange a signed assertion for acting
tokens; no long-lived secret exists on the host beyond the key file.

## 6. Failure modes

| Response | Cause |
|---|---|
| `400 body must be {token, public_key, alg?, label, caps?}` | malformed JSON or missing token |
| `400 caps must be a subset of read, write, own, manage` | unknown capability |
| `400 public_key must be base64 raw key material of a supported alg` | wrong alg name, not base64, wrong length |
| `401 invalid, expired, or used enrollment token` | unknown hash, `expires_at` passed, or already burnt — including the race loser |
| `409 …already exists` | the same public key material is already registered on the identity |

## 7. Invitations — enrollment bound to a POLICY instead of a member

*Status: as built 2026-09-07 (RFC-0011 §12.5). Additive — every `en_` token above keeps working
unchanged.*

Everything in §1–§6 assumes an admin can name the member first. Agents
break that assumption: a host may start dozens of sessions a day, and each
one should be its own principal so that what it writes and owns is
attributable to **it**, not to whichever long-lived identity happened to
be on the machine. Nobody is at a console to seat a member per session.

So: an enrollment token bound to a **policy**. The admin decides once what
kind of identity the token may create, the capability ceiling, the name
prefix, how many redemptions, how long, whether the identities lapse, who
sponsors them. Every redemption then creates the IDENTITY, the MEMBERSHIP
and the AUTHENTICATOR **in one transaction**.

```mermaid
sequenceDiagram
    participant A as Tenant admin (console / API)
    participant D as Directory
    participant DB as Postgres
    participant H as Agent host (per session)

    A->>D: POST /api/v1/tenant/invitations<br/>{kind, caps, name_prefix, uses, ttl_seconds, ephemeral, sponsor, labels}
    D->>D: admin seat AND cap manage · kind in {service, agent}<br/>caps subset of the minter's own (withinCaps)
    D->>D: raw = "in_" + 32 random bytes (base64url)
    D->>DB: INSERT statefs_invitation (token_hash = SHA-256(raw), policy, expires_at)
    D-->>A: {invitation, token: raw, enroll_url: PUBLIC_URL + "/enroll#" + raw}
    A-->>H: the host keeps ONE url in its config

    loop every session
        H->>H: keygen — Ed25519 keypair, private half never leaves
        H->>H: proof = base64url(sign(SHA-256(token) ‖ public key))
        H->>D: POST /auth/enroll {token, public_key, alg, label, proof, passphrase?, caps?, username?}
        D->>DB: SELECT policy WHERE token_hash = ? AND live
        D->>D: verify proof against the presented key
        alt protected and no passphrase presented
            D-->>H: 401 {code: passphrase_required} — a question, not a guess: not counted
        else protected and passphrase wrong
            D->>DB: UPDATE failed_attempts + 1 · revoke at 5
            D-->>H: 401 wrong passphrase — counted
        end
        D->>D: caps subset of the policy's · username = prefix + "-" + fingerprint
        alt proof, passphrase, caps or name refused
            D-->>H: 401 / 403 / 400 — no use spent, the invitation stays live
        else accepted
            D->>DB: BEGIN<br/>UPDATE statefs_invitation SET uses_left = uses_left - 1<br/>WHERE token_hash = ? AND live RETURNING policy<br/>INSERT statefs_identity (kind, invited_by, labels, expires_at)<br/>INSERT statefs_membership (tenant, is_admin = false, sponsor_id)<br/>INSERT statefs_authenticator (public_key, caps)<br/>COMMIT
            D-->>H: 200 {identity, membership, authenticator}
        end
        H->>D: POST /auth/token {assertion}
        D-->>H: acting token for THIS session's principal
    end
```

### 7.1 The policy

| Field | Meaning | Default |
|---|---|---|
| `kind` | `service` or `agent` — **never `person`** (people sign in; an unattended token must not manufacture one) | `agent` |
| `caps` | the **ceiling** for every key the token creates; the host may narrow at redemption, never widen | `read,write,own` |
| `name_prefix` | usernames are `<prefix>-<first 8 hex of SHA-256 over the public key>` — unique by construction | the minter's username |
| `uses` | `1`, `n`, or `0` for unlimited until expiry (the reusable token a host keeps in its config) | `1` |
| `ttl_seconds` | mint-time bound on redemptions | 15 m single-use, 30 d reusable; never over 30 d |
| `ephemeral` / `ephemeral_seconds` | identities it creates lapse this long after their **last** exchange | off; `true` means 24 h |
| `sponsor` | a member of this tenant, recorded as `sponsor_id` on every seat it creates (§7.4) | the minter |
| `sponsor_access` | what the sponsor may do: `read` or `own` | `own` |
| `labels` | free-form key/values copied onto each identity (`persona`, `host`, `team`) — display, **never authorization** | none |
| `passphrase` / `generate_passphrase` | the §7.3 second secret: type one, or ask for a six-word phrase answered **once** | none (optional, but recommended) |

The mint answers `{invitation, token, enroll_url, expires_at}`; the raw
token is shown exactly once and only its SHA-256 is stored.
`GET /api/v1/tenant/invitations` lists the policies with uses left and how
many identities each has created (and how many are still live).
`DELETE /api/v1/tenant/invitations/{id}` ends further redemptions —
identities already created are untouched.

### 7.2 Proof of possession — why `in_` needs what `en_` does not

An `en_` token is single-use and lives 15 minutes: presenting the secret
is proof enough, because presenting it also destroys it. An `in_` token
may be reusable and live a month, so anyone who ever saw it could
otherwise mint a principal under a key of their own choosing. The
invitation therefore demands that the key speak for itself:

```
proof = base64url( ed25519_sign( privkey, SHA-256(token) ‖ raw public key ) )
```

Binding the signature to **both** the token and the key makes the proof
useless for any other key, and a stolen key useless without the token.
`proof` is **required** for `in_` and ignored for `en_`. The canonical
message is built in one place — `identityfile.InvitationProofMessage`
(Go), `IdentityFile.invitation_proof` (Python) — and verified in
`verifyInvitationProof`.

### 7.3 The passphrase — a second secret that never rides in the URL

*Applies to BOTH token kinds (`en_` and `in_`). Optional everywhere, and
recommended: minting without one works exactly as it always did and gets a
one-line nudge, never an error.*

An enrollment URL is a bearer secret: whoever sees it can redeem it. URLs
get pasted into chats, terminals and transcripts, and agent hosts often
capture transcripts. A passphrase splits the
credential in two, so a URL scraped out of a log is not on its own enough.

| Piece | As built |
|---|---|
| Mint | `passphrase` (typed) or `generate_passphrase: true` on `POST /api/v1/tenant/enroll-tokens` and `POST /api/v1/tenant/invitations`. A generated six-word phrase is answered **once**, beside the URL; a typed one is never echoed back. |
| Storage | `passphrase_hash`, an **argon2id** PHC string with its own salt and parameters. A passphrase is a human secret, so it gets a memory-hard KDF rather than the SHA-256 that suits a 256-bit token. |
| URL | unchanged — the token stays in the **fragment**. A protected URL adds `?p=1`, a non-secret hint that says only THAT a passphrase exists. |
| Redeem | `passphrase` in the **body** of `POST /auth/enroll`. Never a path, query, or fragment component. |
| Missing | `401 {"code": "passphrase_required"}`. A **question, not a guess** — it is the documented way a host discovers the requirement, so it is not counted. The token is untouched. |
| Wrong | `401 {"code": "passphrase_invalid"}`, counted. The token is **not** spent (unlike a caps widening, a passphrase miss is retryable — the host that has the URL may simply not have been handed the phrase yet). |
| Five wrong | the token is destroyed: an `en_` token is burnt, a reusable invitation is **revoked**. Revoking rather than spending a use is deliberate — otherwise a guesser could exhaust a reusable token instead of being stopped by it. |
| Host | `statefs login <url>` / `statefs enroll <url>` prompt hidden on a TTY when the directory answers `passphrase_required`; scripts set `STATEFS_ENROLL_PASSPHRASE` or pass `--passphrase-file`. There is deliberately no `--passphrase <value>`: argv is not a place for secrets. |
| Console | the mint dialog's "protect with a passphrase" toggle is **on by default**; the URL and the phrase are revealed as two separate boxes, because they are meant to travel by two channels and one box invites one paste. A protected URL is marked with a lock. |

**Why a second column rather than `hash(token ‖ passphrase)`.** The
single-column form is attractive — the URL alone would hash to nothing on
file — but it cannot support the rest of this table: `passphrase_required`,
the attempt counter and the five-failure destruction all need the row to be
locatable from the token alone, and under a combined hash a wrong
passphrase simply finds nothing. Since the design deliberately reveals that
a token exists (the `?p=1` hint says as much), the column bought less than
it cost. The verifier is argon2id, so a leaked database still yields
nothing usable.

Where it matters most: reusable invitations (§7.1), which sit in a host
config for weeks. With a passphrase the config holds the URL and the
keychain holds the phrase, so a leaked config is not a leaked tenant.

### 7.4 Sponsorship — why per-session principals stay readable

If every session is its own identity, the person who runs the agents is no
longer the owner of anything those sessions created, and their own logs
become unreadable to them. Rather than a grant per namespace:

- `statefs_membership.sponsor_id` names the sponsoring seat.
- A sponsor may `read` any namespace owned by a seat it sponsors, and with
  `sponsor_access: own` may act as its **owner** (re-scope, cordon, share,
  delete). One extra lookup in the access path, beside `owner == me`.
- Sponsorship is one level deep by construction: minting an invitation
  needs an admin seat with `manage`, which an invited agent never has, so
  chains cannot arise. It does not run backwards either — an agent gets
  nothing on its sponsor's namespaces.

### 7.5 Ephemeral identities and what they leave behind

`expires_at` on the identity is pushed forward on every exchange, so a
session still working never goes out from under itself. When the idle
window passes, the sweeper (`RetireExpiredIdentities`, run by the
directory holding the sweeper lock) **deletes the authenticators** — no
further exchange can succeed — and stamps `retired_at` on the seats,
which are **kept**. Nothing the identity owned is deleted: ownership,
grants and audit still resolve to a name, the sponsor reaches the data by
§7.4, and an admin by `manage`.

Retirement is by sweep, so a lapsed identity may still exchange for up to
one sweep interval. Revoke the invitation, or delete the authenticator, if
you need it to stop now.

### 7.6 Doing it

```sh
# admin, once per host user
curl -X POST https://directory.example.com/api/v1/tenant/invitations \
  -H "authorization: Bearer $ACTING_TOKEN" -H 'content-type: application/json' \
  -d '{"kind":"agent","caps":["read","write","own"],"name_prefix":"ana",
       "uses":0,"ttl_seconds":2592000,"ephemeral":true,"sponsor":"ana",
       "generate_passphrase":true}'
# → {"token":"in_…","enroll_url":"https://directory.example.com/enroll?p=1#in_…",
#    "passphrase":"<six-word-passphrase>"}   ← shown ONCE
# Send the URL and the passphrase by DIFFERENT channels.

# the host, every session — no --username: the directory names the principal.
# The passphrase is prompted (hidden) on a TTY; scripts use the environment.
statefs login "https://directory.example.com/enroll?p=1#in_…" --label "session-$SESSION_ID"
STATEFS_ENROLL_PASSPHRASE="<six-word-passphrase>" statefs login "<url>" --label "$SESSION_ID"
```

The CLI tells the two token kinds apart by prefix and takes the
invitation branch itself (`loginInvitation`). Go SDK:
`client.MintInvitation`, `client.Invitations`, `client.RevokeInvitation`,
`client.Redeem`.

### 7.7 Failure modes

| Response | Cause |
|---|---|
| `400 kind must be service or agent` | an invitation was asked to mint a person |
| `400 name_prefix must be a lowercase slug…` | prefix outside `[a-z0-9][a-z0-9_.-]{0,31}` |
| `400 username must be a lowercase slug beginning with <prefix>-` | a host proposed a name outside the invitation's prefix (no squatting) |
| `401 proof must be base64url ed25519(sha256(token) \|\| public_key)…` | missing, malformed, another key's, or another token's proof — **no use spent** |
| `401 invalid, expired, revoked, or spent invitation` | all four look alike on purpose; includes the loser of a race for the last use, and a token destroyed by five wrong passphrases |
| `401 {"code":"passphrase_required"}` | the token was minted with a passphrase and none was presented — **not counted**, token untouched; ask and retry |
| `401 {"code":"passphrase_invalid"}` | wrong passphrase — counted, token **not** spent; the fifth destroys it |
| `400 give a passphrase or ask for a generated one, not both` | `passphrase` and `generate_passphrase` together at mint |
| `403 caps may only narrow what the invitation grants` | widening at redemption — **no use spent** |
| `403 cannot mint the <cap> capability` | the minting admin's own credential does not hold it |
| `404 unknown invitation` | revoking one that is already revoked, or one in another tenant |
| `409 …already exists` | a proposed username is taken, or this exact public key is already registered |

## 8. Where it lives

- Server: `cluster/pkg/api/identity.go` — `handleEnrollTokens` (mint +
  `enroll_url`), `handleEnroll` (burn + register, or dispatch on the `in_`
  prefix), `publicBase`, `enrollmentTTL`, `supportedAlgs`;
  `cluster/pkg/api/invitations.go` — `handleInvitations`,
  `handleInvitationDelete`, `redeemInvitation`, `verifyInvitationProof`,
  `sponsorAccess`, `resolvePassphrase`, `checkTokenPassphrase`,
  `protectedURL`; `cluster/pkg/auth/passphrase.go` (argon2id verifier,
  `GeneratePassphrase`, `MaxPassphraseAttempts`) and its word list;
  `PUBLIC_URL` in the directory chart.
- Store: `cluster/pkg/postgres/identity.go` — `CreateEnrollmentToken`,
  `ConsumeEnrollmentToken`; `cluster/pkg/postgres/invitations.go` —
  `CreateInvitation`, `InvitationByTokenHash`, `RedeemInvitation`,
  `RevokeInvitation`, `SponsorOf`, `RetireExpiredIdentities`,
  `FailInvitation`, `EnrollmentTokenGate`, `FailEnrollmentToken`; tables in
  `schema.sql` (`statefs_invitation`, `statefs_membership.sponsor_id`,
  `statefs_identity.invited_by | labels | idle_secs | expires_at`, and
  `passphrase_hash` + `failed_attempts` on both token tables).
- Client: `statefs login <url>` (`cli/internal/verbs/context.go` —
  `loginEnroll` and `loginInvitation`; `keygen`/`enroll` in
  `cli/internal/verbs/`), `pkg/identityfile` (incl.
  `InvitationProofMessage`), `pkg/contexts`,
  `clients/python/statefs_client/{__main__,credentials}.py`
  (`IdentityFile.invitation_proof`, `Client.redeem`), `client.Redemption` /
  `client.Redeem` / `client.MintInvitation` /
  `client.ErrPassphraseRequired`; console mint dialog in
  `user-ui/src/App.jsx` (`useEnrollment`, `EnrollmentInline`).
- Proof: `cluster/pkg/api/identity_test.go`,
  `cluster/pkg/api/invitations_test.go`,
  `cluster/pkg/api/permissions_matrix_test.go`.

## 9. Applications — the same enrollment, on a cluster seat

*Status: as built 2026-09-13 (RFC-0019). Additive.*

An **application** (a platform that provisions tenants)
enrolls exactly as a service does; what differs is the seat and the words.
An operator seats it in the reserved `_cluster` tenant
(`POST /api/v1/tenant/members?tenant=_cluster {username, kind: "application"}`),
mints its enrollment URL (`POST /api/v1/tenant/enroll-tokens?tenant=_cluster`)
with **scopes** in place of capabilities (`tenant.create`, `tenant.read`,
`member.create`, `enroll.mint`; empty means all four; the tenant-plane words
are refused), and hands the URL over once. The application runs
`statefs login <url> --username <application>` (or `statefs keygen` and
`statefs enroll <url>`), then exchanges a
signed assertion with `tenant: "_cluster"` for an **operator token** whose
capabilities are its scopes. Its keys are ordinary `public_key`
authenticators ("application keys"), several may be live for a rotation, and
the console's `applications` tab does all of the above. Design, invariants,
and the exact route rules: [RFC-0019](../rfcs/cluster/RFC-0019-applications-and-application-keys.md)
and [PERMISSIONS §5.3](PERMISSIONS.md#53-applications-2026-09-13-rfc-0019-additive).

**Built 2026-09-13** ([RFC-0019 §15](../rfcs/cluster/RFC-0019-applications-and-application-keys.md), D-A8): the same seat also manages the credentials of the agents it seated, without the operator — `GET`/`POST`/`DELETE /api/v1/tenant/authenticators?tenant=<t>` (list a key with its fingerprint and last use, register a public key the agent generated, revoke one), `DELETE /api/v1/tenant/members/{name}?tenant=<t>` (un-seat it, which also deletes the credentials minted for it in `<t>`), and `GET`/`POST`/`DELETE /api/v1/tenant/grants?tenant=<t>`. Enrollment itself is unchanged: an `en_` token and the enrollment URL remain the path for an agent that generates its own keypair, and the new POST is for the case where the application already holds the public half. Every target still passes D-A6.

**Built 2026-09-13** (D-A9): the same seat also manages its own **browser origin list** — `GET`/`PUT /api/v1/cluster/applications/origins`, at most 8 plain `scheme://host[:port]` origins, `https` unless the host is `localhost`/`127.0.0.1`, stored lower-cased on the application's own identity row, no scope spent. This is what lets a browser at the application's own portal read and write a member directly: the directory hands every member the union of every live application's list on the settings pull, and a member narrows a ticket-bearing request further, to the list of the application that created the ticket's tenant. The operator may read or set any application's list with `?username=<application>`; an application may name only itself.
