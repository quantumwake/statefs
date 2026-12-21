# RFC-0034 — Keys for people who sign in through an identity provider

- **Decision:** Draft 2026-12-05. Built, and released in v0.7.1 (2026-12-07).
  - **Ruled by the owner (2026-12-05):** Q1 (a 7-day default window), Q2 (both kinds of credential, each with a hard expiry), Q3 (the hard expiry bounds a rollback; the rollback step stays), Q5 (a non-admin may mint for their own seat). See §12.
  - **Open:** Q4 (organizations a provider mapping created), Q6 (the same caps for every key).
  - **Security review:** pending.
- **Build:** 🔶 option B with the rulings is built behind the existing gate on branch `fix/idp-session-credentials`, not merged
- **Series:** cluster
- **Parent:** [RFC-0011](RFC-0011-identity-model.md) (identities, memberships, authenticators)
- **Depends on:** RFC-0031 phase 2, sponsored agents (`cluster/pkg/api/sponsors.go`; RFC-0031 is not published); the second security review, item 1 (`refuseIdentityProviderSession`)
- **Related:** [ENROLLMENT.md](../../cluster/ENROLLMENT.md), [PERMISSIONS.md](../../cluster/PERMISSIONS.md), [Developer FAQ](../../developers/FAQ.md#why-is-a-key-refused-when-i-signed-in-through-my-identity-provider)

## Summary

A person who signs in through an identity provider cannot register a public key or create an API key today: the directory refuses every durable credential from such a session (403 `identity_provider_session`). This RFC proposes **sponsored credentials**: such a session may mint an API key or register a public key for its own seat, or (as an organization admin) for an agent it sponsors, and the credential works only while the minting seat keeps signing in through the provider. It reuses the RFC-0031 phase 2 sponsor rule, its window (`sponsor_max_idle`, now 7 days by default) and its store. Each such credential also has a hard expiry: 90 days at most for an API key and 365 days at most for a public key, by default. The cost: one column, two issuer settings, and a credential that can outlive the provider's vouching by up to the window.

## 1. Context

**The problem.** On 2026-12-06 at 03:22 UTC, `POST /api/v1/tenant/authenticators` answered 403 with a 271-byte body on the production home portal. The caller was an organization admin (caps `read,write,own,manage`) whose acting token came from a WorkOS id_token. The body is the `identity_provider_session` refusal: its JSON (`{"code":"identity_provider_session","error":"this session comes from …"}` plus a newline) is exactly 271 bytes. The other 403s on that route have other sizes: `identity_provider_only` is 252 bytes, the SR-41 tenant-edge refusal is 116, and the caps refusals are 77 to 80. On production every person signs in through WorkOS, so nobody can register a key from the portal.

**As found in code (OSS `main` at `d7edf1a`, the same lines as v0.7.0).**

- `cluster/pkg/api/identity.go:1907` `handleAuthenticators`: the first gate of the POST branch is `refuseIdentityProviderSession` (`identity.go:1962` at v0.7.0).
- `cluster/pkg/api/idtoken.go:638` `refuseIdentityProviderSession`: 403 `identity_provider_session` whenever `a.Via == auth.ViaIDToken`, for an API key, a public key, an enrollment token, an invitation, a password and a member created with a password.
- `cluster/pkg/api/idtoken.go:655` `refuseDurableCredential`: 403 `identity_provider_only` when the TARGET identity holds only `jwt_claims` bindings. A person who signs in only through the provider is such an identity, so even the operator cannot issue that person a key.
- The tenant comes from the acting token, not from the URL: `tenantActorCap` builds the actor from the token's claims (`identity.go:357`), and the portal calls `/api/v1/tenant/authenticators` with no tenant in the path (`user-ui/src/api.js:296`). The portal's URL slug (`/o/<slug>/…`) is client routing only. A slug in the URL that differs from the token's tenant cannot cause this 403.
- `cluster/pkg/api/sponsors.go` (RFC-0031 phase 2) already opens one door: an account's admin in a self-service organization may mint agent enrollment (an enrollment token or an agent invitation, PKI only). The enrolled seat is sponsored by the admin's seat and answers 403 `sponsor_inactive` while the admin has not signed in within the issuer's `sponsor_max_idle` (default 720h in v0.7.0; this change makes it 168h, Q1).

**Already decided.**

- Second security review, item 1: a session the provider vouches for must not hand out a credential that keeps namespaces reachable after the provider stops issuing tokens.
- RFC-0031 phase 2 (owner, 2026-11-30): a sponsor window is an acceptable form of "stops when the provider stops", for agents.

**Vocabulary.**

- **Sponsored credential** — an API key or public key minted from an identity-provider session. It names the minting seat (its sponsor seat) and works only while that seat is live and its identity keeps signing in through a trusted provider.

## 2. Goals and non-goals

**Goals**

- A person signed in through the provider registers a public key for their own seat (a), from the portal and from the API.
- An organization admin signed in through the provider mints an API key or registers a public key for an agent or service seat they sponsor (b).
- No credential minted this way works after the sponsor's vouching ends for longer than the issuer's window plus one acting-token lifetime (15 minutes).
- Every refusal that holds today for invitations, passwords and members with passwords still holds.

**Non-goals**

- Applications (RFC-0019). An application's seat is in `_cluster`, and an organization session never reaches it.
- Mapped tenants and operator tenants. A seat that a provider mapping creates, or one in a tenant the operator made, keeps today's refusal (as in RFC-0031 phase 2). See Q4.
- A provider-side revocation signal (SCIM, webhooks). The directory learns that vouching ended only by the absence of sign-ins, or by a removal in the directory.

## 3. Options considered

### Option A — keep the wall; explain it

Change nothing in the directory. The portal explains the refusal and points to the supported path: tools sign in through the provider (`statefs login --directory`, `parley … --auth oidc`), and agents enroll through an enrollment URL or an agent invitation.

- **For:** no new trust. The second review's property holds exactly.
- **Against:** a person still has no key for a headless job. An admin still cannot give an agent an API key.
- **Cost:** portal copy only. This part is built anyway (§10, step 3), whatever the ruling.

### Option B — sponsored credentials (recommended)

Extend the RFC-0031 phase 2 sponsor rule from agent seats to credentials. The mint stores the minting seat on the credential. The exchange and the ticket route check that seat on every use: it is live, its identity holds an enabled provider binding, and its last sign-in is inside the issuer's `sponsor_max_idle`. A credential for an agent also makes the agent's seat sponsored, exactly as a sponsored enrollment does.

- **For:** the same rule, window and store as phase 2, so one idea to review, not two. A sign-in brings an idle credential back; nothing needs re-issuing. Removal of the seat ends it at once.
- **Against:** the credential outlives the vouching by up to the window (7 days by default after Q1). A build that ignores the rule (a rollback) would not enforce it; the hard expiry from Q2 bounds that case.
- **Cost:** one column (`statefs_authenticator.sponsor_id`), two store methods, one gate at two call sites.

### Option C — short expiry, renewed from a provider session

Every credential minted from a provider session gets a short `expires_at` (for example 7 days). A fresh provider session renews it (extends `expires_at`; an API key gets a new secret).

- **For:** the bound holds even if a later build ignores the new rules (a rollback): the expiry is enforced by every build.
- **Against:** renewal is a new flow in every client. A renewed API key is a new secret, so every pipeline must be redeployed each period. A missed renewal breaks a job even while the person still signs in every day.
- **Cost:** a renewal route, client support in the CLI, the SDKs and parley, and portal UX.

### Option D — a key that works only while a fresh sign-in exists

The key exchanges only while the person's last provider sign-in is younger than a short window (the id_token's `max_age`, 12 hours in production).

