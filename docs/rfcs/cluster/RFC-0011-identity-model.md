# RFC-0011 — Accounts & AuthNZ: organizations, users, keys, and the data plane

- **Status:** **ADOPTED v3** (built + shipped v0.4.1, 2026-09-05) —
  §§1-11 are the v1 record. **§12 is the v2 TARGET design, DRAFT under
  review** (evening arc, 2026-09-05): identity×membership, the
  authenticator ladder, acting tokens, names+tags, planes, algorithm
  agility — **ADOPTED and BUILT 2026-09-05** (greenfield, no
  migration): v0.5.0. §12.10 is the v2 as-built record.
- **Finding from the review** (fixed 2026-09-05, v0.3.8): the member
  admin surface (delete/switchover/cordon/durability) did not check a
  token. Fix: `/admin/*` requires the cluster token, and the directory
  fanout sends it. The anonymous data plane is closed by §7's grant
  tickets, built in §11: a member verifies a ticket on append and scan,
  and the group chart sets `requireTickets: true` by default.

## 0. Verified facts (from code, 2026-09-04)

| Question | Answer | Where |
|---|---|---|
| Do query services register with the directory like data nodes? | **No.** Data members register + heartbeat; query pods are resolved by a static URL pattern, invisible to the directory. | `query/cmd` (no register call), `queryroute.Static` |
| Is namespace placement derived at the directory? | **Yes** — first-writer-wins pin at `Resolve`, on create AND on first route. | `api/namespaces.go:221` |
| How does a client authenticate to the MEMBER it writes to? | **It doesn't.** The member data plane has no authentication; the directory checks the bearer, then hands the client a URL the member serves anonymously. | `node/cmd/statefs-member` |

## 1. As built (v1 audit, kept for the record)

Three planes (operator token / service token / bearer), one currency
(claims blob), one rule (`namespace.scope ⊇ scoping-claims`) — and five
structural gaps: free-floating API keys (no user, no created_by), no
organization entity (a claim-value convention), no tenant admin, ownership
buried in the scope blob, all-or-nothing grants. Plus the data-plane gap
above, which v1 missed and the review caught.

## 2. Naming decision — SETTLED 2026-09-05: **tenant**