- **For:** the tightest bound of the four.
- **Against:** a headless job stops overnight. In practice this is a second sign-in factor, not a key.
- **Cost:** none beyond B: **this is B with `sponsor_max_idle` set to the short window.** The owner can choose D per issuer without code.

### Option E — lift the gate for one's own key — rejected

Accept any public key from a provider session for its own seat, unbound. This reopens the second review's item 1 directly: the key keeps working after the provider stops vouching.

### Comparison

| | A keep the wall | B sponsored | C short expiry | D fresh sign-in |
|---|---|---|---|---|
| Access after vouching ends (worst case) | the id_token's life + 15 min | window + 15 min, never past the hard expiry | expiry period | `max_age` + 15 min |
| A headless job keeps working | no key at all | yes, while the person signs in within the window | until the next renewal | no, not overnight |
| Removing the seat ends it | n/a | at once | at once (rows deleted) | at once |
| Rollback to an older build | n/a | bounded by the hard expiry (Q2, Q3; §8) | bounded by its expiry | as B |
| Build cost | portal copy | one column, one gate | a renewal flow in every client | as B |

### Prior art

- **GitHub fine-grained personal access tokens under SAML SSO:** an organization authorizes a token for SSO, and the token stops working for that organization when the user's SSO session or identity link ends. B is the same idea: the credential stands on the person's provider link.
- **Short-lived certificates from an identity provider (for example SSH certificates issued after an SSO sign-in):** this is C and D. They suit interactive work and fit poorly with long-running jobs.

## 4. Recommendation

Option B, with the window from the issuer's `sponsor_max_idle`, and (after the owner's Q2 ruling) Option C's hard expiry on top, with no renewal flow: a credential that expires is minted again. Option A's portal explanation ships in every case.

**Scope.** The window and the hard expiry apply to sponsored credentials only. A key that an operator or a password session mints keeps today's rules (no expiry unless asked, no cap). Q6 asks whether the caps should apply to every key.

**Sign-ins are unchanged.** An acting token from an id_token still expires with the id_token, and the person renews it through the normal sign-in flow. Nothing in this RFC changes how an id_token session starts, lasts or ends.

## 5. Rationale

The second review's property is "no credential outlives the provider's vouching". The directory cannot observe vouching directly; it observes sign-ins. Every option is therefore a window on sign-ins, and the options differ only in where the window is enforced: at each use (B, D) or by an expiry (C). Enforcement at each use is stronger while the build that enforces it runs, needs no client change, and lets a sign-in restore access without new secrets. RFC-0031 phase 2 already accepted this shape for agents and built the store for it, so B adds the smallest new surface to review.

The answer changes if the owner treats a rollback to an older build as a likely event (C's expiry survives one; B's check does not), or if a 30-day window is unacceptable and a separate key window is wanted (Q1).

## 6. Design

### 6.1 Shape — C0 → C3

**C0 — in one picture.** A person signs in through the provider and registers a key. The key works while that person keeps signing in.

```mermaid
flowchart LR
  signin["sign-in through the identity provider"] --> mint["register a key (sponsored by your seat)"]
  mint --> use["the key works"]
  use -->|"no sign-in within the window, or the seat is removed"| stop["the key stops"]
  stop -->|"the next sign-in"| use
```

**C1 — context.** Omits: the query service and the members, which only read tickets.

```mermaid
flowchart TB
  person["person (browser, portal)"] -->|"id_token"| dir["statefs directory"]
  idp["identity provider (WorkOS)"] -->|"issues id_tokens"| person
  host["laptop, job or agent host"] -->|"signed assertion or API key"| dir
  dir --- pg[("directory Postgres")]
```

**C2 — containers.** Omits: the cluster members and the data plane.

```mermaid
flowchart TB
  portal["home portal (user-ui)"] -->|"POST /api/v1/tenant/authenticators"| api["directory API"]
  cli["statefs, parley, SDK"] -->|"POST /auth/token, GET /auth/ticket"| api
  api --> auth["statefs_authenticator (sponsor_id)"]
  api --> mem["statefs_membership (sponsor_id, sponsor_signin)"]
  api --> ident["statefs_identity (last_signin_at)"]
```