**Tenant** is the entity, everywhere (claims/code key: `tenant`).
Considered: organization/org (friendlier product word, but introduces a
dual vocabulary), firm (finance-flavored), company (excludes labs,
teams), entity (means nothing). Decisive: the codebase already speaks
tenant end to end (`TENANT_CLAIM`, `query.tenants`, per-tenant query
services, RFC-0008's tenant walls) — one word, already native, and the
entity/boundary split only earns its keep if they ever diverge (one
customer across multiple isolation domains), which is speculative.
Console copy may still DISPLAY "organization" to customers; the model
doesn't care. Default scoping claims for every principal:
**`scopes = [user, tenant]`** — who it is, and whose it is.

## 3. C1 — system context

```mermaid
flowchart LR
    OP["Operator<br/>cluster infra"]
    TA["Tenant admin<br/>manages own tenant"]
    PU["Person user<br/>notebooks · SDK · console"]
    SV["Service identity<br/>pipeline / bot (kind=service)"]
    SFS["statefs<br/>directory · data members · query members"]
    S3[("Object store<br/>sealed Parquet blocks")]
    OP -- "provisions tenants + first admin<br/>(operator token)" --> SFS
    TA -- "users · identities · keys · grants<br/>(own credential)" --> SFS
    PU -- "create · append · scan · query<br/>(api key or login)" --> SFS
    SV -- "append · scan · query<br/>(owned api key)" --> SFS
    SFS -- "seal · tier · fetch" --> S3
```

## 4. C2 — containers, with every auth edge labeled

```mermaid
flowchart TB
    C["Client<br/>SDK · notebook · console"]
    subgraph statefs
        direction LR
        D["Directory<br/>identity store · placement<br/>node registry · TICKET MINT"]
        M["Data member<br/>WAL + blocks<br/>verifies tickets OFFLINE"]
        Q["Query member<br/>DuckDB · P14 access layer"]
        PG[("Postgres<br/>identity · pins · registry")]
        T[("Object store<br/>sealed blocks")]
    end
    C -- "1 · bearer: auth, resolve,<br/>fetch grant ticket" --> D
    C -- "2 · append / scan<br/>ticket + request MAC" --> M
    C -- "3 · SQL (bearer)" --> Q
    D --- PG
    M -- "register / heartbeat<br/>(cluster token)" --> D
    Q -- "introspect + reads<br/>(service token)" --> D
    M -- "seal / tier" --> T
    Q -- "block fetch (read-only)" --> T
    Q -- "manifest · tail · blocks<br/>(feed gRPC)" --> M
```

## 5. C3 — auth components (directory + member)

```mermaid
flowchart LR
    subgraph dir["Directory"]
        direction TB
        IDS["IdentityStore<br/>tenants · users · keys · grants"]
        CH["auth.Chain<br/>APIKey → Login → JWT → Introspect"]
        SC["ScopeAuthorizer<br/>claims → permitted scope"]
        MINT["GrantTicketMinter<br/>bearer + ns + verbs → Ed25519 ticket"]
        REG["NodeRegistry<br/>+ function (data | query)"]
        ADM["TenantAdmin API<br/>self-service, not operator work"]
        CH --> IDS
        MINT --> IDS
        ADM --> IDS
        CH --> SC
    end
    subgraph mem["Data member"]
        direction TB
        VER["TicketVerifier<br/>pubkey verify · HKDF MAC · replay window"]
        AOK["adminOK<br/>/admin/* needs cluster token"]
    end
    MINT -. "public key<br/>(fetched at boot)" .-> VER
    REG -. "registration" .- mem
```

## 6. C4 — code level: schema + the data-plane handshake

```mermaid
erDiagram
    TENANT ||--|{ USER : "has many; >=1 is_admin"
    TENANT ||--o{ NAMESPACE : "always associated; may own exclusively"
    USER ||--o{ NAMESPACE : "may own (within tenant)"
    USER ||--o{ API_KEY : "identity (person or service user)"
    USER ||--o{ API_KEY : "created_by (always a person)"
    API_KEY ||--o{ GRANT : "namespace access"
    NAMESPACE ||--o{ GRANT : "grantable iff key's user/tenant owns it"
    TENANT { uuid id PK  text slug  uuid admin_user_id FK }
    USER { uuid id PK  uuid tenant_id FK  text username  text kind "person|service"  bool is_admin }
    API_KEY { text key_hash PK  uuid user_id FK  uuid created_by FK  uuid tenant_id FK  text label  timestamptz expires_at }
    NAMESPACE { text namespace PK  uuid tenant_id FK "ALWAYS"  uuid owner_user_id FK "nullable"  bool tenant_exclusive  jsonb scope "labels; no longer the ownership truth" }
    GRANT { text key_hash FK  text namespace FK  text access "read|write" }
    NODE_REGISTRATION { text node_id PK  text function "data|query"  text role "primary|replica|-"  text urls  timestamptz last_heartbeat }
```

The write path, after (recommended mechanism O-B+, §7):

```mermaid
sequenceDiagram
    participant C as Client (api key kX of user U, tenant T0)
    participant D as Directory
    participant M as Member (leader)
    C->>D: POST /namespaces {scope} (bearer kX)
    D->>D: authn → U,O · placement pin · ns.tenant_id=O, owner=U
    C->>D: GET /auth/ticket?ns=NS&verbs=append (bearer kX)
    D->>D: grants check: kX may append NS? (owner/tenant/GRANT row)
    D-->>C: ticket T = sign_Ed25519{key:kX, ns:NS, verbs, tenant:T0, exp:+5m}
    C->>M: POST /api/v1/state/NS  [T + MAC=HMAC(HKDF(T.sig), method|path|bodyhash|ts)]
    M->>M: verify T (public key, offline) · re-derive MAC key · replay window
    M-->>C: 200 {positions}
    Note over C,M: ticket cached until exp — ONE directory round-trip per ns per TTL
```

## 6a. Consoles & administration tiers (2026-09-05)

Three SURFACES, two apps, three credential kinds — the delegation chain
is operator → tenant (+ first admin) → users/identities:

```mermaid
flowchart TD
    subgraph OpConsole["OPERATOR console (console.<domain>) — separate app"]
      OP["Operator credential — DIFFERENTLY managed:<br/>v1 = the htaccess pattern (ingress basic-auth + cluster token),<br/>a real operator IAM is a recorded future"]
    end
    subgraph TenantApp["TENANT + USER console (home.<domain>) — ONE app, role-gated"]
      TA["Tenant admin — credential GRANTED by the operator<br/>manages own tenant's users, service identities, keys, grants"]
      TU["Tenant user — credential granted by admin (or operator)<br/>namespaces, SQL, own keys"]
    end
    OP -->|"provisions TENANTS + first admin;<br/>can manage any tenant's users"| TA
    TA -->|"creates users & service identities,<br/>issues keys, grants"| TU
    OP -.->|"retains direct user management<br/>(no impersonation dance)"| TU
```

- **Operator plane**: manages tenants AND users-for-tenants. Credential
  lifecycle is deliberately separate from tenant identities — v1 keeps
  the shipped htaccess pattern (htpasswd at the ingress and a
  password-reset script, cluster token behind nginx).
- **Tenant console = user console**: one app; `is_admin` unlocks the
  tenant-management sections. Both log in with their OWN credentials
  (rows in `USER`) — never the operator credential.
- **Settled** (supersedes v1's open question): the operator keeps
  DIRECT management power over tenant internals — no impersonation
  requirement. Audit columns (`created_by`, and an actor on mutations)
  are how accountability is kept instead.
- Today's admin console (auth tab manages users/keys globally, operator
  plane) evolves into the operator console: tenant CRUD + first-admin
  provisioning; per-tenant day-to-day management moves into home.

## 7. Data-plane authentication — the options, traced

| | O-A introspect+cache | **O-B+ signed tickets + HKDF MAC (recommended)** | O-C pure HKDF keys | O-D mTLS |
|---|---|---|---|---|
| Per-request member work | cache hit or directory RPC | Ed25519 verify (~50µs) + HMAC | HMAC only (fastest) | TLS client cert |
| Directory on hot path | yes (cache-miss) | no (mint per ns per TTL) | no (derive at key issue) | no |
| Member holds | nothing | **public key only** | K_root (or per-member derived) | CA cert |
| Member compromise mints | nothing | **nothing** | every key (unless per-member K_m, which breaks failover re-targeting) | nothing |
| AuthZ granularity | full (live grants) | full (grants checked at mint; verbs in ticket) | grants ARE the derived keys (capability); revocation = epoch bump only | identity only; authz still needed |
| Payload binding / replay | none | **HMAC over method,path,body-hash,ts + window** | same | TLS-bound |
| Client complexity | none | fetch+cache ticket, compute MAC | store derived keys per ns | cert management (notebooks: painful) |

**Recommendation — O-B+**: the ticket is the capability (authorization,
short TTL, offline verify, member compromise mints nothing), and the
HKDF idea from O-C provides the request binding: both sides derive the
MAC key from the ticket's signature (`HKDF(T.sig)`) — no extra secret
distribution, replay-bounded, body-integrity-bound. O-C is recorded as
the fallback if Ed25519 cost ever matters (it won't at these rates); its
capability-by-derivation idea is preserved INSIDE O-B+ as the MAC layer.

## 8. Node registry — every function registers

Registration gains `function` (`data` | `query`); query members register
and heartbeat exactly like data members (they already hold the service
token). What this buys: the console sees the query tier (health, cache
stats via heartbeat), `QueryPlacement` (P14 port) can ride the directory
instead of a static URL pattern, and ticket public keys / key epochs are
delivered in the registration ack — no new distribution channel.

## 9. Migration (no big bang; extends v1 §3)

1. `tenants` backfilled from distinct tenant-claim values (interim:
   existing `firm` values); users/keys gain `tenant_id`; unmatched → operator
   review.
2. Existing keys attach to a per-tenant `service:legacy` user
   (`created_by` = the tenant admin at adoption); new keys REQUIRE a user.
3. `namespace.tenant_id` backfilled from scope claims (bearer-created
   namespaces already carry them); `owner_user_id` NULL = tenant-wide.
4. Claims stay the wire currency (a projection of identity rows); JWT,
   introspect, and the P12 scope rule are untouched.
5. Data-plane tickets roll out member-by-member behind an env flag:
   verify-if-present → require (per namespace? per cluster) once every
   SDK in the field sends tickets. `statefs-client` grows the
   ticket/MAC transport transparently (no notebook-visible change).

## 10. Decisions — ALL SETTLED (2026-09-05)

1. **Naming**: **tenant**, claim key `tenant` everywhere (query service
   default flipped from `firm`).
2. **Mechanism**: **O-B+** — Ed25519 grant tickets + HKDF(ticket.sig)
   request MACs; a per-request NONCE joined the MAC canon during build
   (two identical scan pages in one second must not collide in the
   replay cache).
3. **Grant verbs**: `read|write` (write covers read at mint; `admin`
   verbs stay owner/tenant-admin-only on the control plane).
4. **Ownership default**: **creator-owned** (`owner_user_id` = creator;
   NULL = tenant-wide). The separate `tenant_exclusive` flag was dropped
   as redundant — owner NULLness encodes it.
5. **Service users as admins**: NO — service identities have no login
   and can never be admins (API-refused).
6. **Ticket TTL 5m**, skew/freshness window **±30s**.

Plus, settled earlier: console/administration tiers +
operator-retains-direct-management (§6a); **no migration** — greenfield
schema, pre-prod (supersedes §9, which is kept for the record).

## 11. As built (2026-09-05, same day)

- **Schema** (`cluster/pkg/postgres/schema.sql`): `statefs_tenant` /
  `statefs_user` (person|service, is_admin, created_by, nullable
  password_hash) / `statefs_identity_key` (user-owned, ON DELETE
  CASCADE) / `statefs_grant` (per-key read|write) / `statefs_vault_key`
  (sealed bytes only); pins gain `tenant_id` + `owner_user_id`. Old
  `statefs_auth_user`/`statefs_api_key` DROPPED.
- **Vault ports**: `pkg/ticket.Signer` — KMS-shaped,
  sign-only, the private key never leaves the implementation — and
  `cluster/pkg/vault.Sealer` — the SERVICE'S OWN key (SPIFFE-ish service
  identity is the recorded future; v1 derives an AES-256-GCM KEK from
  ONE deployment secret via HKDF). Signing keys live SEALED in the
  directory's database, self-provisioned on first boot, multi-replica
  convergent; a wrong/rotated KEK fails the unseal LOUDLY (no silent
  re-mint). Credential VERIFIERS stay one-way (bcrypt passwords,
  SHA-256 key lookups) — nothing reversible at rest; the Sealer wraps
  only material that must come back out.
- **Claims are a projection** of identity rows; SCOPING claims ride
  `claims.scope` (= the tenant wall, `{tenant: slug}`) so user-level
  ownership never leaks into search containment. Listings stay
  tenant-wide; OWNERSHIP is enforced at mint/manage time (peer 403).
- **Surfaces**: operator `POST/GET/DELETE /api/v1/cluster/tenants`
  (tenant + first admin, atomic unwind); tenant plane
  `/api/v1/tenant/{users,keys,grants}` (+ per-user password reset;
  admins manage everyone, users self-serve their own keys); mint
  `GET /auth/ticket?ns=&verbs=`; verify key `GET /auth/ticket/pubkey`.
- **Distribution deviation from §8**: members fetch the verify key from
  the directory AT BOOT (404 = open dev data plane; transient failure =
  fail closed) — registration-ack delivery still lands with query-member
  registration (§8's function column is not built).
- **SDKs**: Go (`client.Bearer`, transparent per-namespace ticket cache,
  one 401 refresh) and Python 0.2.0 (`statefs_client/tickets.py`,
  stdlib-only, byte-parity with Go verified).
- **Deploy**: helm `vault.secret` → `CLUSTER_VAULT_SECRET`; deploy.sh
  self-provisions `vaultSecret` in `statefs-secrets` on first run.
  An identity smoke test (not in this repository) is the post-deploy
  oracle suite.
- **Deferred to the console pass**: admin-console auth tab (its old
  endpoints are gone — it becomes the operator tenant console, §6a),
  user-console tenant-admin sections, NODE_REGISTRATION.function.

## 12. v2 TARGET design — ADOPTED 2026-09-05 (all eight §12.9 decisions as recommended)

What we are creating (the thesis): ONE identity
model for everything that CONNECTS to statefs — persons, service
identities, and derivative products — where a service identity is an
identity like a person's and only its kind differs; where
an identity can belong to many tenants; where no client holds a static
long-lived request credential; and where nothing pigeonholes us —
authenticators, algorithms, and custody are all swappable ports or
tagged fields. The statefs CORE's own service-to-service plane stays on
cluster keys (behind a new port), deliberately outside this model.

### 12.1 The entity model

```mermaid
erDiagram
    IDENTITY ||--|{ AUTHENTICATOR : "N ways to prove ONE identity"
    IDENTITY ||--o{ MEMBERSHIP : "belongs to N tenants"
    TENANT ||--o{ MEMBERSHIP : ""
    MEMBERSHIP ||--o{ GRANT : "per-namespace access"
    NAMESPACE ||--o{ GRANT : ""
    TENANT ||--o{ NAMESPACE : "always associated"
    MEMBERSHIP ||--o{ NAMESPACE : "may own (NULL owner = tenant-wide)"
    IDENTITY ||--o{ ENROLLMENT_TOKEN : "fleet bootstrap (single-use)"
    IDENTITY { uuid id PK  text username UK  text kind "person|service|agent"  uuid created_by FK }
    AUTHENTICATOR { uuid id PK  uuid identity_id FK  text kind "password|api_key|public_key"  text alg "e.g. ed25519 (7e: agile)"  text material "bcrypt hash | sha256 hash | raw pubkey"  text label "per machine"  timestamptz expires_at }
    MEMBERSHIP { uuid id PK  uuid identity_id FK  uuid tenant_id FK  bool is_admin "persons only (v1 decision stands)" }
    GRANT { uuid membership_id FK  text namespace FK  text access "read|write" }
    NAMESPACE { text namespace PK "immutable UUID handle"  uuid tenant_id FK  uuid owner_membership_id FK "nullable"  text display_name "searchable, unique per tenant"  jsonb scope "search blob; tags:[] reserved key" }
    ENROLLMENT_TOKEN { text token_hash PK  uuid identity_id FK  timestamptz expires_at  timestamptz used_at "single-use" }
```

What moved, and why:

- **kind lives on IDENTITY** — person and service are the same thing
  with one flag; both join N tenants via MEMBERSHIP rows.
- **AUTHENTICATOR is its own table** — one identity has N
  authenticators, and any one of them proves it equally.
  Password (persons), api keys, registered public keys — plural per
  identity, labeled per machine, individually revocable, each tagged
  with `alg` (§12.6). API keys stop being principals; they are one row
  here.
- **GRANT moves key → MEMBERSHIP** — rotate a key without re-granting;
  revoke a membership and every credential loses that tenant at once.
- **Ownership is a membership** (`owner_membership_id`) — per-tenant by
  construction; cross-tenant ownership stays impossible.
- **NAMESPACE gains `display_name`** (searchable, console-visible; the
  UUID stays the handle) — tags already work via scope `@>` containment
  (arrays match element-wise); `tags: []` becomes a reserved
  convention with console chips.

### 12.2 The credential ladder

Every rung is shorter-lived and narrower than the one above it; the
durable rung ideally never crosses the wire.

```mermaid
flowchart LR
    subgraph durable["DURABLE authenticators (never / rarely transmitted)"]
      PW["password<br/>(persons; console login)"]
      AK["api key<br/>(transits at exchange only)"]
      PK["registered keypair<br/>(private key NEVER transmitted)"]
    end
    XT{{"/auth/token<br/>credential exchange"}}
    AT["ACTING TOKEN<br/>~15m · ONE (identity, tenant)<br/>the only ordinary request credential"]
    GT["GRANT TICKET<br/>5m · one namespace · verbs<br/>data plane only (O-B+, shipped)"]
    PW --> XT
    AK --> XT
    PK -- "signed assertion<br/>(ts + audience)" --> XT
    XT --> AT --> GT
```

- **No refresh tokens**: re-exchange IS the refresh when the
  authenticator is cheap to present — one less credential class to
  store, leak, and revoke. Expiry → SDK re-exchanges invisibly (the
  ticket cache pattern, one layer up).
- **The acting invariant survives untouched**: every acting token and
  ticket is exactly ONE (identity, tenant). Multi-tenancy appears only
  at exchange: `/auth/token?tenant=` picks the membership (defaulted
  when there is exactly one; console gets a tenant switcher). Nothing
  downstream — scope projection, mint, member verify, query capability
  flow — changes shape.
- Revocation honesty: a revoked authenticator's live acting tokens age
  out within one TTL (~15m); tickets bound the data plane at 5m.
  Deleting the membership kills future exchanges immediately.

### 12.3 The flows

Steady state (any authenticator, same path after the first arrow):

```mermaid
sequenceDiagram
    participant C as Client (SDK / notebook / derivative)
    participant D as Directory
    participant M as Member
    Note over C: credential resolution ladder (12.4):<br/>explicit arg → env → ~/.statefs/identity
    C->>D: POST /auth/token {api_key | user:pass | signed assertion} (+ tenant?)
    D->>D: authenticator → IDENTITY → MEMBERSHIP(tenant) → claims
    D-->>C: acting token (~15m, per-tenant)
    C->>D: GET /auth/ticket?ns=NS&verbs=… (Bearer: acting token)
    D->>D: ownership/grant check on the MEMBERSHIP
    D-->>C: grant ticket (5m, alg-tagged)
    C->>M: append/scan [ticket + HKDF request MAC]
    M->>M: offline verify (pubkey only) · replay window
    M-->>C: 200
    Note over C,M: ticket expiry → re-mint · token expiry → re-exchange<br/>NO refresh tokens anywhere
```

Fleet bootstrap (enrollment token — how a service registers its own
key with no human ferrying secrets):

```mermaid
sequenceDiagram
    participant A as Tenant admin (console)
    participant S as Service host
    participant D as Directory
    A->>D: mint ENROLLMENT TOKEN (bound to identity, short TTL, single-use)
    A-->>S: deliver token out of band (env var, secret store)
    S->>S: statefs keygen — private key BORN HERE, never leaves
    S->>D: POST /auth/enroll {token, public_key, alg, label}
    D->>D: single-use check → AUTHENTICATOR row registered
    D-->>S: registered {fingerprint}
    S->>D: POST /auth/token {signed assertion} → acting token …
```

### 12.4 Consoles & client mechanics (who registers what)

The console registers PUBLIC material only (GitHub-SSH-keys model):

| Actor | Bootstrap | Then |
|---|---|---|
| Person | password (granted per §6a) → console login | pastes `statefs keygen` pubkey on own settings page; issues own api keys |
| Tenant admin | same | additionally attaches pubkeys / issues keys / mints enrollment tokens for ANY identity in the tenant |
| Service identity | none (no login) | admin-pasted pubkey, admin-issued api key, or enrollment token (12.3) |
| Operator | htaccess pattern + cluster token (§6a, unchanged) | direct paste/revoke on any identity |

SDK credential resolution (both SDKs, boto3-style precedence):
(1) explicit `Client(api_key=)` / `Client(key_file=)` / `login(u, p)`;
(2) env `STATEFS_API_KEY` | `STATEFS_KEY_FILE` | `STATEFS_PRIVATE_KEY`
(inline, CI); (3) `~/.statefs/identity` — so `Client()` just works on a
provisioned machine. Python note: Ed25519 SIGNING has no stdlib —
keypair auth ships as the `statefs-client[keypair]` extra;
password/api-key flows stay stdlib-only. The dependency line matches
the population line (notebooks → password/key; fleets → keypairs). Go
stdlib has ed25519 — no split.

### 12.5 Two planes (the taxonomy, corrected in review)

```mermaid
flowchart TB
    subgraph core["CLUSTER PLANE — statefs core service-to-service"]
        direction LR
        P["primary"] <--> R["replicas"]
        DIR["directory"] <--> P
        Q["query members"] <--> DIR
    end
    CK["CLUSTER KEYS via ClusterCredential PORT<br/>attach + verify halves · static token = v1 impl<br/>rotating / epoch mechanism = later impl"]
    subgraph edge["PRODUCERS / CONSUMERS — everything that CONNECTS"]
        direction LR
        NB["notebooks · persons"]
        FL["service fleets · pipelines"]
        DP["derivative products"]
    end
    IM["IDENTITY model (12.1) + credential ladder (12.2)<br/>mTLS later = one more AUTHENTICATOR kind"]
    CK -.- core
    NB --> IM
    FL --> IM
    DP --> IM
    IM ==> DIR
```

- Cluster plane: today the cluster key is a static VALUE compared
  inline at every gate (`authorizeCluster`, member `adminOK`, fanouts,
  directory client). The **ClusterCredential port** makes rotation an
  implementation swap. No PKI urgency: in-cluster + netpol'd.
- Producers/consumers: mTLS, when a derivative product warrants it, is
  the registered keypair moving down into the channel layer — a third
  authenticator kind, verified against the same AUTHENTICATOR rows.

### 12.6 Algorithm agility & post-quantum posture

Decision: **agility now, not a PQ algorithm now.** `alg` is an explicit
versioned field everywhere a key or signature lives (AUTHENTICATOR
rows, ticket payloads, assertions, vault key records, `/auth/ticket/
pubkey`); Ed25519 is the v1 default; swapping becomes a rollout, not a
wire break. Threat split by LIFETIME: harvest-now/forge-later does not
apply to short-lived signatures (an expired ticket cannot be
retro-forged) → tickets/tokens are low-urgency; symmetric layers
(Sealer AES-256-GCM, HKDF MACs) are Grover-comfortable; the PQ-relevant
anchors are the LONG-LIVED keys (registered client pubkeys, future CA
root) where ML-DSA/FIPS-204 — or hybrid Ed25519+ML-DSA double-signing
for a CA — lands first as library support matures. Costs noted:
ML-DSA-44 signatures ≈2.4KB vs Ed25519's 64B (≈40× ticket-header
growth); SLH-DSA is the conservative fallback; Falcon if size ever
dominates.

### 12.7 Custody: the standalone vault (chassis surveyed)

An existing internal secrets service was surveyed (2026-09-05) as the
chassis. Fit: copy-adapt it into
a standalone `statefs-vault` that re-backs the existing `Sealer`/
`KeyStore` ports (callers unchanged — that is why they are ports) and
later grows the CA for certificate authenticators. Not a dependency on
that service (library-first rule).

### 12.8 Delta v1 (as built, §11) → v2 (this target)

| | v1 as built | v2 target |
|---|---|---|
| Principal | `statefs_user` (identity+tenant squashed) | IDENTITY × MEMBERSHIP (N tenants, both kinds) |
| API key | IS the bearer, rides every directory request | one AUTHENTICATOR row; presented at exchange only |
| Request credential | sk_ key or 12h login JWT | ~15m per-tenant ACTING TOKEN (universal) |
| Grants | attach to the KEY | attach to the MEMBERSHIP |
| Ownership | `owner_user_id` | `owner_membership_id` |
| Keypair auth / enrollment | — | AUTHENTICATOR(public_key) + single-use enrollment tokens |
| Namespace name/tags | UUID only; scope blob | + `display_name` (searchable); `tags:[]` convention + console chips |
| Cluster key | static value, inline compares | ClusterCredential PORT (rotating impl later) |
| Algorithms | Ed25519 implicit | `alg` field everywhere; Ed25519 default |
| Unchanged | tickets (O-B+ 5m), HKDF MACs, member offline verify, scope projection, P12 rule, query capability flow, §6a consoles, vault Sealer/Signer | — |

### 12.9 The decisions — ALL ADOPTED as recommended (2026-09-05)

| # | Decision | Lean |
|---|---|---|
| 1 | Adopt IDENTITY×MEMBERSHIP now (greenfield again, pre-prod) | YES — half-day of schema/store surgery now vs a migration later |
| 2 | Grants on MEMBERSHIP (per-key narrowing possible later) | YES |
| 3 | Acting token per-tenant (`?tenant=`, single-membership default) — never memberships-list tokens | YES |
| 4 | `display_name` unique per tenant | YES |
| 5 | ClusterCredential port (static impl now; rotation later) | YES — in the v2 cut |
| 6 | mTLS-as-authenticator | RECORD now, build when a derivative product needs it |
| 7 | API keys authenticators-only + ~15m acting tokens, no refresh tokens (7b-7d mechanics as specified above) | YES — same cut |
| 7e | `alg` agility field everywhere | YES — same cut (folded into every wire shape §12.1-12.3 shows) |

### 12.10 As built (2026-09-05, v0.5.0)

- **Schema**: `statefs_identity` / `statefs_authenticator` (password |
  api_key | public_key, `alg`, partial-unique indexes: one password per
  identity, unique key material) / `statefs_membership` (identity ×
  tenant, is_admin) / `statefs_grant` (per membership) /
  `statefs_enrollment_token` (single-use, atomic consume); pins gain
  `owner_membership_id` + `display_name` (unique per tenant, partial
  index). v1 identity tables dropped.
- **Exchange**: `POST /auth/token` — `{api_key}` | `{username,password}`
  | `{assertion}` (+ `tenant`); one acting token per (identity, tenant);
  TTL 15m for SDK credentials, 12h for password logins (console);
  multi-tenant identities without a choice get 400 + the membership
  list. `/auth/login` is the console alias. API keys are refused as
  bearers (tested).
  **Amended 2026-09-17 (SR-22):** every exchange, password included, now
  mints `ActingTokenTTL` (15m) — `ConsoleTokenTTL` is gone, and the
  consoles re-exchange silently on the 401.
- **Tenant plane**: `/api/v1/tenant/members` (seat = create-if-missing
  identity + membership; PATCH is_admin; DELETE cascades grants),
  `/members/{name}/password`, `/authenticators` (self-service; admins
  for any member; api_key raw shown once; public_key registers client
  material only), `/enroll-tokens` (admin) + unauthenticated
  `POST /auth/enroll` (burn + register), `/grants` by username.
  Operator acts inside any tenant with `?tenant=`.
- **Namespaces**: `display_name` on create, `?q=` name search (tenant-
  bounded), `tags:[…]` via scope containment; ownership by membership;
  tickets mint by membership ownership / admin / grant and are requested
  PER VERB by the SDKs (a read grant scans, never writes).
- **Cluster plane**: `pkg/clustercred` (Attach / Verify / Enabled;
  `Static` v1) replaces every inline `X-Cluster-Token` compare —
  directory gates and fanouts, member `adminOK`, the directory client,
  the query service's introspect call.
- **Clients**: `pkg/assertion` (shared wire format) + `pkg/identityfile`
  (`~/.statefs/identity`, 0600, private key born locally); Go
  `Credentials` + `CredentialsFromEnv`; Python 0.3.0 `credentials.py`
  (`[keypair]` extra for signing); `statefs keygen` and
  `python -m statefs_client keygen`. Parity verified: Go verifies a
  Python-signed assertion.
- **Algorithms**: `alg` on authenticator rows, ticket pubkey endpoint,
  and assertions; only `ed25519` verifies today — unknown algorithms
  refuse (§12.6).
- **Verified**: 9-oracle smoke PASS on kind with enforcement on.
- **Deferred**: consoles pass 2 (members / authenticators / enrollment
  pages; admin auth tab still dead), NODE_REGISTRATION.function,
  rotating ClusterCredential implementation, mTLS authenticator.
- **Capabilities (per-key narrowing, 2026-09-05 evening — the "later"
  of §12.9 #2 arrived the same day)**: every authenticator carries
  `caps ⊆ {read, write, manage}` that only NARROW below the seat's
  rights: `read` = list/scan/query, `write` = create namespaces +
  append, `manage` = namespace lifecycle (delete/cordon/rename) and the
  whole tenant plane (members, credentials, grants, enrollment).
  Passwords are always full; new keys default to `read,write` (a leaked
  notebook key cannot wipe data); rows issued before the column
  backfilled to full. The exchange stamps `caps` on the acting token;
  enforced at ticket mint (verbs ⊆ caps), the namespace write plane,
  the tenant plane, and the query service.
- **Key rotation**: N public keys per identity (uniqueness is on the
  material, not the identity); the exchange tries every live key, so
  "register the new, revoke the old" has no gap. Tested.

## 13. Amendment — the `agent` kind (2026-09-06)

**Landed (v0.5.6):** `kind ∈ {person, service, agent}`. An agent is
keys-only like a service (no password, never admin; enrollment tokens
apply) and is drawn with its own node in the graph console.

**Recorded, not built — what makes an agent more than a label:**
delegation. An agent acts *for* a principal: `acts_for` (a person or
service in the same tenant), capabilities that only narrow the
principal's, a bounded lifetime by default, and an actor claim (`act`,
the RFC 8693 shape) on its acting token so the session log and every
write carry provenance and revoking the principal cascades. Ownership
stays with the principal so agents never orphan namespaces.

## 14. Amendment — permissions: owners, grants, and the `own` capability (2026-09-07, ADOPTED + BUILT)

**Problem.** The identity that creates a namespace owns it, and it
needs to manage that namespace with no extra setup: create, delete,
append to and read it, and grant access to it.

As built, owners cannot grant (admins only), and the default enrolled key
(`read,write`) cannot delete or re-scope what it created because
lifecycle sits behind `manage`, which is also the tenant plane. The full
as-built matrix, the enforcement points, the scoping mechanics, and the
target are in [docs/cluster/PERMISSIONS.md](../../cluster/PERMISSIONS.md).
The target adds one capability, `own` (lifecycle + grants on namespaces
I own; default on for persons and enrollment tokens), narrows `manage`
to the tenant plane, and lets find-by-name run on `read`. Tickets and
members are untouched. Decided and built the same day: `own` (D-I1)
and admin seats for any kind (D-I2). The model in one sentence: identities
authenticate with credentials; rights come from the seat (ownership,
grants, admin); a credential's caps only narrow.

## 15. Amendment — invitations: identities minted at the door (2026-09-07, ADOPTED + BUILT)

Source: requirements from an application host.
Additive: §12.3's member-bound `en_` enrollment token is unchanged.

**The gap.** §12.3 assumes an admin can name the member before the key
exists. Agent sessions break that: a host may start dozens a day, and each
one should be its own principal so that what it writes and owns is
attributable to *it* rather than to whichever long-lived identity happened
to be on the machine. Session names and titles are labels, not principals;
the only durable attribution is the identity that signed the acting token.

**The shape.** A second enrollment token kind, `in_`, bound to a **policy**
instead of a member: kind (`service`|`agent`, never `person`), a
capability ceiling, a username prefix, a use count (1, n, or unlimited
until expiry), a ttl, an optional idle window, a sponsor, and labels.
Redeeming one at the existing `/auth/enroll` route creates the IDENTITY,
the MEMBERSHIP (plain member, in the minting tenant) and the
AUTHENTICATOR in **one transaction**. Minting is admin ∧ `manage` with
`caps ⊆ the minter's`, exactly as for `en_`; redemption may only narrow.

**What is new in the model, and why.**

1. **Proof of possession.** An `en_` token is single-use and lives 15
   minutes, so presenting it is proof. An `in_` token may be reusable and
   live a month, so the key must speak for itself: `proof` =
   ed25519 over `SHA-256(token) ‖ public key`. It binds the request to
   both, making the proof useless for another key and a key useless
   without the token. Required for `in_`, ignored for `en_`.
2. **`MEMBERSHIP.sponsor_id` — read it as `acts_for`** (decision).
   §13 already records this relationship: an agent acts *for*
   a principal, with an actor claim on the acting token so every write
   carries provenance. The sponsor IS that principal, and `sponsor_id` is
   how it is stored. Per-session principals would otherwise make the
   human's own logs unreadable to them: they own nothing their sessions
   created. A sponsor may `read` what a seat it sponsors owns, and
   (default, `sponsor_access: own`) act as its owner. One level deep by
   construction — minting needs admin ∧ `manage`, which an invited agent
   never holds — and never symmetric.
3. **Ephemeral identities.** `expires_at` on the identity, pushed forward
   on every exchange. When it passes, a sweeper deletes the
   authenticators and stamps `retired_at` on the seats, which are kept:
   ownership, grants and audit still resolve to a name, and nothing the
   identity owned is deleted. Retirement is by sweep, so it takes effect
   within one sweep interval rather than instantly.

### 15.1 Two ways to land `acts_for`, and which one to aim at

There are exactly two places the ownership of what an agent session
creates can sit, and the choice decides what "attribution" means:

1. **Ownership with the AGENT, sponsorship as the reach** — what is built
   today. The per-session identity owns its namespaces; the sponsor
   reaches them through `sponsor_id` (§7.4 of ENROLLMENT.md). Attribution
   is exact and needs nothing new: the owner *is* the session. The cost is
   that ownership accumulates on principals designed to be thrown away, so
   every retirement leaves owned rows behind pointing at a retired seat,
   and the sponsor's reach is what keeps them reachable.

2. **Ownership with the PRINCIPAL, `created_by` for attribution** — the
   recommended direction, and §13's own shape ("ownership stays with the
   principal so agents never orphan namespaces"). The sponsor owns what
   its sessions create; the namespace additionally records `created_by` =
   the agent membership, so the session is still named on every row it
   made. Attribution survives, orphans do not arise, and the sponsorship
   rule in the access path becomes an optimisation rather than the only
   way a human reaches their own data.

**Recommendation: (2).** It is what §13 already says, it removes the
retention problem below at the root rather than managing it, and it makes
the human's ownership the durable fact: a person's agents work for that
person. What stops it landing in this change
is a column: the namespace pin has an owner but no `created_by`, so
adopting (2) today would lose per-session attribution entirely, which is
the one thing the host's requirements exist to protect. So (1) ships now — correct,
tested, and reversible — and (2) becomes a migration once the pin carries
`created_by`: re-stamp owner to the sponsor, stamp `created_by` from the
current owner, and the sponsorship rule keeps working untouched
underneath.

**Answers to the host's open questions.** (1) `sponsor_access` is
a flag on the invitation, defaulting to `own` as the host asked, with
`read` available for a stricter posture. (2) `<prefix>-<fingerprint>` is
the default name; a host-proposed `username` is accepted but must sit
**under the invitation's prefix**, so a token handed to one team cannot
squat a name outside it, and a collision is a plain 409. (3) `proof` is a
raw ed25519 signature, base64url — the assertion envelope was not reused
because that envelope names a `sub` that does not exist yet. (4) No grace
period: retired means gone, make a new one.

Enforcement, the field table, and the failure modes are in
[docs/cluster/ENROLLMENT.md §7](../../cluster/ENROLLMENT.md) and
[docs/cluster/PERMISSIONS.md §5.2](../../cluster/PERMISSIONS.md). Proof:
`cluster/pkg/api/invitations_test.go`, the invitation rows in
`permissions_matrix_test.go`, and the identity smoke test on a live
rig.

### 15.2 The passphrase — a second secret off the URL

An enrollment URL is a bearer secret, and URLs get pasted into chats,
terminals and transcripts. So both token kinds take an **optional**
passphrase, set at mint and required at redemption, that never travels in
the URL. Optional is load-bearing: minting without one is unchanged and
answers a one-line nudge, not an error. The console pre-checks the option,
because the right default and the right requirement are different things.

- **Stored** as argon2id (`passphrase_hash`), not the SHA-256 that suits a
  256-bit token: this is a human secret and deserves a memory-hard KDF.
  The host's requirements offered a single-column `hash(token ‖ passphrase)` instead,
  and it was **rejected** — the same section's `passphrase_required` hint,
  attempt counter and five-failure destruction all need the row to be
  locatable from the token alone, which a combined hash forbids. The
  design already reveals that a token exists (that is what `?p=1` says),
  so the column bought less than it cost.
- **Redemption** carries it in the body. Missing is a *question* — the
  documented way a host discovers the requirement — so it answers
  `401 passphrase_required` and is not counted. Wrong is a *guess*: 401,
  counted, and the fifth destroys the token (burnt for `en_`, revoked for
  a reusable invitation, so a guesser cannot merely exhaust its uses).
  Neither spends a use: unlike a caps widening, a passphrase miss is
  retryable, because the host holding the URL may simply not have been
  handed the phrase yet.
- **Generated phrases** are six words from a 1024-word list (≈60 bits),
  chosen to be read aloud down the second channel rather than to look
  cryptographic. A generated phrase is shown once; a typed one is never
  echoed back.

Where it matters most is the reusable invitation of §15's first half,
which sits in a host config for weeks: with a passphrase the config holds
the URL and the keychain holds the phrase, so a leaked config is not a
leaked tenant.

**Not built:** a host that creates one identity per agent session can
create millions of MEMBERSHIP rows. Retirement keeps those rows, so the identity tables need the same
retention thinking as the directory's pins.

## 16. Amendment — the `application` kind (2026-09-13, ADOPTED + BUILT, RFC-0019)

`kind ∈ {person, service, agent, application}`. An application is keys-only,
never an admin seat, seated only in the reserved `_cluster` tenant of
RFC-0015 §3 (D-A1); its application keys are `public_key` authenticators
whose capabilities are the cluster-seat scopes and nothing else (D-A2);
it is proven by the §12.2 assertion, enrolled by the §12.3 token,
exchanged at `/auth/token` with `tenant: _cluster` for an operator token,
and confined to the tenants it created (D-A3, `statefs_tenant.created_by_membership_id`).
A person it creates needs no authenticator (D-A5). The assertion verifier
now remembers `(sub, nonce)` for the skew window for every kind and
refuses an empty nonce (D-A4). Design and as-built note:
[RFC-0019](RFC-0019-applications-and-application-keys.md).