**C3 — components (in `cluster/pkg/api`).**

```mermaid
flowchart TB
  route["handleAuthenticators (identity.go)"] --> door["credentialMintSponsor (sponsors.go)"]
  door -->|"ordinary session"| plain["AddAuthenticator"]
  door -->|"id_token, account path, self-service"| target["refuseSponsoredCaps, refuseSponsoredCredentialTarget"]
  target --> sponsoredMint["mintSponsoredCredential, store AddSponsoredAuthenticator"]
  exchange["exchangeCredential (identity.go)"] --> gate["refuseSponsoredCredential (sponsors.go)"]
  ticket["handleTicket (identity.go)"] --> gate
  gate --> state["store SponsorSeatStateOf"]
```

**C4.** The worked sequence (an admin signed in through WorkOS adds a public key, uses it, then stops signing in):

```mermaid
sequenceDiagram
  participant P as Ana (portal, WorkOS sign-in)
  participant D as directory
  participant H as Ana's laptop
  P->>D: POST /api/v1/tenant/authenticators {kind: public_key} (acting token, via=id_token)
  D->>D: credentialMintSponsor: account path, self-service org: sponsored
  D->>D: no manage; the target is Ana's own seat
  D-->>P: 200 {authenticator, sponsor_id = Ana's seat}
  H->>D: POST /auth/token {assertion signed by the key}
  D->>D: refuseSponsoredCredential: same org, seat live, binding enabled, last sign-in inside the window
  D-->>H: 200 acting token (via=sponsored, sponsor_seat)
  H->>D: GET /auth/ticket (re-checks the sponsor seat)
  D-->>H: 200 ticket
  Note over P,D: Ana does not sign in for longer than sponsor_max_idle
  H->>D: POST /auth/token {assertion}
  D-->>H: 403 sponsor_inactive
  P->>D: Ana signs in again (id_token exchange)
  H->>D: POST /auth/token {assertion}
  D-->>H: 200
```

### 6.2 Data and formats

- `statefs_authenticator.sponsor_id UUID REFERENCES statefs_membership(id) ON DELETE CASCADE` (`cluster/pkg/postgres/schema.sql`, end of file). NULL on every credential minted any other way. CASCADE: when the sponsor seat's row is deleted, the credential row goes too. An index covers the non-NULL rows.
- The authenticator record gains `sponsor_id` in its JSON (`postgres.Authenticator.SponsorID`), so the portal and the CLI can show which keys depend on a sign-in.
- A sponsored credential always has `expires_at` (`statefs_authenticator.expires_at`, which already exists).
- The acting token from a sponsored credential carries `"via":"sponsored"`, `"sponsor_seat":"<membership id>"` and `"sponsored_credential":"<authenticator id>"` (`auth.Identity.Via`, `SponsorSeat`, `SponsoredCredential`).
- Two issuer settings in the trust file (`cluster/pkg/auth/oidcconfig.go`), Go durations, each at most 366 days: `sponsored_api_key_max_age` (default 2160h, 90 days) and `sponsored_public_key_max_age` (default 8760h, 365 days). `sponsor_max_idle` now defaults to 168h (7 days).

### 6.3 Ports and contracts (normative)

**Mint, `POST /api/v1/tenant/authenticators`.**

1. A session whose acting token has no `via` MUST behave exactly as before.
2. A session with `via=sponsored` MUST be refused with 403 `identity_provider_session`. It mints no credential of any kind, on any route (`refuseIdentityProviderSession`, `agentMintSponsor`).
3. A session with `via=id_token` MUST be refused with 403 `identity_provider_session` unless all of these hold: the directory has a sponsor store and a trusted issuer; the session came through the ACCOUNT path; its tenant is self-service; it is not the operator (`selfServiceAccountSeat`).
4. Through that door, the requested caps MUST NOT include `manage` (`refuseSponsoredCaps`).
5. The target MUST be the caller's own seat, or a seat `refuseSponsoredTarget` accepts: a live, non-admin agent or service seat, unsponsored with no credentials, or already sponsored by the caller. Naming another member still needs an admin seat with `manage` (`selfOrAdmin`), and SR-41 (`credentialStopsAtTheTenantEdge`) still applies.
6. The credential MUST be written with `sponsor_id` = the caller's seat. For another seat, the same transaction MUST set that seat's `sponsor_id` and `sponsor_signin` (`postgres.AddSponsoredAuthenticator`), or refuse.
7. The target-side rule `identity_provider_only` does not gate a sponsored mint. For every other mint, an identity whose authenticators are only `jwt_claims` bindings and sponsored credentials MUST still be refused (`onlyJWTClaims`), so a sponsored key never opens the door to an ordinary one.

**Exchange, `POST /auth/token`, and ticket, `GET /auth/ticket`.**

8. A sponsored credential MUST NOT be used with `act_as` (400).
9. A sponsored credential MUST act only in its sponsor seat's tenant (401 `invalid credentials` otherwise). The existing self-service family rule (`tenantFamily`, D-A7) already confines a key minted in a self-service tenant; this check is the second wall and also guards the ticket route. *Since 2026-12-20 each credential signs in only to the tenant where it was made ([PERMISSIONS.md §1b](../../cluster/PERMISSIONS.md#1b-a-credential-acts-in-the-tenant-where-it-was-made)), so another tenant gets that rule's answer (400 or 403) first.*
10. It MUST be refused with 403 `sponsor_inactive` when the sponsor seat is gone or retired, when the sponsor's identity holds no enabled `jwt_claims` binding, when that binding's issuer is no longer trusted, or when the sponsor's last sign-in is older than that issuer's `sponsor_max_idle` (`refuseSponsoredCredential`).
11. The ticket route MUST run the same check for a token that carries `sponsor_seat`.

**Hard expiry (owner ruling, Q2).**

12. A sponsored mint MUST set `expires_at`. With no `expires_days` (or 0), the expiry is the cap: the minting seat's issuer's `sponsored_api_key_max_age` for an API key, `sponsored_public_key_max_age` for a public key. A value past the cap MUST be refused with 400 `sponsored_expiry_too_long`, and the message MUST name the cap ("90 days"). A negative value MUST be refused the same way (`sponsoredExpiry`).
13. The exchange MUST refuse an expired sponsored credential (the key lookup already skips an expired key), and the acting token it mints MUST NOT outlive the credential (`sponsoredTTL`).
14. The ticket route MUST refuse, with 403 `credential_ended`, a token whose sponsored credential has expired or was revoked (`refuseEndedCredential`).
15. Keys minted any other way MUST keep their current rules.

**Unchanged.** Invitations, passwords, members created with a password, and enrollment tokens outside phase 2's door: refused to an id_token session as before. An id_token session itself: unchanged; it ends with its id_token and renews through the normal sign-in flow.

### 6.4 State and concurrency

- `last_signin_at` is written at most once a minute per identity (RFC-0031 phase 2). The window is in hours or days, so the gate reads it without a lock.
- The sponsoring of an agent seat and the credential insert are one transaction. A concurrent sponsorship by another admin loses on the conditional update (`sponsor_id IS NULL OR sponsor_id = $sponsor`) and is refused.

## 7. Invariants and failure modes

**Invariants**

- **I-1** A sponsored credential exchanges, and its token gets a ticket, only while its sponsor seat is live, holds an enabled binding of a trusted issuer, and signed in within that issuer's window.
- **I-2** A sponsored credential never carries `manage`.
- **I-3** A session from a sponsored credential mints no credential.
- **I-4** A sponsored credential acts only in its sponsor seat's tenant.
- **I-5** An identity-provider session still mints no invitation (other than phase 2's agent invitations), no password and no member with a password.
- **I-6** Holding a sponsored credential does not make an identity eligible for an ordinary durable credential.
- **I-7** A sponsored credential, and every token and ticket from it, ends at its hard expiry or its revocation, whatever the sponsor does.

**Scenarios**

- **S1 — an admin adds her own key.** Ana, admin of her organization, signed in through WorkOS, registers a public key. The key exchanges in her organization (I-1). Its session reads and writes and cannot mint anything (I-3).
- **S2 — the provider stops vouching.** WorkOS deactivates Ana. She cannot sign in, so `last_signin_at` ages. Past the window the key answers 403 `sponsor_inactive`; a token already minted gets no ticket (I-1). Worst case: the window plus 15 minutes.
- **S3 — the organization removes Ana.** Her seat is retired or deleted. Her keys stop at once: the seat is not live, or the row is gone with the seat (CASCADE). Her agent's seat is retired with her (phase 2).
- **S4 — her provider binding is disabled.** The gate finds no enabled binding and refuses until the next valid id_token re-enables it.
- **S5 — a non-admin names an agent.** Bob (not an admin) asks for a key for Ana's agent: refused by `selfOrAdmin`. He may register a key for his own seat only.
- **S6 — another organization.** Eve, admin of another organization, names Ana or Ana's agent: not a member of Eve's tenant, refused. A key Ana minted in one organization does not exchange into her other organization (I-4).
- **S8 — a rollback.** The directory is rolled back to a build before this change, which ignores `sponsor_id`. Each sponsored credential still stops at its `expires_at` (at most 90 or 365 days by default), which every build enforces. The operator can end them sooner with the SQL in §8.
- **S7 — laundering.** Ana's key session asks for an API key, a password, an enrollment token or an invitation: refused (I-3). The operator asks for an ordinary key for Ana: refused with `identity_provider_only` (I-6).

## 8. Cross-cutting considerations

- **Durability and recovery:** none for data. The gate reads three rows per key exchange (the seat, the identity, the binding) in one query.
- **Replication and consistency:** none; the directory only.
- **Compatibility:** the column is added with `IF NOT EXISTS`. Old tokens carry no `via`/`sponsor_seat` and are unchanged. **Rollback:** a build before this change ignores `sponsor_id`, so a sponsored credential becomes an ordinary credential there, bounded only by its hard expiry (Q2, Q3). To end them at once before such a rollback, an operator deletes them: `DELETE FROM statefs_authenticator WHERE sponsor_id IS NOT NULL` (credentials only; no namespace is touched). The new issuer settings are unknown to an older build's trust-file parser; remove them from the trust file before a rollback.
- **Security and tenancy:** this opens a door in the second review's wall. The door has the same shape and the same window as phase 2, plus the binding check (S4). It applies only to account seats in self-service organizations.
- **Operability:** a refusal is logged as `sponsored credential refused` with the sponsor seat and the reason. A mint logs `sponsored=true`.
- **Performance and resources:** one indexed lookup per key exchange and per ticket for a sponsored token. Nothing on the append path.

## 9. Test plan

- **Oracles** (real Postgres, `TEST_PG_DSN`, `cluster/pkg/api/sponsoredcredentials_test.go`):
  - `TestSponsoredOwnPublicKey` — S1, S7, I-2, I-3, I-6.
  - `TestSponsoredCredentialStopsWhenVouchingEnds` — S2, S3, S4 for her own key and her agent's API key, at the exchange and at the ticket route.
  - `TestSponsoredCredentialPermissions` — S5; another admin's agent, an admin agent, a person, `manage`, passwords, `act_as`.
  - `TestSponsoredCredentialStopsAtTheTenantEdge` — S6, I-4.
  - `TestSponsoredAgentPermissionMatrix` (updated) — the full route-by-session matrix: mapped tenants and operator tenants stay refused.
  - `TestSponsoredCredentialHardExpiry` — no expiry gets the cap (90 and 365 days); past the cap and negative are refused with the cap named; the caps follow the trust file; an operator's key keeps no expiry and no cap.
  - `TestSponsoredCredentialExpiredIsRefused` — an expired key does not exchange; a live token from it gets no ticket (`credential_ended`); a revoked key's token gets none; no acting token outlives the key.
  - `TestOIDCConfigAudiencesAndSponsorIdle`, `TestOIDCConfigRefusals` (cluster/pkg/auth) — the 7-day default, the cap defaults and limits.
- **Mutation check:** removing the exchange gate, the ticket gate, the binding check, the `manage` check, the target check, or the I-6 change each fails at least one oracle. Removing the tenant check (rule 9) or the `via=sponsored` refusal in `agentMintSponsor` fails none, because the family rule and the absence of `manage` already hold those lines; both stay as second walls. For the hard expiry: the cap for a missing expiry, the refusal past the cap, the per-kind cap, the ticket re-check, the expiry in that re-check, and the acting-token lifetime cap each fail an oracle. Removing only the key lookup's expiry check fails none, because the lifetime cap also refuses an expired key at the exchange; removing both fails.
- **Gate:** none (not a phase exit).

## 10. Delivery

1. The directory change (this branch): the column, the store, the door, the gate.
2. The portal: a refused mint shows its reason and the supported path in the dialog (built; independent of the ruling).
3. After a ruling for B: the portal marks sponsored keys ("works while you sign in") using `sponsor_id`.

## 11. Consequences

- A person on a provider-only deployment can run a headless job with their own key, for as long as they keep signing in.
- The security bound for these credentials is the issuer's window, not the id_token's lifetime.
- Two kinds of credential now look alike in the table; only `sponsor_id` tells them apart.

## 12. Open questions

- **Q1 (owner).** Is `sponsor_max_idle` (default 30 days) the right window for keys, or does a key need its own, shorter setting?
  **Verdict (2026-12-05).** Problem: 30 days is a long time for a key to work after the provider stops vouching. Decision: the default `sponsor_max_idle` is 7 days (168h). It stays configurable per issuer. The window is shared with sponsored agents (RFC-0031 phase 2), so their default changes too.
- **Q2 (security reviewer).** RFC-0031 phase 2 allowed agents PKI only. This proposal also allows API keys (bearer secrets) under the same rule. Keep, or narrow to public keys?
  **Verdict (2026-12-05).** Problem: a bearer API key leaks more easily than a key pair, and nothing bounded a sponsored credential's life when the sign-in rule is not enforced. Decision: keep both kinds. Every sponsored credential also has a hard expiry: an API key 90 days at most, a public key 365 days at most. No `expires_days` gets the maximum; a longer value is refused with a message that names the cap. The exchange and the ticket route check the expiry. The caps are per-issuer settings with these defaults (§6.2, rules 12 to 15).
- **Q3 (owner, operations).** Is the rollback step in §8 acceptable, or should sponsored credentials also carry a hard expiry (Option C's guard) so an older build bounds them too?
  **Verdict (2026-12-05).** Problem: a build before this change ignores `sponsor_id`. Decision: the hard expiry from Q2 bounds what such a rollback can expose. The SQL step in §8 stays, to end sponsored credentials at once when needed.
- **Q4 (owner).** Should mapped tenants (a provider mapping, self-hosted) get the same door?
  Open. Recommendation: off by default for organizations a provider mapping created; a per-organization switch later.
- **Q5 (security reviewer).** Non-admin members may register their own sponsored key. Acceptable?
  **Verdict (2026-12-05).** Problem: a non-admin member had no way to get a key for their own work. Decision: yes, a non-admin member may mint a sponsored credential for their own seat. Minting for any other seat still needs an admin seat with `manage`.
- **Q6 (owner).** The caps apply to sponsored credentials only; an operator's or a password session's key keeps no expiry unless asked. Should the same caps apply to every key?
  Open.

## 13. Future work

- A provider-side revocation signal (SCIM or webhooks) to end sponsored credentials at once — revisit when a customer provider offers one.
- Show sponsored credentials and their state in `statefs` and parley.
