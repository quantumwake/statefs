# Permissions — who may do what to a namespace, and where it is enforced

Status: **as built 2026-09-07** — §5 was proposed in the morning,
accepted, and built the same day (`own` capability; admin
seats for any kind; owners grant; search on read; durability follows the
lifecycle rule). §4 keeps the morning's as-built for the record.
Companion to [RFC-0011](../rfcs/cluster/RFC-0011-identity-model.md)
(the identity model) and [RFC-0015](../rfcs/cluster/RFC-0015-operator-identity.md)
(operators). Vocabulary: IDENTITY, MEMBERSHIP (a seat), AUTHENTICATOR
(a credential), GRANT, acting token, ticket.

## The invariant: organization isolation

**A credential acts only inside an organization where its identity holds a
live seat, and inside that organization only with what was granted to that
seat.** Every rule in this document must keep this. No feature may change it.

In detail:

- **No crossing.** A caller of organization B can read, write, list, search,
  count or change nothing of organization A. It also cannot learn that an
  object of A exists: an object of another organization answers exactly as
  an object that does not exist (404, the same text, no timing difference).
- **The organization comes from the verified credential**, never from the
  request. A `?tenant=`, a header, a path segment, an object id or a name
  cannot move a caller into another organization.
- **A seat has only its grants.** Inside its organization a seat reaches what
  it owns, what it is granted (directly or through a team), and what the
  organization opens to all its seats (§1a, §5.8). A credential can only
  narrow that.
- **A person in several organizations** holds one seat in each. A token
  minted for one organization acts in that one only.
- **Data plane too.** A ticket names one namespace, one organization and one
  pin life. A member refuses a ticket for any other namespace.

**Not seats: the operator and applications.** The invariant is about seats.
Two platform principals are not seats and are governed by their own controls:

- the **operator** holds the cluster credential and runs the installation.
  Its reach is broad by design (§5.6);
- an **application** acts on behalf of, or as, the seats of the organizations
  it created, within its application access controls (its scopes, §5.3).

**How it is proven.** The permission matrix (§7) crosses each actor with each
operation on a namespace of another organization (`xTenant`). Every seat's
cell there is a refusal; the operator's and the applications' cells follow
their own controls (above).

`TestOtherOrganizationEveryRoute` names every route in Handler(). A route
with no case fails the test.

An admin, a member, an application, an act_as token, a sponsored seat, a
person with a seat in both organizations, and a caller with no bearer each
call every route with the other organization's ids and names. Grants, team
grants, team members and the delete of a key are also called both ways:
one name is the caller's own, and the other is the other organization's.

A 200 or a 204 from those calls contains none of the other organization's
display names, membership ids or secrets. The other organization's seats,
grants, teams, pins, keys, enrollment tokens and trash are the same after
the calls. An enrollment token the caller does not hold still enrolls
after a revoke that answers 204.

A route that asks for the operator credential, the console credential, or
a capability the caller does not hold, refuses for that reason. The test
does not treat that refusal as a fact about the other organization. Where
the admin's answer is not one of those, it is 401, 403 or 404, unless the
route returns the admin's own rows. On those routes no other caller gets a
200 or a 204. For every route that is not public, not a credential check
and not an account route, some caller reaches the handler. A cluster seat
that holds manage is called on the member list of
the other organization. The test checks that this answer names no secret
of that organization.

## 0. The model in one picture (2026-09-07)

A credential is not an identity. A credential authenticates an identity.
Each credential is bound to scopes, through a grant or directly.

```mermaid
flowchart LR
    I["IDENTITY — the user<br/>kind: person · service · agent<br/>(kind carries no rights)"]
    I -- "authenticates with" --> C["CREDENTIALS<br/>password · api key · keypair<br/>each with caps: read · write · own · manage<br/>(caps only NARROW)"]
    I -- "is seated in" --> S["SEAT in a tenant<br/>member | admin"]
    S -- "owns (direct)" --> N1["namespaces I created"]
    S -- "is granted read | write" --> N2["namespaces shared with me"]
    S -. "admin: everything in the tenant" .-> N3["any namespace · members · keys"]
    C -- "acting token = seat ∩ caps" --> T["what THIS token may do"]
```

- A tenant may have no seats, one, or many; the one seat may be the admin;
  a service or agent may hold an admin seat (any kind).
- **Rights come from the seat**: ownership of what I created, grants
  others gave me, the admin flag. They attach to the seat, so every
  credential made in one tenant sees the same namespaces there.
- **A credential acts in the tenant where it was made, and in no other**
  (§1b). A user with seats in two tenants needs a password or a key from
  each, or signs in through an identity provider.
- **A credential can only narrow**: a token's rights are the seat's rights
  ∩ the credential's caps. An admin's read-only api key is not an admin
  token in any useful sense.
- **An owner may do anything to what they own** — append, read, re-scope,
  change durability, declare indexes, cordon, delete, share — as far as
  the credential's caps allow: `read`/`write` for the data, `own` for
  lifecycle and sharing. Declaring an index is LIFECYCLE, not data: it
  changes what every member of the namespace's group builds and serves,
  exactly as the durability floor changes what they promise, so it takes
  `own` (or an admin's `manage`), never `write`.
- **One exception: an owner cannot set the allowed kinds** (§5.7). Only a
  tenant administrator with `manage`, or the operator, can do that.

## 1. The four things a decision looks at

```mermaid
flowchart LR
    subgraph who["WHO — the seat"]
        M["MEMBERSHIP<br/>identity × tenant<br/>is_admin"]
    end
    subgraph how["HOW — the credential"]
        C["AUTHENTICATOR caps<br/>read · write · manage<br/>(narrowed at mint)"]
    end
    subgraph what["WHAT — the namespace"]
        N["NAMESPACE<br/>scope {tenant, …}<br/>owner = a membership"]
        G["GRANT<br/>membership → namespace<br/>read | write"]
    end
    subgraph where["WHERE — the plane"]
        D["directory<br/>tenant + cluster plane"]
        P["member<br/>data plane"]
    end
    M --> D
    C --> D
    N --> D
    G --> D
    D -- "ticket {ns, verbs, exp}" --> P
```

| Axis | Lives on | Values | Set by |
|---|---|---|---|
| seat | `statefs_membership.is_admin` | member · admin | a tenant admin (or the operator creating the tenant) |
| caps | `statefs_authenticator.caps` → copied into the acting token | subset of `read, write, own, manage`; default `read,write,own` | the person who mints the key or enrollment token; a password login carries all four |
| scope | `namespace.scope` (JSON), always containing `tenant` | the tenant wall, plus tags and any keys the creator set | stamped at create (`tenant`), enriched by owner/admin |
| ownership | `namespace.owner` (a membership id) | the creator, or none (operator-created) | stamped at create |
| grant | `statefs_grant(membership, namespace, access, incarnation)`, or a team grant (§5.8) | read · write, or `none` on a direct grant | the namespace's owner (cap `own`; a `read` or `write` grant only up to the caps the owner holds; `none` needs no access cap) or a tenant admin (cap `manage`). Team routes are §5.8 |

### 1a. A credential alone reads nothing

A common question: why can a newly minted key read nothing? Because a credential answers only **who is calling**. What the caller may read is decided by three other things, each checked at a different step, and a fresh key has none of them until someone gives them.

```mermaid
flowchart LR
    K["authenticator<br/>a key or a password<br/>proves ONE identity, carries caps"]
    T["acting token<br/>POST /auth/token, naming a tenant<br/>needs a live SEAT there"]
    R["ticket<br/>GET /auth/ticket?ns=<br/>needs the namespace to be reachable by that seat"]
    M["member<br/>verifies the ticket, serves the rows"]
    K --> T --> R --> M
```

| Step | What is checked | What a caller without it gets |
|---|---|---|
| exchange the credential for an acting token | the identity has a live seat (`statefs_membership`) in the tenant it names | no token for that tenant: `403 no_tenant` when the credential signs in nowhere, `400 choose a tenant` (listing the tenants this credential does sign in to) when the named tenant is not one of them (`handleToken`, `identity.go`). Identity is global, a seat is per tenant: the same username seated in tenant A has nothing in tenant B. A password or a key signs in only to the tenant where it was made (§1b) |
| the token's caps | the authenticator's `caps`, copied into the token; an exchange may narrow them, never widen | `403 this credential lacks the <verb> capability` (`handleTicket`, `cluster/pkg/api/identity.go`) |
| ask for a ticket on a namespace | the namespace is in the token's tenant. A namespace of another organization answers `404 namespace not pinned`, the same text as a name that is not pinned. Then `namespaceNeedsGrant` (`identity.go`): the seat **owns** it, or is a tenant **admin**, or holds a **grant** covering the verb, or is the sponsor of the owner (§5.2), or the namespace is an operator-created, ownerless pin, which stays tenant-wide | `403 namespace is owned by another member (no grant covers read)`, or `403 this namespace is shared by grant (…)` for an application-created namespace, which has no owner and is never tenant-wide |
| read from the member | the ticket's signature, namespace, verbs and expiry. The member looks at nothing else: no tenant, no seat, no grant | refused without a valid ticket |

So a new identity with a new key, seated as a plain member, reads exactly: what it creates, what it is granted, and the tenant's operator-created ownerless namespaces. Nothing else, however many caps the key carries. **Caps limit what a credential may do with the seat's reach; they never add reach.**

**An application's key is one step further away.** An application (§5.3) is seated in `_cluster`, not in any tenant, and its keys open the closed management table `clusterSeatRoutes` by scope. No scope reads a row of data, and a key with every management scope still gets no ticket. An application reads or writes data in exactly one way: **`act_as`** (§5.3.4), which exchanges its assertion for a token that IS the target identity, with that identity's seat, caps and grants and nothing more, stamped with the application's name for the record. Two facts about that grant decide how to set an application up:

- `act_as` is a grant **on the application's seat**, not on a credential. While it is on, every authenticator of that application can use it; a second key "with no management scopes" is narrower on the management table and exactly as able to act as. Confining one key to acting only is not built (proposed on 2026-09-19 as `act_as_only`, not yet decided).
- It reaches only identities the application created or invited, seated only in tenants it created (D-A3, D-A6). An identity that also holds a seat anywhere else cannot be acted as.

A background job that needs data, such as an indexer, is therefore an **identity of its own** (kind `service`) seated in the tenant and granted the namespaces it reads, which the application acts as. It is not a key on the application.

### 1b. A credential acts in the tenant where it was made

*Status: built 2026-12-20, not released.*

**Problem:** an identity can have seats in several tenants, and each tenant decides who signs in to it. A credential therefore needs one tenant that it belongs to.

**Decision:** a password, an API key or a public key signs in to the tenant where it was made (its home), and to no other. The kind of the two tenants does not matter: made by the operator, by an account, by an application, or `_cluster`. This replaces D-A7's tenant family (RFC-0019 §14).

| Credential | Its home | Signs in to |
|---|---|---|
| password | the tenant where it was last set | its home |
| API key, public key | the tenant where it was minted | its home |
| key from an enrollment token or an invitation | the tenant where the token was minted | its home |
| sponsored credential (RFC-0034) | the sponsor's tenant | its home, while the sponsor signs in |
| identity provider sign-in (`id_token`), account | none: the provider vouches for the person each time | each tenant where the account has a seat; never `_cluster` |
| identity provider sign-in, mapped seat | the tenant that the mapping names | that tenant |
| application's assertion with `act_as` (§5.3.4) | `_cluster` | a tenant that the application created, for an identity that it created |

**Who made the credential does not change the rule.** The store records the identity whose session made a credential (`created_by`). That says which session made it, not which person. So a key that a member made for itself also stays in its home.

**One answer.** A tenant that the credential does not sign in to gets the same answer whether the identity has a seat there, has no seat there, or the tenant does not exist: `400 choose a tenant`, with the home only. A credential that signs in nowhere gets `403 no_tenant`. The `memberships` of a token answer lists only what the credential signs in to.

**Rows with no recorded tenant.** A key from before `minted_in_tenant_id`, and each password from before this release, does not record its tenant. The store then uses the tenant of the identity's first seat, when that seat was made together with the identity and still exists, and:

| Credential | The other condition | Why |
|---|---|---|
| password | the identity has no other seat, live or retired | a password is replaced in place and keeps its first date, so its age proves nothing |
| API key, public key | no other seat is as old as the key | a key is never replaced in place, so its age is true |

When the data does not prove a home, the credential signs in nowhere, and somebody must make a new one.

A change of seats does not change a home. Before an identity gets a new seat, the store writes the home of its password. Before a seat is removed, the store writes the home of each such credential of that member, and deletes the ones that have none.

A limit: a seat that a release before this one deleted leaves no row, so the store cannot count it. [UPGRADE-CREDENTIAL-HOME.md](UPGRADE-CREDENTIAL-HOME.md) says what to do.

**A person with seats in two tenants** needs a credential from each:

| Who gives it | When |
|---|---|
| the identity provider | the person has an account there |
| the operator, with `?tenant=<slug>` | always |
| the person, in a session in that tenant | the person can already sign in there |
| the application that created that tenant | for an identity it created, while each seat of that identity is in a tenant it created (D-A6) |
| the administrator of that tenant | only while the person has no seat in another tenant (SR-41, `credentialStopsAtTheTenantEdge`) |

An identity has one password. To set it in a second tenant moves it there, and it stops in the first. For two tenants, use keys.

A request that seats an identity that exists never sets its password: with a `password` in it, the answer is `409 existing_identity_password` and nothing changes.

Before an upgrade to this release, follow [UPGRADE-CREDENTIAL-HOME.md](UPGRADE-CREDENTIAL-HOME.md). Its check, [credential-home-check.sql](credential-home-check.sql), reads only, and it names who needs a new way to sign in.

Code: `cluster/pkg/api/credentialhome.go`, `cluster/pkg/postgres/credentialhome.go`. Proof: `credentialhome_matrix_test.go` (each kind of credential, maker and pair of tenants, on the fake and on Postgres), `credentialhome_pg_test.go`, `credentialhomecheck_pg_test.go` (the check and the store give one answer).

## 2. Where each rule runs

```mermaid
sequenceDiagram
    autonumber
    participant U as client (sfsctl / SDK)
    participant D as directory
    participant M as member (data plane)
    U->>D: POST /auth/token (assertion | api key | password)
    D-->>U: acting token {sub, tenant, membership, is_admin, caps, scope:{tenant}}
    U->>D: POST /api/v1/cluster/namespaces (bearer)
    Note over D: bearerCan(write) · stamp scope.tenant · stamp owner = membership
    U->>D: GET /auth/ticket?ns={ns}&verbs=read,write (bearer)
    Note over D: caps ⊇ verbs · scope ∋ tenant · owner == me ∨ is_admin ∨ grant covers verb
    D-->>U: ticket {ns, verbs, exp} (Ed25519-signed)
    U->>M: POST /api/v1/state/{ns} (ticket)
    Note over M: verifier.Authorize: signature · ns matches · verb ∈ verbs · not expired
    Note over M: if the ticket has kinds: the kind of each row ∈ kinds (§5.7)
```

The member never sees identities, seats, or grants: it verifies a
ticket's signature, namespace, verb, and expiry, and the kind of each row
when the ticket has a `kinds` list (§5.7). Every authorization
decision is made once, at the directory, when the ticket is issued.

Enforcement points, as built (after 2026-09-07):

| Route | Check | Code |
|---|---|---|
| `POST /api/v1/cluster/namespaces` (create) | bearer: cap `write`; scope gets `tenant`; owner stamped | `namespaces.go` `handleNamespaceCreate`, `stampOwnership` |
| `PATCH …/{ns}` (scope), `…/durability`, `…/cordon`, `…/indexes` (P15 §1), `DELETE …/{ns}` | bearer: scope ∋ tenant **and** ((owner == me ∧ cap `own`) ∨ (is_admin ∧ cap `manage`)); an unowned namespace is admin-managed | `bearerOwnsNamespace` |
| `PUT/DELETE …/{ns}/allowed-kinds` (RFC-0035) | operator ∨ (is_admin ∧ cap `manage` ∧ the namespace is in the bearer's tenant). **Never the owner, never an application** | `allowedkinds.go` `kindRulesPlane` |
| `GET /api/v1/cluster/namespaces?q=&owner=` (find by name; `owner` narrows to one seat's) | bearer: cap `read` (results are inside the wall) | `findByName` → `tenantActorCap(read)` |
| `GET /auth/ticket?ns=&verbs=` | caps ⊇ verbs; scope ∋ tenant; owner ∨ admin ∨ grant (write needs a write grant). A write ticket for a namespace with rules gets `kinds` (§5.7) | `identity.go` `handleTicket`, `ticketKinds` |
| `POST/DELETE /api/v1/tenant/grants` | (owner of the namespace ∧ cap `own` ∧ grantee seated in the same tenant ∧ access ≤ my caps) ∨ (admin ∧ cap `manage`). A grant of `none` needs no access cap. With the field `kinds` in the request: operator ∨ (admin ∧ cap `manage`) only | `handleGrants`, `ownsNamespace`, `mayGrantKinds` |
| `GET /api/v1/tenant/grants?namespace=&username=` | admin ∧ `manage`: all; else grants on namespaces I own — the filters narrow that view after the wall, never widen it | `grantsOnMine`, `filterGrants` |
| `GET /api/v1/tenant/access/seat?username=&cursor=&limit=` | cap `read` ∧ ((admin ∧ `manage`) ∨ the seat itself). Anything else, an unknown name, a seat of another tenant and a retired seat: 404 `no such seat`. The operator names `username` (400 without). The trash is not listed. Read only | `handleSeatAccess`, `liveSeatNamed`, `AccessFact.Access` |
| `GET /api/v1/tenant/access/namespace?namespace=&username=&cursor=&limit=` | cap `read` ∧ ((admin ∧ `manage`) ∨ the owner of the namespace). Anything else, another tenant's namespace and the trash: 404. `username` keeps one seat (the grant window); the readers are the same. Read only | `handleNamespaceAccess`, `AccessFact.Access` |
| `/api/v1/tenant/members`, `authenticators` (others'), `enroll-tokens` | admin seat + cap `manage`; a member may manage **their own** authenticators. `DELETE …/members/{name}` additionally takes, in the same transaction, every credential minted for that identity THROUGH this tenant (`minted_in_tenant_id`) — its grants already cascade. The rule is the route's, not the caller's (RFC-0019 §15.12 Q13), so an ordinary tenant admin's removal sweeps exactly as an application's does; the identity row, its seats elsewhere, credentials minted elsewhere, and its password (which still signs in here only, §1b) survive. Leave (`DELETE /api/v1/account/tenants/{slug}`), a demotion (`PATCH` `is_admin: false`), a removal, and the disable of an identity-provider seat answer 409 `last_admin` when the tenant had an administrator who can sign in and the change would leave none. An agent or a service counts when it can still sign in after the change. A seat with `sponsor_signin` whose sponsor is gone does not. A tenant that already has none can still be cleaned up. The operator gets this 409 and can seat another administrator first, or delete the tenant. The application that created the tenant does not get it on the removal or the disable. The count is of seats, not of credentials. A seat still counts when that person's password was made for another tenant. The cluster token is then the way back in. `POST` with `sponsor` set to `me` seats an agent or a service whose sponsor is the caller. Any other value is 400. A person cannot be sponsored. `is_admin` with `sponsor` is 400. The operator, an application and a cluster seat are 400. A retired seat is 403. A name that exists is 409 `identity_exists`. The answer names `sponsor`. `sponsor_signin` is true when the caller signed in through an identity provider or with a sponsored credential. A password session leaves it false. A seat that has a sponsor cannot sponsor another seat. `PATCH` `is_admin: true` on a sponsored seat is 400. The seat ends when the sponsor leaves, and so does every seat that sponsor stands behind. The check [sponsor-seat-check.sql](sponsor-seat-check.sql) reads only: live seats whose sponsor is retired, or whose sponsor itself has a sponsor, and live seats that have a sponsor and are administrators | `tenantActor`, `selfOrAdmin`, `RemoveMembership`, `SetMembershipAdmin`, `DisableJWTMembership`, `LeaveAccountTenant`, `AddSponsoredMembership` |
| `POST/GET /api/v1/tenant/invitations`, `DELETE …/{id}` | admin seat ∧ cap `manage`; the policy's `caps` ⊆ the minter's own; `kind` ∈ {service, agent} (never person); revoke is tenant-bounded in the statement, so another tenant's id is 404 | `invitations.go` `handleInvitations`, `handleInvitationDelete`, `withinCaps` |
| `POST …/enroll-tokens`, `POST …/invitations` with `passphrase` / `generate_passphrase` | the passphrase changes what the TOKEN demands, never who may mint it — same seat ∧ cap. Stored as argon2id; a generated phrase is answered once, a typed one never echoed; the URL carries only a non-secret `?p=1` | `resolvePassphrase`, `protectedURL`; `auth/passphrase.go` |
| `POST /auth/enroll`, either token kind — the **passphrase gate** | a protected token refuses without the phrase (`401 passphrase_required`, a question: **not counted**) and with a wrong one (`401`, counted). Neither spends the token; the fifth wrong phrase destroys it — burnt for `en_`, **revoked** for a reusable invitation | `checkTokenPassphrase`; store `EnrollmentTokenGate`, `FailEnrollmentToken`, `FailInvitation` |
| `POST /auth/enroll` with an `in_` token (redeem) | unauthenticated by design, but the **key must prove itself**: `proof` = ed25519 over SHA-256(token) ‖ public key, verified before anything is created; caps may only narrow the policy's; a proposed `username` must sit under the policy's `name_prefix`; the use is consumed by the same UPDATE that re-reads the policy (single-use spent exactly once, race loser 401) | `invitations.go` `redeemInvitation`, `verifyInvitationProof`, `invitedUsername`; store `RedeemInvitation` |
| namespace lifecycle, sharing, and tickets — **sponsorship** | additionally: the seat that sponsors the owner may `read` it, and with `sponsor_access: own` act as its owner (bounded by its own cap `own`). One level deep; never backwards | `sponsorAccess`, `sponsorOwns`, `sponsorGrant`; store `SponsorOf` |
| member `append` / `scan` | ticket: signature, ns, verb, expiry | `statefs-member/main.go` `verifier.Authorize` |
| cluster token (`X-Cluster-Token`) | bypasses every rule above — operator plane | `namespaceWritePlane`, `ClaimsAuthorizer` |

### 2a. Routes with no credential check at all (security framework SC-1)

SC-1 wants the unauthenticated routes written down in one place. These
are the directory routes registered in `Handler()`
(`cluster/pkg/api/server.go`) that call **no** authorizer — not
`authorizeRead`, not `tenantActor`, not a cluster-token check — so they
answer any caller. On a deployment that exposes the directory at `/`,
every one of them is publicly reachable:

| Route | Handler | Why it is open | Discloses |
|---|---|---|---|
| `GET /health` | `handleHealth` (`server.go`) | liveness; a probe holds no credential | `{"status":"ok"}` |
| `GET /readyz` | `handleReadyz` (`server.go`) | readiness; same | readiness, plus the **count** of active nodes |
| `GET /auth/ticket/pubkey` | `handleTicketPubkey` (`identity.go`) | a ticket verifier must fetch the signing key before it can verify anything, and a public key is public by definition | the ed25519 ticket-signing **public** key and `alg` |
| `GET /api/v1/version` (2026-09-19) | `Handler()` closure (`server.go`) | a client must learn its own version floor **before** it holds any credential — and must still be able to when the credential it holds is the thing that is too old | the release tag and the configured `min_clients` floors (§7a of ARCHITECTURE.md), and nothing else: no build host, no commit, no config |

Verified 2026-09-19 against the source, not against this document: all 71
`mux.HandleFunc` registrations in `Handler()` were walked, each handler's
body taken whole, and every `s.…()` call it makes followed three levels
deep looking for `authorizeCluster`, `authorizeClusterScope`,
`authorizeRead`, `tenantActor`, `operatorActor`, a bearer check or an
equivalent proof-of-possession. **65 of the 71 reach one.** The six that
do not are the four above plus `POST /auth/login` and `POST /auth/token`.

Those two are the credential-MINTING routes: they take no bearer by
nature — you call them precisely because you do not have a token yet —
but neither is open in any useful sense, because each verifies the
credential carried in the request body (a password, an assertion, an api
key) before it mints anything. `POST /auth/enroll` looks like a third but
is not: it reaches `checkTokenPassphrase` / `verifyInvitationProof`. All
three are covered by §2's table above. The distinction this section draws
is **skips authorization entirely** versus **authenticates from the
body** — only the first kind belongs in the table.

Beware the shape that hides an authorizer: `handleCordon` /
`handleUncordon` look open and are not (→ `setNodeStatus` →
`authorizeCluster`), and `handleTenants` likewise (→ `listTenants` /
`createTenant` → `authorizeClusterScope`). A one-level grep will
mis-report them; follow the delegation.

The version route's disclosure is **deliberate and accepted**: the
release tag is already public in the GitHub releases, the image tags and
the deploy history, so it tells an attacker nothing they could not read
from the repository. It does nothing per request but write a slice of
bytes marshalled at startup (SC-34).

**Known gap**: SC-1 also asks for a test that walks every registered
pattern and fails when a new one turns out to be open. **That test does
not exist.** The list above is maintained by hand and was compiled by
reading the source, so a route added open tomorrow lands here only if its
author remembers. `GET /api/v1/version` is at least pinned by
`cluster/pkg/api/version_test.go`, which drives the real mux with the
read gate ON — so it proves the route is open on purpose rather than by
accident. Building the walk is open work.

## 3. Scoping — what "scope" means here

A namespace's `scope` is a JSON object. Two mechanisms use it:

1. **The tenant wall.** Create stamps `scope.tenant = <slug>`. An acting
   token carries `scope: {tenant: <slug>}`. `scopeContainsClaims` requires
   every key of the token's scope to be present and equal in the
   namespace's scope, so a token from tenant A can never see, resolve,
   or manage a namespace of tenant B. Reads through the directory's
   routing (`resolve`, `route`) apply the same containment via
   `ClaimsAuthorizer.PermittedScope`.

   **The route answers only a caller that could mint a ticket there.**
   `GET /api/v1/cluster/route/{id}` names a namespace's group and
   member. It answers a seat of the namespace's tenant when that seat
   could mint at least one ticket (§1a), for read or for write, with the
   key it uses:

   | The key holds | The seat needs |
   |---|---|
   | `read` | any access: the owner, an administrator, the owner's sponsor, a direct or team grant, or an operator-created pin |
   | `write` and not `read` | write access: the owner, an administrator, the owner's sponsor with `own`, a write grant, or an operator-created pin; and the namespace is not in the trash |
   | neither | nothing helps: `own` and `manage` alone mint no ticket |

   The ticket route's checks of the session run here too: a sponsor that
   does not sign in, a sponsored credential whose sponsor seat is gone,
   and a credential that ended. A pin with no tenant routes for no seat.
   Every other caller gets, in full, the 404 of a name that does not
   exist: the route never says why.

   These answers do not follow a ticket, each for its reason:

   - **The operator** holds no seat and mints no ticket. It routes every
     namespace; one in the trash still follows the trash wall.
   - **An application** (a `_cluster` seat without `manage`) mints no
     ticket. It routes only the namespaces of the tenants it created
     (D-A3).
   - **A namespace that moves to another group** gives no write ticket
     for a short time (423). Its writer still gets the route, to find the
     new group.
   - **A caller that shows a grant ticket** for the namespace routes it
     until the ticket ends.

   A removed seat holds nothing. The route and the record give that token
   the 404 of a name that does not exist. The members, the grants, the
   ticket, a purge and the allowed kinds answer 403 `seat_retired`. The
   namespace wall reads the seat before the name, so a removed seat
   answers 403 `seat_retired` for a missing name and for a name in
   another organization. A live seat meets the tenant, then the scope.
   A token made before a demotion answers 401 `token_out_of_date`, and the
   client exchanges once. The route and the record read the seat before
   the name, so that 401 is the answer for a missing name and for a name
   in another organization. A removed seat stays the 404 for both. A
   grant ticket keeps its path. An application seat is read the same way. An
   act_as token is also read against the application's seat, its act_as
   right, and the key that minted it. A deleted or disabled key ends that
   token. A seat of a tenant is one read. An act_as token is four reads
   when its issue row is present. A cluster seat is three.
   Code: `seatNow` and `holdSeat` (`sponsors.go`), the route (`server.go`),
   the record (`namespaces.go`), `answerSeat` on the members, the grants,
   the ticket, a purge and the allowed kinds. Test: `seatnow_test.go`.
2. **Search.** `find -s k=v` is containment the other way: namespaces
   whose scope ⊇ the query. Tags, team, firm, anything the creator put
   there. It is a search key, **not** an access rule — ownership and
   grants decide access, scope decides visibility inside the wall.

So today the only scope key with authorization meaning is `tenant`.
Everything else in a scope is metadata.

## 4. The matrix — the morning's as-built (superseded by §5 the same day; kept for the record)

| Actor (inside one tenant) | create | append / read own | append / read granted | scope · durability · delete | grant / revoke | find by name | members · keys · tokens |
|---|---|---|---|---|---|---|---|
| member, password login (caps r,w,m) | ✅ | ✅ | ✅ per grant | ✅ own only | ❌ admin only | ✅ | ❌ |
| member, enrolled key (default caps r,w) | ✅ | ✅ | ✅ per grant | ❌ needs `manage` | ❌ | ❌ needs `manage` | ❌ |
| member, read key (caps r) | ❌ | read only | read only | ❌ | ❌ | ❌ | ❌ |
| admin seat, caps r,w,m | ✅ | ✅ | ✅ any | ✅ any | ✅ any | ✅ | ✅ |
| admin seat, key with caps r,w | ✅ | ✅ | ✅ any (is_admin) | ❌ needs `manage` | ❌ | ❌ | ❌ |
| operator (cluster token) | ✅ any tenant | ✅ | ✅ | ✅ | via `?tenant=` | ✅ | ✅ |

Gaps against the intended model:

- **G1 — owners cannot grant.** A user who creates a channel cannot share
  it; an admin must. Contradicts "any namespace they create they can
  grant".
- **G2 — `manage` conflates own-lifecycle with the tenant plane.** The
  default enrolled key (`read,write`) cannot delete or re-scope the
  namespace it created; the only remedy is `manage`, which is also the
  admin-plane capability.
- **G3 — find-by-name needs `manage`.** A read key cannot search its own
  tenant's namespaces by name.
- **G4 — grants are read | write only.** No way to make a co-owner or to
  transfer ownership except by an operator.

## 5. As built now — the same four axes, one more cap

```mermaid
flowchart TB
    subgraph caps["credential caps (narrowed at mint)"]
        R[read]
        W[write]
        O["own — lifecycle + grants<br/>on namespaces I own"]
        Mg["manage — the tenant plane<br/>(admin seats only)"]
    end
    subgraph relation["my relation to the namespace"]
        Own[owner]
        Gr["granted read | write"]
        None[none]
    end
    subgraph seat["seat"]
        Mem[member]
        Adm[admin]
    end
    R & W --> Gr
    R & W & O --> Own
    Mg --> Adm
```

| Actor | create | append / read own | granted | scope · durability · delete own | grant / revoke own | any namespace in tenant | members · keys · tokens |
|---|---|---|---|---|---|---|---|
| member, default caps `read,write,own` | ✅ | ✅ | ✅ per grant | ✅ | ✅ read/write, same tenant, ≤ what I hold | ❌ | ❌ |
| service / agent key, caps `read,write` | ✅ | ✅ | ✅ per grant | ❌ | ❌ | ❌ | ❌ |
| read key, caps `read` | ❌ | read | read | ❌ | ❌ | ❌ | ❌ |
| admin seat + `manage` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ (owner-equivalent everywhere; transfer ownership) | ✅ |

Rules, one line each (all enforced; `cluster/pkg/api/identity_test.go`
`TestOwnCapabilityAndOwnerGrants`):

1. `own` is a capability like the others: bound at mint, default **on**
   for every new credential (`read,write,own`). It means lifecycle and
   grants **on namespaces I own**, nothing else. **`manage` implies
   `own`** (`Identity.Can`): a key minted with `manage` before `own`
   existed keeps its lifecycle rights.
2. `manage` is the tenant plane only. It does nothing without an admin
   seat. Find-by-name drops to `read` (G3).
3. A grant is issued by the owner (with `own`) or an admin; the grantee
   must be seated in the same tenant; the access granted is ≤ the
   grantor's own caps on that namespace.
4. Ownership transfer and co-ownership: not built; an operator can
   re-stamp the owner; a later grant level `own` makes co-owners.
5. Nothing changes for tickets or members: the ticket still carries
   `{ns, verbs, exp}`; only the directory's issuing rule learns the new
   cap. (RFC-0035 added `kinds` to the ticket later, §5.7.)

Enforcement, per route (before → after):

| Route | Before 2026-09-07 | Now |
|---|---|---|
| `PATCH …/{ns}`, `durability`, `DELETE …/{ns}` | `manage` ∧ (owner ∨ admin) | (`own` ∧ owner) ∨ (`manage` ∧ admin) |
| `POST/DELETE /api/v1/tenant/grants` | admin ∧ `manage` | (`own` ∧ owner of the namespace ∧ same-tenant grantee ∧ access ≤ mine) ∨ (admin ∧ `manage`). A grant of `none` needs no access cap |
| `GET /api/v1/cluster/namespaces?q=` | `manage` | `read` (results already inside the wall) |
| `POST /auth/enroll`, enrollment mint | default caps `read,write` | default `read,write,own`; `manage` still opt-in |
| `POST /api/v1/tenant/authenticators` (api key) | default `read,write` (column default `read,write,manage`) | default `read,write,own`; `manage` opt-in |
| `GET /api/v1/tenant/grants` | admin | admin sees all; an owner sees grants on their namespaces |
| `GET /api/v1/tenant/access/seat`, `…/access/namespace` | admin (`manage`) | admin sees all; a seat sees its own seat view; an owner sees the namespace view of what it owns; else 404 |

Migration (`schema.sql`, idempotent at boot): existing password and
public-key authenticators gain `own` — the behaviour users expected all
along. Existing api keys keep the caps they were minted with; re-mint
one with `own` to let a service delete or share what it creates.

Tools: `sfsctl grant | revoke | grants`; both consoles' cap pickers show
`own` and default to `read,write,own`.

### 5.1 Hardening found by the matrix test (same day)

`cluster/pkg/api/permissions_matrix_test.go` (`TestPermissionMatrix`)
runs fifteen actor kinds — operator, admin password, admin read-only
key, admin manage-only key, owner password, owner keys narrowed to
read/write, read, and own, a peer, a read-granted peer, a write-granted
peer, a non-admin holding `manage`, a foreign tenant's admin, no
credential, a garbage bearer — against every permission-bearing route
and asserts the exact pass/refuse set. A row accepted that must refuse
is reported as HOLE; refused that must pass as over-reach. It found and
closed:

| Found | Rule now |
|---|---|
| any member could re-scope an **operator-created** namespace (no owner record → "not found" → allowed) | no record = nobody's = **admin ∧ `manage`** only; operator creates now stamp the named tenant (`?tenant=`) with no member owner |
| `GET /api/v1/cluster/namespaces/{ns}` returned another tenant's record | the **scope wall** applies to the record route (404 outside the wall) |
| a member's **password carried `manage`** (inert on the seat, but mintable into keys) | a password carries the seat's power: `read,write,own` on a member seat, all four on an admin seat — **except a non-admin `_cluster` seat** (RFC-0019 §14 amendment; `exchangeCaps`): a password there carries `read` alone regardless of the stored caps, since the cluster plane's power is scopes; only an admin (`manage`-holding) `_cluster` seat — the RFC-0015 operator seat — keeps a password's full caps |
| a key could **mint itself a wider key** (an `own`-only key minting `read,write,manage`) | minted caps ⊆ the minter's caps (`withinCaps`); operators unbounded; the same bound applies to enrollment tokens |
| another member's credentials could be listed/minted by an admin **seat** with a narrowed key | others' credentials need admin ∧ `manage` (`selfOrAdmin`); my own need `own` |
| graph, sessions, and password-reset routes still demanded `manage` | graph and sessions run on `read` (a non-admin sees only its own seat); password reset on `own` for self |
| `POST /api/v1/cluster/namespaces` naming an EXISTING namespace **took it over**: the create path resolved the existing pin, then `SetScope(merge=false)` and `SetNamespaceOwner` replaced its scope, tenant and owner, so any bearer with `write` in any tenant could claim another tenant's namespace by naming it (2026-09-13, round three review) | creating an existing name never re-owns it, and answers what the record route (`GET …/namespaces/{ns}`) would: a bearer that may read the record gets 200 with the record **unchanged** (creates stay idempotent; re-scoping is `PATCH`); every other bearer gets 403 "not available", with no record in the body; the operator's own create is idempotent too rather than a restamp (`reuseExistingNamespace`). See the rule below |

**The create of an existing name, as built (2026-12-19, matrix findings MX-1 and MX-2).** `POST /api/v1/cluster/namespaces` with a `namespace` that already exists writes nothing. The answer, in order:

1. The operator (cluster token): 200 with the record.
2. A bearer of another tenant, or any bearer on a pin with no tenant: 403.
3. A bearer of the same tenant that the record route would refuse (`namespaceReadableByBearer`: the scope wall, then `metaVisibleTo`): 403. Example: a member with no grant on a namespace another member owns.
4. A name in the trash: 409 `namespace_deleted` with the purge date. Only a caller that passed steps 2 and 3 gets here: the owner, the owner's `own` sponsor, an admin, the operator. A grantee or a plain member gets the 403 of step 3 and does not learn that the name is in the trash.
5. A namespace an application created: 403 to every bearer, also an admin or a grantee (§5.3.3). This rule is stricter than the record route.
6. A bearer whose key has `write` but not `read`: 200 with only `{"namespace": <name>, "existing": true}`. No scope, display name, durability, indexes or placement: the record route refuses that key (403, it lacks `read`), so the create does not hand the record over. Idempotent clients with write-only keys keep working.
7. Otherwise: 200 with the record (`existing: true`).

So, apart from step 5, a bearer that holds `write` gets 200 from the create exactly when the record route's walls let it see the record; it gets the record itself only when it also holds `read` (step 6). An operator-made pin stamped with a tenant (`?tenant=`) has no owner and no creator, so its record is tenant-wide: every member of that tenant gets 200 from both routes, and a ticket. This is true also when the operator gave no scope: the record route's tenant wall (`insideScopeWall`) passes when the scope blob contains the caller's scoping claims, OR when the caller is an identity whose only scoping claim is its own tenant and the pin's `tenant_id` names that tenant — the column the ticket route checks (§5.3.3). Before this, such a pin gave its members a ticket but a 404 on the record. An operator-made pin with no tenant is nobody's: every bearer gets 403. Before 2026-12-19, step 3 did not exist: any member of the tenant got 200 with the scope, display name and placement of a namespace that the record route hid from it. Proof: `cluster/pkg/api/createexisting_test.go`.

Consequence worth knowing: an admin key minted with `[manage]` alone can
seat members and bind `manage` to tokens, but cannot bind `read` or
`write` it does not hold. Mint admin automation keys with the caps they
will hand out.

### 5.2 Invitations and sponsorship (2026-09-07, additive)

Invitation enrollment (`docs/cluster/ENROLLMENT.md` §7) adds two routes
and one relation. It changes no rule above; it adds a second way to be an
owner's peer.

| New thing | Rule |
|---|---|
| minting an invitation | admin seat ∧ `manage`, exactly like `enroll-tokens`. The policy's `caps` are ⊆ the minter's (`withinCaps`), so a `[manage]`-only admin key still cannot hand out `read`. |
| what a redemption creates | a `service`/`agent` IDENTITY (never a person), a **plain member seat** in the minting tenant (never admin), and one `public_key` AUTHENTICATOR whose caps are the policy's or a subset. Redemption widens nothing. |
| `sponsor_id` on a seat | the seat that stands behind an invited principal. A sponsor may `read` any namespace owned by a seat it sponsors, and with `sponsor_access: own` (the default) act as its owner — still bounded by its own credential's `own` cap. |
| depth | a seat that has a sponsor cannot sponsor another seat. The end of a sponsor retires every seat it stands behind. A sponsored seat is not an administrator. It is not symmetric — an agent gets nothing on its sponsor's namespaces. |
| ephemerality | an ephemeral identity lapses `ephemeral_seconds` after its **last** exchange; the sweeper deletes its authenticators and stamps `retired_at` on its seats. Nothing it owned is deleted, and retirement takes effect within one sweep interval, not instantly. |
| the passphrase (§1a) | optional on both token kinds, and recommended: the console pre-checks it. It is a second secret carried by a second channel, not a permission — it gates REDEMPTION of a token, never what the resulting credential may do. Missing or wrong is 401 without spending the token; five wrong tries destroy it. |

Proof: `cluster/pkg/api/invitations_test.go`
(`TestInvitationEnrollment`, `TestInvitationSponsorReadOnly`) and the new
rows in `permissions_matrix_test.go`; on a live rig, an identity smoke
test that is not in this repository.

### 5.3 Applications (2026-09-13, RFC-0019, additive)

An **application** is an identity of kind `application` seated only in the reserved `_cluster` tenant; it holds no tenant seat and never an admin seat. Its **application keys** are `public_key` authenticators whose capabilities are the cluster-seat **scopes** and nothing else. It changes no rule above; it adds a fourth actor at the cluster plane.

| Route | Rule | Code |
|---|---|---|
| `POST /api/v1/tenant/members?tenant=_cluster` (seat an application), its enrollment URL, its keys, its revocation | the operator (`X-Cluster-Token`) only; a tenant admin never reaches `_cluster`; an invitation never targets it | `handleMembers`, `handleEnrollTokens`, `handleAuthenticators`, `mintInvitation` |
| a mint on an application (`enroll-tokens`, `authenticators`) | caps ⊆ {`tenant.create`, `tenant.read`, `member.create`, `enroll.mint`}; empty = all four; `read`/`write`/`own`/`manage` refused; api keys refused | `applicationKeyCaps` |
| `POST /auth/token {assertion, tenant: "_cluster"}` | the application's live key; `(sub, nonce)` accepted once per skew window (every kind); the result is an operator token: `tenant: _cluster`, `kind: application`, `is_admin: false`, `caps` = the key's scopes | `handleToken`, `verifyAssertion` |
| `POST /api/v1/cluster/tenants` | operator, or a cluster seat with `tenant.create`; the tenant records the seat; the first admin may have no password, and must have none when the identity exists already (409 `existing_identity_password`, and no tenant is made) | `authorizeClusterScope`, `createTenant` |
| `GET /api/v1/cluster/tenants` | operator: all; a cluster seat with `tenant.read`: only the tenants it created unless it holds `manage`; `_cluster` in neither | `listTenants` |
| `POST /api/v1/tenant/members?tenant=<t>`, `POST .../enroll-tokens`, `POST .../invitations`, and their `GET`s | a cluster seat: `member.create` / `enroll.mint` / `tenant.read`, and `<t>` must be a tenant it created (`manage` lifts that); `?tenant=_cluster` refused; **every other tenant route is 403** for a cluster seat (a closed table) | `clusterSeatActor`, `clusterSeatRoutes`, `confinedTenant` |
| every other `/api/v1/cluster/*` route (nodes, groups, cordon, evict, promote, register, heartbeat, namespaces across tenants) | operator, or a cluster seat holding `write` or `manage`; an application holds neither → 403 | `authorizeCluster` |
| `DELETE /api/v1/tenant/members/<app>?tenant=_cluster` | retire (keys **and unused enrollment tokens** deleted, seat kept, tenant links kept), IDEMPOTENT — a repeat answers 200 `already_revoked` and writes nothing; add `?purge=true` to remove the retired seat, refused 409 on a live seat, 409 `tenants_still_linked` while any tenant it created still exists (delete those first — otherwise ON DELETE SET NULL would turn them into operator tenants, and the rules that keep them to their application would stop), and 400 on any seat that is not an application (2026-09-13 release review, F6; round three review) | `removeMember`, `revokeApplication`, `purgeApplication`, `RetireMembership` |
| `DELETE /api/v1/cluster/tenants/<slug>` | operator, or a cluster seat holding `manage` SPECIFICALLY — `write` alone (the node plane's own floor) never destroys a tenant; `_cluster` never (I-6) | `authorizeClusterScope` (with `auth.CapManage`), `handleTenantDelete` |
| `PATCH /api/v1/cluster/tenants/{slug}` `{display_name}` | scope `tenant.create`; the operator on any tenant, an application only on one it created (D-A3); `_cluster` refused to everyone, the operator included; the slug never changes and nothing else on the record is touched; empty or >200 chars is 400; renaming to the stored value is 200, and display names are not unique so there is no 409 | `handleTenantRename`, `confinedTenantSlug`, `RenameTenant` |
| a cluster seat on the namespace plane (create, enrich, find, ticket, query routing) | 403 — the reserved `_cluster` row holds seats, never namespace data, so a cluster bearer is never a tenant there even when its key carries the literal `read`/`write`/`manage` words | `refuseClusterSeatAsNamespaceTenant`, `handleTicket`, `WithQueryResolver` |
| a request carrying both `X-Cluster-Token` and a bearer | resolved on the header, which must be valid; a junk header is a refusal, never a fall-through to the bearer as the operator | `operatorActor`, `TestClusterTokenHeaderNeverPromotesABearer` |
| a cluster seat naming an EXISTING identity (seat, mint, sponsor) | an application (a cluster seat without `manage`): the identity must be one it created — `created_by`, which an invitation the application minted now copies onto whoever redeems it — **and** seated nowhere but in tenants it created (D-A6, F1); a cluster seat holding `manage` and the operator are not narrowed. 403 is decided BEFORE the kind check, so a refusal never reveals an existing identity's kind | `memberOf`, `ensureIdentity`, `applicationMayNameIdentity`, `actor.confinedApplication`, `RedeemInvitation` |
| any credential at `POST /auth/token` | signs in only to the tenant where it was made (§1b, `minted_in_tenant_id`): into `_cluster` only if made through `?tenant=_cluster` (a password carries `read` there unless the seat is admin), and never from one tenant of an application into another. Deleting a tenant DELETES the credentials made in it (`minted_in_tenant_id` is ON DELETE CASCADE, round three review) | `credentialActsIn`, `exchangeCaps`, `schema.sql` |
| `POST /api/v1/tenant/members {username, kind?, password?, is_admin?, create_only?}` | `create_only: true` REFUSES (409 `identity_exists`) when the username already names an identity anywhere, instead of the default reuse — an application that mints its own agents' usernames can then tell "seat my own agent again" apart from a collision with another organization's machine. Checked before naming and kind; the refusal carries no other detail about the identity, and discloses nothing D-A6's own 403-vs-200 did not already. A `password` for an identity that exists is refused too (409 `existing_identity_password`), after the naming rule (403) and the kind check, with one text whatever seats the identity has | `handleMembers`, `ensureIdentity` |
| `POST /api/v1/cluster/namespaces` naming an EXISTING namespace | never a takeover (round three review): a bearer that may read the namespace's record (the record route's own walls) gets 200 with the record unchanged; every other bearer gets 403 — another tenant, a pin with no tenant, and a member of the same tenant with no path to the record; an application-created namespace is 403 to every bearer; the operator's create is idempotent rather than a restamp. The full rule, in order, is in §5.1 | `reuseExistingNamespace`, `handleNamespaceCreate` |
| the three cluster doors | absent or invalid credential → 401; a valid cluster seat lacking the capability → 403 | `authorizeCluster`, `authorizeClusterScope` |
| `DELETE …/members/<app>?tenant=_cluster&purge=<bool>` | `purge` parsed as a boolean; unparseable → 400; PRESENT BUT EMPTY (`?purge=`) → 400 too, never read as absent; repeated (`?purge=true&purge=false`) → the FIRST value decides; absent → revoke (idempotent); `true` on a live application → 409; on any non-application seat → 400 | `removeMember`, `purgeFlag` |

Proof: `cluster/pkg/api/applications_test.go`, the application rows of `permissions_matrix_test.go`, and the applications chapter of the identity smoke test (not in this repository).

#### 5.3.1 The seven routes of RFC-0019 §15 (D-A8)

*Status: built ([RFC-0019 §15](../rfcs/cluster/RFC-0019-applications-and-application-keys.md)).*

Seven rows join the closed `clusterSeatRoutes` table so an application can manage the agents it seated in the tenants it created. No new scope: each reuses one of D-A2's four. Every username named on any of them passes D-A6 (`memberOf` / `selfOrAdmin` run `applicationMayNameIdentity`). A name the application did not create answers `404 unknown identity`, the same text as a name that does not exist. A tenant this application did not create answers `404 unknown tenant`, the same text as a tenant that does not exist. `clusterScopeFor` keys the table on `r.Pattern` (the registered mux pattern), not `r.URL.Path`, so the rows with a path variable match and a request that reached a handler unrouted fails closed.

| Route | Rule | Code |
|---|---|---|
| `DELETE /api/v1/tenant/members/{name}?tenant=<t>` | scope `member.create`; 200 `{"removed"}`; 404 `unknown identity` when the name does not exist, when the identity holds no seat here, and when this application may not name it. Removing the seat cascades its grants in `<t>` and now also deletes the credentials minted in `<t>` for that identity; the identity row and its seats elsewhere survive. This caller does not get 409 `last_admin`, including when the seat is the last administrator who can sign in. A following `POST /api/v1/tenant/members?tenant=<t>` can seat another administrator. The operator on the same tenant still gets 409 `last_admin` | `handleMember`, `removeOrdinaryMember`, `RemoveMembership` |
| `GET /api/v1/tenant/authenticators?tenant=<t>&username=<u>` | scope `tenant.read`; the existing listing shape (`id`, `kind`, `alg`, `caps`, `key_prefix`, `fingerprint`, `label`, `created_at`, `expires_at`, `last_used_at`) | `handleAuthenticators`, `tenantAdminPower` |
| `POST /api/v1/tenant/authenticators?tenant=<t>` | scope `enroll.mint`; body `{username, kind: "public_key", public_key, alg?, label?, caps?, expires_days?}`; `caps` narrow inside the tenant vocabulary (`read`/`write`/`own`) and the four scope names are refused there; stamped `minted_in_tenant_id = <t>` (§1b); 409 on a key already registered anywhere | `handleAuthenticators`, `normalizeCaps`, `mintedInTenant`, `uq_authenticator_material` |
| `DELETE /api/v1/tenant/authenticators/{id}?tenant=<t>&username=<u>` | scope `enroll.mint`; 200 `{"revoked"}` | `handleAuthenticatorDelete` |
| `GET /api/v1/tenant/grants?tenant=<t>[&namespace][&username]` | scope `tenant.read`; answers the tenant's grants (not `grantsOnMine`), with the filters narrowing inside that | `handleGrants`, `tenantAdminPower` |
| `POST /api/v1/tenant/grants?tenant=<t>` | scope `member.create`; body `{username, namespace, access}` with `access` read, write, or none; the namespace must be owned by `<t>` (404 otherwise); the grantee passes D-A6. A request with the field `kinds` is refused (403): an application cannot set kinds (§5.7) | `handleGrants`, `NamespaceOwner`, `mayGrantKinds` |
| `DELETE /api/v1/tenant/grants?tenant=<t>&username=<u>&namespace=<ns>` | scope `member.create` | `handleGrants` |
| a confined cluster seat acting inside a tenant it created | counts as that tenant's admin for these routes — one predicate `tenantAdminPower` = operator, or an admin seat holding `manage`, or a cluster seat — reached only after `clusterScopeFor` named the scope and `confinedTenant` proved the tenant. D-A6 still bounds *whom* it may name | `tenantAdminPower`, `selfOrAdmin`, `handleGrants` |
| still closed to a cluster seat | `PATCH /api/v1/tenant/members/{name}`, `POST …/members/{name}/password`, `GET …/graph`, `GET …/sessions`, every `/api/v1/cluster/namespaces*` route, and anything with `?tenant=_cluster`. `?purge=` needs no new rule: it is already 400 on a non-application seat, and `_cluster` is refused here, so an application seat is unreachable | `clusterSeatRoutes`, `confinedTenant`, `removeMember` |

#### 5.3.2 Find answers what a ticket would, and member CORS is application-owned (D-A9, D-A10)

*Status: built ([RFC-0019 §15](../rfcs/cluster/RFC-0019-applications-and-application-keys.md); D-A9 amended 2026-09-13 — the origin list moved from a single operator knob to each application's own, managed grant list).*

| Route | Rule | Code |
|---|---|---|
| `GET /api/v1/cluster/namespaces?q=` | the operator and any seat with `is_admin` keep the whole tenant wall; every other seat sees only what `handleTicket` would mint it a ticket for — the pin it owns, an unowned pin, one its effective grant opens (§5.8), or one owned by a seat it sponsors. `?q=` and `?owner=` stay filters INSIDE whichever wall applies, and the narrowing is part of the same `WHERE`, so `limit`/`offset` page the narrowed set (no short pages, and no count that discloses the size of the set the caller cannot see) | `findByName`, `FindByName` (new `viewer` argument), `handleTicket` |
| `GET/PUT /api/v1/cluster/applications/origins[?username=<app>]` | an application's OWN CORS origin allowlist, on its own identity row — not a single operator-wide knob. Any LIVE application seat manages its own list with no scope spent (naming another application's username is 403); the operator must name `?username=` and may name any application. `PUT` replaces the list wholesale: at most 8 entries, each a plain `scheme://host[:port]` origin (no path/query/fragment/credentials, no wildcard), `https` unless the host is `localhost`/`127.0.0.1`. Every successful `PUT`, and a revoke or purge of an application holding a non-empty list, bumps the cluster-wide settings epoch | `handleApplicationOrigins`, `authorizeApplicationSeat`, `validateApplicationOrigins`, `Store.SetApplicationCORSOrigins`, `Store.BumpSettingsEpoch` |
| CORS on the member data plane | the settings pull hands down the UNION of every live application's own list plus the operator's own `CLUSTER_CORS_ORIGINS` (for the consoles), never blind `Origin` reflection: an allowed origin gets `Access-Control-Allow-Origin`/`Vary`/`Allow-Methods: GET, POST, OPTIONS`/`Allow-Headers: Authorization, Content-Type, X-Statefs-Ticket, X-Statefs-TS, X-Statefs-Nonce, X-Statefs-MAC, X-Durability`/`Expose-Headers`/`Max-Age`, and `OPTIONS` answers 204; any other origin gets no `Access-Control` header and a 403 preflight. An empty union means no header at all. CORS grants nothing on its own — the ticket verifier is untouched, and no cookie is allowed | `node.CORS` (`node/cors.go`), `applySettings` (`node/settings.go`) |
| the tighter, per-request check | on an ordinary (non-preflight) data-plane request carrying a ticket AND an `Origin` header: the origin must be on the union (as above), AND, when the ticket's own `tenant` claim names a tenant an application created, the origin must be in THAT application's list (or the operator's — already folded in) — never another application's, even though both may sit on the cluster-wide union. A tenant no application created (or none registered an origin) falls back to the union alone. Applied on `POST`/`GET /api/v1/state/{ns}` only (see the RFC's own note on the index-read routes) | `Verifier.VerifyRequest` (`pkg/ticket`), `Node.CORSOriginAllowedForTenant` (`node/settings.go`) |
| the settings epoch | a cluster-wide, monotonically non-decreasing counter (`statefs_cluster_settings`, one row) folded into `group_version + epoch` on both `GET .../groups/{id}/settings` and the heartbeat ack, read FRESH on every call (never boot-cached) since an application may change its list at any time | `Store.BumpSettingsEpoch`, `Store.SettingsEpoch`, `Server.applicationCORSSettings`, `Server.currentSettingsEpoch` |

#### 5.3.3 Namespaces an application created (2026-09-14, RFC-0019 §16, D-A11)

*Status: built on `cluster/app-namespaces` ([RFC-0019 §16](../rfcs/cluster/RFC-0019-applications-and-application-keys.md)).*

Four more rows in the closed `clusterSeatRoutes` table, and one new column on the pin row. An application may CREATE a namespace in a tenant it created, and may manage the ones it created — relabel, re-scope, grant, revoke, delete, list. It never reads or writes the data: it holds no ticket and takes no grant on what it creates; the identities it seats do the data work. `created_by_membership_id` is the whole confinement key — stamped once at creation, never changed, NULL for anything an operator or a person created, and no application can touch a NULL-creator namespace even inside its own tenant. `owner_membership_id` stays NULL, so the creation gives no seat data rights.

| Route | Rule | Code |
|---|---|---|
| `POST /api/v1/tenant/namespaces?tenant=<t>` | scope `member.create`; body `{namespace?, display_name, scope}`; pins, stamps `created_by_membership_id` FIRST (the write that claims the name — it lands only where the column is NULL and says whether it landed, so a lost race is a 403 that overwrote nothing), then `tenant_id`, leaving `owner_membership_id` NULL; a name that already exists is never taken over (this application's own, IN THIS TENANT → 200 unchanged; anything else, including its own name under another of its tenants and any NULL-creator namespace → 403); any failure after the claim unpins before answering, except a display-name collision, which leaves the namespace in place; `durability` and `indexes` are operator-only and refused 400 rather than dropped | `handleApplicationNamespaceCreate` |
| `PATCH /api/v1/tenant/namespaces/{ns}?tenant=<t>` | scope `member.create`; body `{display_name?, scope?}`, at least one; scope MERGES (enrich semantics), display name replaces; never touches tenant, owner or creator | `handleApplicationNamespacePatch` |
| `DELETE /api/v1/tenant/namespaces/{ns}?tenant=<t>` | scope `member.create`; the operator teardown itself — fan out to every live member, 502 with per-member outcomes and the pin KEPT on partial failure, unpin only on full success | `handleApplicationNamespaceDelete`, `fanoutDelete` |
| `GET /api/v1/tenant/namespaces?tenant=<t>[&q=][&order=last_append]` | scope `tenant.read`; only namespaces this application created, with the delta-14 activity fields (`head`, `last_append_at`); capped like the tenant namespace list | `handleApplicationNamespaceList`, `NamespacesCreatedBy` |
| the operator on these four routes | 403. It has the full namespace plane at `/api/v1/cluster/namespaces`, and a namespace it created here would carry a NULL creator that no application could then manage | the same four handlers |
| grants on an application-created namespace | already allowed before this amendment and unchanged by it: `tenantAdminPower` counts a confined cluster seat as its tenant's admin, and the grant POST requires only that the namespace's `tenant_id` match the acting tenant. Nothing is widened. Note the shape honestly: an application CAN grant a namespace it did not create when that namespace sits in a tenant it created (an operator-made pin, say) — the creator key confines lifecycle, the tenant wall bounds sharing | `tenantAdminPower`, `handleGrants` |
| `GET /auth/ticket?ns=<ns>` on a namespace with a creator | grant-gated for every non-admin seat although `owner_membership_id` is NULL — an application-created namespace is ownerless by design, and without this an ownerless pin would be tenant-wide, so the application's grants would decide nothing. An ownerless pin with NO creator (operator-made) stays tenant-wide as before | `handleTicket`, `NamespaceCreator` |
| `GET /api/v1/cluster/namespaces?q=` and `?scope=` on a namespace with a creator | both searches take the D-A10 viewer narrowing, so they keep answering exactly what a ticket would: a non-admin seat sees an application-created namespace only with an effective grant (§5.8) or by sponsorship, never merely because it is unowned | `FindByName` / `FindByScope` viewer clause, `searchViewer` |
| `GET /api/v1/cluster/namespaces/{ns}` (the record) | same rule, through the third door — and a narrowing beyond applications: a seat with no grant on a namespace another member owns no longer reads its display name, scope and placement either. Ownership is read from the identity store, the same source `handleTicket` reads. A sponsor with `sponsor_access` `read` or `own` sees the record, not while the namespace is in the trash. In the trash a read sponsor gets 404. A sponsor with `own` still sees it. A seat that does not own it, does not sponsor the owner, and holds no grant gets 404. The columns route and the index detail route use the same check. Since 2026-12-19 the record, its columns (`…/{ns}/columns`) and its index detail (`…/{ns}/indexes`) also need the `read` capability on a bearer, as a read ticket does: a key minted with `manage` or `write` alone gets 403 `this credential lacks the read capability`. The operator (the cluster token, or a `_cluster` seat holding `manage`) and the read token are unchanged | `metaVisibleTo`, `namespaceNeedsGrant`, `namespaceReadableByBearer`, `bearerMayRead` |
| `scope.tenant` on the application routes | a scope may not name another tenant (400); the server stamps this tenant's slug on create and PATCH. `bearerOwnsNamespace`, the record route AND the `?scope=` search read the pin's `tenant_id` column, never the scope blob — otherwise a namespace whose scope merely SAID another tenant was listed to, and lifecycle-managed by, that tenant's admin | `scopeTenantMatches`, `scopeWithTenant`, `bearerOwnsNamespace`, `searchViewer` |
| a create that loses the ownership claim | leaves the winner's record entirely alone, scope included: the claim runs BEFORE the scope is written, so a losing create cannot replace the scope of a pin it does not own (which would drop the namespace out of its own tenant's `?scope=` discovery). A claim that fails to RUN unpins and answers 500 rather than 200 | `handleNamespaceCreate`, `stampOwnership` |
| deleting a namespace | the sweep removes that namespace's direct grants. A direct grant also stores the pin's incarnation. A grant from an earlier life gives nothing, including when the sweep did not run. A name created later does not reopen to the old grantees | `tearDownNamespace`, `DeleteGrantsForNamespace`, `statefs_grant.incarnation` |

Proof: `cluster/pkg/api/appnamespaces_test.go` (driven through the real mux) and an app-namespaces smoke test that is not in this repository.

#### 5.3.4 act_as — delegation as a grant on the seat (2026-09-14, RFC-0019 §17, D-A12)

*Status: built on `cluster/act-as` ([RFC-0019 §17](../rfcs/cluster/RFC-0019-applications-and-application-keys.md)).*

An application may act on behalf of an identity it manages, and gets exactly that identity's caps and grants. The power to do so is a GRANT on the application's own `_cluster` seat — the first permission in statefs that lives on a seat rather than on a credential, because a capability baked into a key cannot be withdrawn without destroying the key. Off by default, operator-only, read fresh from the row on every exchange.

| Route | Rule | Code |
|---|---|---|
| `PATCH /api/v1/tenant/members/{app}?tenant=_cluster` `{"act_as": true\|false}` | the OPERATOR alone (never a tenant admin, never the application itself), `_cluster` only, and only on a seat whose kind is `application`. A body naming both `is_admin` and `act_as` is 400 — one decision per call keeps the audit line unambiguous | `setMemberActAs`, `SetMembershipActAs` |
| `POST /auth/token` `{assertion, tenant, act_as, caps?, admin?}` | refusals in order: not an assertion → 400; not an application on its own `_cluster` seat → 403; seat lacks the grant → 403; no tenant → 400; `_cluster` → 403; an unknown slug → 404; a tenant it did not create → 403 (so tenant EXISTENCE is visible to an application holding the grant, as on every other confined route — the target identity is what the order protects); target not created-or-invited by it, or seated outside its tenants → 403 with the SAME wording as an unknown username; no live seat in that tenant → 404. `caps` narrows only, from the ordinary `read`/`write`/`own` ceiling — `manage` is reachable only by asking `admin:true` on a seat that holds it, and that ask is refused on a seat that does not; an assertion carrying `manage` is refused outright; TTL 15 minutes | `exchangeActAs`, `confinedTenantSlug`, `applicationMayNameIdentity`, `narrowCaps` |
| what the acting token carries | the TARGET's `sub`/`identity`/`kind`/`tenant`/`membership`/`caps`, plus `act` and `act_membership` naming the application. Both ride into every ticket and into the token-issue row (with the application's NAME, so a purge cannot empty it). They change no authorization decision — the subject's grants are the only thing that opens a namespace | `auth.Identity.Claims`, `handleTicket`, `RecordTokenIssue` |
| chaining | impossible by construction: an act_as token is a JWT, and only an assertion may act_as | `exchangeActAs` step 1 |
| revoking | the next exchange is refused at once; a token already minted lives to its TTL (the standing revocation lag), and with `own` in its caps it can mint the target a durable key of its own before it expires — not a new power (an application holding `enroll.mint` can already do that directly), but the reason a background job should narrow with `caps` | `SetMembershipActAs`, `exchangeActAs` step 3 |

Proof: `cluster/pkg/api/actas_test.go` (real mux), `cluster/pkg/postgres/actas_test.go` (live Postgres), and an act_as smoke test that is not in this repository.

#### 5.3.5 A signature-verify route on the directory (2026-09-18, RFC-0019 §18)

*Status: merged 2026-09-18; released in v0.5.27 on 2026-09-18. Registered as D-A13; it is a new row in the closed application route table.*

An application needs to check that a message was signed by one of an identity's LIVE registered keys, without holding its own copy of the directory's key-liveness rules (a revoked row deleted, `expires_at`, the seat's `retired_at`, and the credential's home, §1b) — copying those rules into the caller would mean the caller's cache of them lags the directory's own.

"Live" here means exactly what `/auth/token` means by it, on the same key: the two doors share every rule or they drift. Three of the four already fall out of the code the route reuses — a revoked key's row is gone, an expired key fails `PublicKeysOf`'s `expires_at` test, and a retired seat never gets past `memberOf`. The fourth is the credential's home (§1b): a key minted in another tenant never exchanges into this seat, so `verifyLiveSignature` applies `credentialActsIn` — the very predicate the exchange applies — per key. Without it the route would answer `valid:true` about a key statefs itself would refuse at `/auth/token` for that tenant, for an identity seated in two tenants at once.

| Route | Rule | Code |
|---|---|---|
| `POST /api/v1/tenant/authenticators/verify?tenant=<slug>` `{username, message, signature}` | one new row in the closed `clusterSeatRoutes` table, scope `tenant.read` (a read: it decides nothing about the key, only answers yes/no). Who may call: the operator, a tenant admin seat holding `manage`, or a confined application holding `tenant.read` in a tenant it created — `tenantActor(true)` is exactly `tenantAdminPower`'s rule for the two non-cluster-seat branches; an ordinary member (`own` included) is refused 403 before anything about the named identity is revealed. `username` names another member exactly as `handleAuthenticators` does: `memberOf` runs D-A6 (`applicationMayNameIdentity`) and the live-seat check (`liveSeatOnly`) in the one place every other route naming a member already runs them — a retired seat answers "no live seat" (404), same as D-A3 confining `?tenant=` to a tenant the application created. `message` and `signature` are each base64, accepted in EITHER `base64.RawURLEncoding` (an assertion's own two halves, `pkg/assertion.Sign`, unchanged) or `base64.StdEncoding` (the encoding `POST /api/v1/tenant/authenticators`'s `public_key` already expects) — `decodeBase64Either` tries the first, falls back to the second; a value that decodes under neither is 400. The body is read through an 8 KiB `http.MaxBytesReader`; the decoded message is capped at 4096 bytes; the decoded signature must be exactly 64 bytes (`ed25519.SignatureSize`, the only alg this route verifies) — missing fields, bad base64, an oversized message, and a signature of any other length are all 400, each decided from the request alone and before the named identity is looked at, so none of them is an oracle. The answer is `{"valid": true, "authenticator_id": "<id>", "alg": "<the matched key's own alg>"}` when the signature verifies under ANY key of that identity that is live FOR THIS SEAT (expiry, revocation, and its home, §1b — a key of another `alg` is skipped, never verified as ed25519), `{"valid": false}` otherwise — a wrong signature, an expired key, a revoked key, a key minted in another tenant, and no public keys at all are indistinguishable, byte for byte and status for status; 404 is reserved for "no live seat named that in this tenant". It verifies bytes only: no audience, timestamp or nonce semantics (that is `auth.VerifyAssertion`'s job for the credential EXCHANGE) — replay, if the caller needs any, is the caller's own job. It never touches `last_used_at` (that column means "exchanged at statefs"), and its one log line (`s.log.Info("signature verified", ...)`) carries the caller's username, the tenant slug, the named username, and the boolean result — never the message or the signature | `handleVerify`, `verifyLiveSignature`, `decodeBase64Either`, `credentialActsIn`, `PublicKeysOf`, `memberOf` |

A cluster seat holding `manage` — the RFC-0015 operator seat, not an application — reaches this route in any tenant, because `manage` implies every RFC-0019 scope on a cluster seat (`auth.Identity.Can`) and lifts D-A3's confinement (`confinedTenantSlug`). That is the standing rule everywhere, not something this route widens.

Proof: `cluster/pkg/api/verify_test.go` (real mux) and the verify row of `permissions_matrix_test.go`.

### 5.4 Moving namespaces between tenants (2026-09-19)

*Status: merged commit `70e4509a`, released in v0.5.29 on 2026-09-19.*

Three routes: `POST /api/v1/cluster/namespaces/move` (dry run by default), `POST /api/v1/cluster/namespaces/move/{id}/reverse`, and `GET /api/v1/cluster/namespaces/moves` (the console's history). All three rewrite or read who may reach a namespace's data in bulk — the most privilege-changing thing this file describes — so they sit behind a gate of their own, not `authorizeCluster`.

**Who may call them: the operator console alone, by its own credential.** Problem: these routes re-tenant namespaces in bulk, so a shared credential must not reach them. Decision (2026-09-19): only the operator console may call them. The operator's console sign-in (user name and password) has the highest operator privilege and **is** the credential; there is no second, per-person sign-in behind it.

That is why the gate (`authorizeConsole`, `cluster/pkg/api/server.go`) is a credential of its own — `X-Console-Token`, compared in constant time — rather than `authorizeCluster` (every other operator route under `/api/v1/cluster/namespaces`) or any acting-token/bearer check:

- `authorizeCluster` admits the **shared** cluster credential, held by every member pod and the query pod (ledger SR-1) and injected by the console's own nginx on **every** proxied call regardless of route — the very artifact a route that re-tenants namespaces in bulk must not trust. `authorizeConsole` never accepts it: presented alone, it is refused (`403 console_only`), not silently treated as "no credential."
- A cluster token presented **alongside** a valid `X-Console-Token` (which is what every real proxied call looks like) does not matter either way — the console token alone decides.
- There is no per-operator identity to check a bearer against: the console's sign-in is one shared operator credential, not individual accounts, so `moved_by`/`reversed_by` and the log lines all record the literal `"console"`, never a username. An optional free-text `note` (≤200 characters) rides on the request and is stored on the audit rows, so a human "who/why" survives without an acting identity.
- **Fail closed, not open.** An unset or shorter-than-32-character `CONSOLE_TOKEN` answers `503 {"code":"console_credential_unset"}` on all three routes — a deployment that never configured a console credential has simply not turned the feature on; it never falls back to "anyone may call this."
- **The directory validates the token itself.** A caller that reaches the directory service directly (bypassing the console's nginx entirely) can set `X-Console-Token` by hand — that is safe only because the value is a real secret the directory compares in constant time, exactly as `authorizeCluster` already trusts `X-Cluster-Token` the same way. Nothing about network topology is load-bearing here.
- The credential itself is provisioned as a Kubernetes Secret and reaches both the directory and console containers via `secretKeyRef` — **never** as a Helm value (a release's values live in a Secret Helm itself manages, and `helm get values` hands them back to anyone who can read release secrets). See `deploy/charts/statefs-directory/values.yaml`'s `consoleCredential`.
- Deliberately **not** in `clusterSeatRoutes` (`identity.go`) — an application reaches these three routes through no door at all, proven by `TestNamespaceMoveConsoleGate`.

**The console's CSRF defence (SR-27) is built** (`ui/nginx.conf.template`): the console's nginx refuses any cross-site request to `/api/` before it reaches the proxy, so a foreign page cannot make the operator's own browser spend this credential. That is a property of the console, not of these three routes — a caller reaching the directory directly still needs the token itself.

The move itself, once inside the gate: a dry run and a real run share ONE planner (`postgres.Store.MoveNamespaces`) so they cannot disagree (I-3); a real run is all-or-nothing (I-4) and reversible while the source tenant's seats exist (I-5); nothing here bumps the settings epoch. The allowed kinds stay on the namespace, and each grant that moves keeps its kinds (§5.7). When two grants land on one seat, `write` wins over `read` and over `none`. `none` and `read`, in either order, store `none`. A team grant does not move. The move removes it, and only a reversal of that move restores it (§5.8). `DELETE /api/v1/tenant/members/{name}` now refuses to remove a seat that still owns namespaces (`seat_owns_namespaces`, 409) for every caller of that route, operator included.

**The operator console's combined namespace/group listing** (a separate, smaller addition ahead of the move UI itself): `GET /api/v1/cluster/namespaces` already answers a tenant seat's own search (D-A10, unchanged); a TRUE operator credential (the cluster token, or a `_cluster` seat holding `manage`) naming `?tenant=` and/or `?group=` gets ONE query combining tenant, group (`node_id`), a name/scope search, an owner filter, and a total count (`ScopeStore.FindNamespaces`) — capped at 500 rows a page. This listing stays on the pre-existing `authorizeRead` gate (it is a read, and it answers less than the move itself ever could); only the three move routes above take `authorizeConsole`.

Proof: `cluster/pkg/api/namespacemove_test.go` (`TestNamespaceMoveConsoleGate`, `TestNamespaceMoveDryRunMatchesRun`, `TestNamespaceMoveRefusals`, `TestNamespaceMoveReverse`, `TestNamespaceMoveConcurrent`, `TestSeatRemovalRefusesWhileOwningNamespaces`) and `cluster/pkg/api/namespacelist_test.go` (`TestFindNamespacesOperatorCombinesFilters`).

### 5.5 Index visibility (console indexes tab, 2026-09-19)

*Status: built, released in v0.5.31.*

Indexes (hash, btree, vector) are declared per namespace (§3 of RFC-0018) and built member-side, but nothing showed either fact to an operator. Two additions, both **read-only** — no declare/drop control lives here, that stays `PATCH /api/v1/cluster/namespaces/{ns}/indexes` (§0's write plane):

- **The combined listing (§ above) now carries a compact per-row summary**, `index_summary` (`{declared, worst_state, built_through?, behind?, reporting, members}`, omitted when nothing is declared). Computed by `Server.attachIndexSummaries` (`cluster/pkg/api/indexes.go`) AFTER `FindNamespaces` answers a page, batched at one `InstancesByGroup` call per DISTINCT `node_id` in that page — never once per namespace, so a page of 100 namespaces spanning 4 groups costs 4 lookups, not 100, and a page where nothing declares an index costs none. A row with an empty or unknown `node_id`, or a group lookup that errors, degrades that row to "unreported" rather than failing the page. Same gate as the listing itself (unchanged by this addition). Measured cost of the Go-side join on a 500-row page over a group of 8 members each carrying 64 namespaces' heartbeat detail: 0.79 ms → 1.12 ms, ~2 extra allocations per row (`BenchmarkNamespaceListingWithIndexSummaries`); the store round trip it adds is one indexed SELECT per distinct group.

- **`GET /api/v1/cluster/namespaces/{ns}/indexes`** — the per-namespace detail: the declaration (name, column, type, and the vector-only dimensions/metric/model when present) joined with EVERY group member's report for it, the namespace's head, and a per-member `behind`. Unlike the listing summary and `index_state`'s own readiness aggregate, this route does **not** drop DEAD members — an operator opening the panel is often trying to understand exactly why a group looks unhealthy, and a dead member's own staleness is part of that picture (its `status` says so).

  Gate (`handleNamespaceIndexesDetail`, `cluster/pkg/api/indexes.go`): `authorizeRead` first (no credential at all → 401, exactly as the listing). Then:

  | Caller | Answer |
  |---|---|
  | the operator (`isOperatorCaller`: the cluster token, or a `_cluster` bearer holding `manage`) | 200, the full detail |
  | a tenant bearer (`isTenantBearer`) that may read the namespace's record (`namespaceReadableByBearer`: the same walls as `GET /api/v1/cluster/namespaces/{ns}` — the scope wall, then `metaVisibleTo`) | 200, without each member's fleet-wide namespace counts (`redactFleetCounts`), which describe other tenants' data |
  | a tenant bearer whose credential lacks `read` (for example a key minted with `manage` or `write` alone) | 403 `this credential lacks the read capability` (`bearerMayRead`), as for a read ticket |
  | a tenant bearer that may not read the record, or a namespace that does not exist | 404 `namespace not pinned` |
  | anything else (the read token, the service token, a `_cluster` seat without `manage`) | 403 `operator credential required` |

  So the route is not operator-only: it follows the record wall, as §5.3.3 says. The home portal's Indexes panel reads it with the user's own bearer. Deliberately **not** `authorizeConsole` (§5.4): this is a read on the SAME plane as every other `/api/v1/cluster/namespaces` route, not the console-credential-only bulk-move surface.

  **The read-only cluster token (`CLUSTER_READ_TOKEN`) does NOT reach this route**, and that is the consistent answer rather than an oversight: it passes `authorizeRead` and is then refused, because it is neither the operator nor a tenant bearer. The same happens on the operator LISTING (presenting it with `?tenant=` never reaches `findNamespacesOperator`; the caller falls through to the tenant-shaped search). This route was reviewed again as part of §5.6 (SR-30) and deliberately left as is: dashboards that hold the read token still don't reach it, because the operator's answer names every member of every group holding a namespace — operator detail, not the aggregate a dashboard needs. If a dashboard ever needs index state, the right move is an aggregate on the telemetry plane, not widening this gate.

### 5.6 The operator read plane — routes that don't narrow by tenant (SR-30, 2026-09-20)

*Status: fixed by commit `3b0f6dd7`, released in v0.5.32 on 2026-09-21; unit-tested and checked on the kind rig with a tenant key.*

`authorizeRead` (§2) admits the read token, the service token, OR **any authenticated tenant bearer** — correct only when the handler narrows its answer to the caller's own tenant afterward, the way `handleNamespaceMeta` and `handleNamespaceFind` do. An endpoint audit (following SR-29) found eleven routes on `authorizeRead` that narrow by **nothing**: they answer the same body to every caller that gets past the gate, so any signed-in tenant identity — an ordinary member, a tenant admin, or an application — could read operator-only, cross-tenant material:

| Route | Handler | What it discloses |
|---|---|---|
| `GET /api/v1/cluster/groups/{id}/instances` | `handleGroupInstances` (`groups.go`) | the whole `[]cluster.Instance` for the group: per-namespace marks, sizes, index state for EVERY tenant sharing it, internal addresses, S3 tier detail |
| `GET /api/v1/cluster/groups/{id}/namespaces` | `handleGroupNamespaces` (`groups.go`) | every namespace on the group: display name, tags, TENANT SLUG, row/byte counts |
| `GET /api/v1/cluster/groups/{id}/terms`, `.../terms/{term}` | `handleTermRecords`, `handleTermRecord` (`groups.go`) | promotion marks keyed by every namespace on the group |
| `GET /api/v1/cluster/events` | `handleEvents` (`server.go`) | free-text events naming other tenants' namespaces |
| `GET /api/v1/cluster/nodes`, `.../nodes/{id}`, `.../stats`, `.../metrics`, `.../telemetry/history`, `.../info` | `handleNodes`, `handleNodeDetail`, `handleStats`, `handleMetrics`, `handleTelemetryHistory`, `handleInfo` (`server.go`) | fleet topology, internal URLs, per-member telemetry, the store's table list |

**The fix** is a new gate beside `authorizeRead`, `authorizeOperatorRead` (`server.go`), moved onto all eleven routes above (nothing else about their bodies changed):

1. the cluster token, or a `_cluster` seat holding `manage` (`isOperatorCaller`) → allow;
2. the read token (`CLUSTER_READ_TOKEN`), or the service token → allow;
3. any OTHER bearer (a tenant member, a tenant admin, an application) → **403 `operator credential required`**, even on a deployment where the read token is not configured — a signed-in tenant is never an operator credential, no matter what it holds;
4. anonymous, with the read token not configured (dev, auth off) → allow, exactly as `authorizeRead` does today;
5. anonymous otherwise → **401**.

`authorizeRead` keeps its bearer-admits-everyone branch for the routes that DO narrow afterward (`handleNamespaceMeta`, `handleNamespaceFind`) and for `requireOperatorRead`'s first step (§5.5) — see that gate's own doc comment in `server.go` for the rule going forward: **a route whose body does not narrow by the caller's tenant belongs on `authorizeOperatorRead`, not on `authorizeRead`.**

`requireOperatorRead` (§5.5) was reviewed and left unchanged rather than folded into `authorizeOperatorRead`: it already refuses the read and service tokens by deliberate prior design (operator detail, not dashboard material), and its one caller — the console's per-namespace index panel — reaches it through `ui/nginx.conf.template`'s `/api/` proxy, which injects `X-Cluster-Token` from `CLUSTER_TOKEN` (the full cluster credential) on every request, never the read token, so nothing that caller does needs the read token to work there.

**Callers checked**: the operator console (`ui/src/api.js`) calls these routes through its nginx, which injects the cluster credential — unaffected. The CLI, `client/client.go` (`Groups`, `GroupInstances`, `GroupNamespaces`) and the query service's directory client all carry the cluster token or the read token, never a bare tenant bearer — unaffected. The tenant console (`user-ui/src`) calls none of these routes. One smoke script (not in this repository) read a group's instance roster through its tenant-scoped SDK client for a replica-comparison step; it now goes through the script's existing `operator()` helper (the cluster credential it already holds for setup) instead.

Proof: `cluster/pkg/api/operatorread_test.go` (`TestOperatorReadRoutes_TenantBearersRefused`) drives the real mux for all eleven routes: an ordinary tenant member, a tenant admin, and an application all get 403; the cluster token, the read token, the service token, and a `_cluster` manage seat all pass; anonymous is 401 with the read token configured and allowed through without one. Failing-without proven by hand: pointing one route (`handleNodes`) back at `authorizeRead` makes the tenant-member/admin/application sub-assertions fail (200 instead of 403).

#### The state vocabulary, and the one word it must not claim

A member reports one of two state strings: `ready` or `building`. `building` means a background build is filling the index over rows that existed before it was declared (`pkg/index/index.go` `StateBuilding`, `pkg/index/build.go`). `Open` replays a small backlog before it returns and leaves a larger one `building` (`pkg/index/build.go`). Each index type's `State()` returns that build status (`pkg/index/point.go`, `pkg/index/vector_index.go`). **There is no `failed`.** A build step that fails is retried, and its error rides on the building state (`pkg/index` `State.Error`: the last failure, kept until a step succeeds; an index that is not building never carries one). A declaration that cannot be opened at all fails the declaration instead of leaving a failed index behind (`pkg/engine` `TestFailedDeclarationLeavesNamespaceWritable`). The detail route offers an operator:

- the member's own word, verbatim (`ready` or `building`). `building` is expected. The index does not answer until the build is ready. It is not an unrecognised state;
- `unreported` — the directory's own synthesis for a member that reported nothing for the pair — with a `reason` (below). `indexStateSeverity` ranks `ready`, then `unreported`, then `building`, then any word this build does not recognise. Silence ranks above `ready` and below `building`, because silence is structurally expected, not alarming; ranking it worst would paint the common case red. `building` ranks above silence because the index does not answer yet;
- the member's `error`, when it sent one, on that same cell. It is how a failed build step is reported. There is no separate `failed` word;
- `behind`, a DERIVED row count, which is the honest form of "still catching up". A vector index's mark advances only when a block seals (`pkg/index/vector_index.go` `onSeal`, `index.mark.Store` at line 318), so a busy vector namespace is legitimately and visibly behind while every member reports `ready`.

`behind` arithmetic: `built_through` is the last POSITION indexed and positions are 0-based (a fresh index sits at -1; five appended rows leave the mark at 4 — `pkg/engine/index_test.go`), while `head` is a row COUNT (`node/loops.go buildHeartbeat`: "Rows == Head: the same number"). So `behind = head - 1 - built_through`, clamped at 0. `head - built_through` would read "behind by 1" forever on a perfectly caught-up index. `behind` is omitted entirely when `head <= 0`: SQL NULL is a repin's "unknown" (`postgres.go`'s `Pin` sets `head = NULL`) and 0 is the pin column's DEFAULT meaning no rise has ever been recorded — neither is a measurement.

#### `unreported` has three reasons, and none of them says the index is missing

The first two come from `indexReportOf`'s discriminator, `Sizes[ns]`, not `Indexes[ns]`, because `buildHeartbeat` fills `Sizes` for exactly the namespaces that made the capped detail list and `Indexes` only for those of them with at least one OPEN index. The third is a report at an older epoch:

| wire `reason` | what is actually true |
| --- | --- |
| `namespace_not_in_heartbeat` | The namespace was not in this member's last heartbeat detail at all. Its index state rides the same `MarksCap`-capped list as `Sizes`/`Marks` (`node/loops.go:388-399`, default 64, the top N **by footprint**), so a small namespace on a member holding thousands can stay silent indefinitely with nothing wrong. The cell carries `reported_namespaces`/`held_namespaces` so a console can say so with numbers. |
| `index_not_open` | The member DID report the namespace and reported no state for this index. `Engine.IndexStates` reports only indexes currently OPEN and "never opens them" (`pkg/engine/index.go:166-184`), so an idle namespace says nothing even when its index is perfectly built on disk. |
| `older_declaration` | The member reported the index at an epoch other than the declaration's (generation plus one). Right after a rebuild, its last heartbeat still describes the index being replaced. The numbers are omitted, so a console does not print that old report as `ready`. |

Silence is never rendered as a claim: `built_through`, `behind` and `epoch` are OMITTED for an unreported cell rather than sent as 0, because a printed 0 reads as a fact. On a report the directory accepts, `epoch` is the declaration's generation plus one (`pkg/index` `buildStatus.state`). A definition that was never rebuilt reports 1. A rebuild raises it, which is what `older_declaration` compares.

**This is a real limit on the feature's main use, not a footnote.** A small search twin on a member that holds many namespaces is exactly the namespace the footprint cap excludes.

Proof: `cluster/pkg/api/indexes_test.go` (`TestNamespaceIndexesDetail_Gate`, `TestNamespaceIndexesDetail_JoinsDeclarationAndMembers`, `TestNamespaceIndexesDetail_NoHeadOmitsBehind`, `TestNamespaceIndexesDetail_UnknownNamespace`, `TestNamespaceIndexesDetail_NoDeclarationIsEmptyArray`, `TestIndexSummary_ListingRow`, `TestIndexSummary_BatchesOnePerGroupAndSurvivesUnknownGroups`, `TestIndexSummary_UnrecognisedStateOutranksSilence`, `TestIndexSummary_NoHeadRecordedOmitsBehind`) driven on the real mux, and `cluster/pkg/postgres/scopes_test.go` (`TestSetIndexesRoundTrip`, `TestFindNamespacesCarriesDeclarationAndHead`) against a real Postgres for the three declaration states (`indexes_json` `NULL` / `'[]'` / a list) and the head the summary keys off.

### 5.7 Allowed kinds (RFC-0035, 2026-12-15)

*Status: the directory, the member, and the two consoles are built. They are not in a public module release yet. The latest public tag is v0.7.1 (2026-12-07). These screens are listed under Unreleased in CHANGELOG.md.*

A namespace can have rules for the `kind` of its rows. The rules have two lists. Each account with write access can write the kinds in `everyone`. An account can write a kind in `by_grant` only when its own grant names that kind. A namespace with no rules accepts all rows.

| Who | Read the rules | Set or remove the rules | Set the kinds of a grant |
|---|---|---|---|
| Operator | yes | yes | yes |
| Tenant administrator with `manage` | yes | yes | yes |
| Tenant administrator with no `manage` | yes, with `read` | no | no |
| Owner of the namespace, or its sponsor | yes | **no** | **no** |
| Account with a grant | yes | no | no |
| Application | yes, on the namespaces that it made | no | no |

- **Why not the owner.** An agent owns the namespaces that it makes. If an owner could set the rules, an agent could give itself each kind.
- **The owner and the administrators also need a grant for a `by_grant` kind.** They can write with no grant, but they then get only the kinds in `everyone`. An administrator can make the grant for their own seat. The directory logs it.
- **A read grant has no kinds.** A change to `read` removes them. An owner who gives `write` again later cannot bring them back.
- **An owner can still change the access of a grant.** A request with no `kinds` field keeps the kinds while the access is `write`. When the owner deletes a grant, its kinds are gone.
- **A kind in a grant that is not in `by_grant` is stored, but it does nothing.** It starts to work when an administrator adds the kind to `by_grant`.
- **`act_as`:** the ticket has the kinds of the identity that the application acts as. If that identity is an administrator and the token has `manage`, the token can set the rules as that administrator. The log also names the application.
- **If the directory cannot read the rules, it makes no write ticket** (500). A ticket with no `kinds` field has no limit, so the directory must not guess.
- **Life of the rules.** They stay through the trash, a restore, a move to another group and a move to another tenant. They go away when the namespace is purged.
- **A change can take some minutes**, because a ticket keeps its kinds until it ends. The limit is the life of a ticket: 5 minutes, if the operator does not change it.

Proof: `cluster/pkg/api/allowedkinds_test.go`, the rows with "kinds" in `TestPermissionMatrix`, `cluster/pkg/postgres/allowedkinds_pg_test.go` on a real Postgres, and `node/cmd/statefs-member/kinds_test.go`.

### 5.8 Teams (RFC-0039)

A team is a named set of seats in one organization. A team grant gives each seat of that team the same access on one namespace.

A direct grant on that seat and namespace wins whole. The team grants are not added to it. Access `none` is a direct grant only. It is no access for that seat. It does not take away access the seat has as owner, as administrator, as sponsor, or on an operator-made pin.

`POST /api/v1/tenant/grants` accepts `access` `none`. The same callers may set it as set `read` or `write`. The door is `own`. `none` grants nothing, so the owner does not need to hold `read` or `write`. `manage` still counts as `own`. A kinds list that is not empty is 400, `a grant of none has no kinds`. An omitted kinds field, or an empty list, stores no kinds. The answer is `{"granted":{"username","namespace","access":"none"}}` with no `kinds` field. The directory logs `grant set` with `access` `none`, and `grant kinds cleared`. The CLI is `statefs grant -n <ns> --to <member> --access none`. Under a team grant, only an administrator with `manage`, or the operator, may set it.

With no direct grant, the team grants combine. Access is `write` if one team grants `write`. Otherwise it is `read`. Kinds come from the `write` team grants only. The order is the team name, then the kinds inside that team. A kind is kept once. A `read` team grant gives no kinds.

The ticket, the namespace record, and the listings use this effective grant. With no team rows, a direct `read` or `write` answers as before. The graph still counts only `read` and `write`. Its edges omit a direct `none` and a team grant that `none` hides. That is also true when the pin is in the trash. Each grant row has `source`: `direct`, or the team name. A direct row has `replaces_team` when it hides a live team grant.

The team routes are on the tenant plane. The bearer is of the organization. Each route asks `TeamManagePolicy`. The first adapter allows the operator and an administrator with `manage`. An administrator with `manage` reaches these routes without `read`. `manage` does not imply `read`. Every other seat needs `read` before the policy is asked. The owner of a namespace may set or remove a team grant on that namespace when the credential holds `own`, up to the other caps the caller holds. `manage` counts as `own`. An administrator with `manage` does not need the word `own`. The policy decides. A seat may read the teams it is in. An application is refused on every team route. A seat cannot add or remove its own membership. A seat the policy refuses gets that refusal. A missing seat or a missing namespace does not change the refusal. An administrator with `manage`, and the operator, still get the store's answer when the team or the namespace is missing.

`GET /api/v1/tenant/teams` lists teams, with `seat_count`, `grant_count`, `seats` and `grants`. No teams is 200 and `"teams": []`. A seat's own list omits a team grant that the seat's direct grant of this life hides, including access `none`. The full list still shows that grant. `POST` makes a team. `PATCH` renames it and answers the stored name. `DELETE` removes it, and its seats and grants. `PUT` and `DELETE` on `/members/{username}` add and remove a seat. `PUT /grants` sets `{namespace, access, kinds?}`. `DELETE /grants?namespace=` removes one grant. A team grant is `read` or `write`. Kinds, when the body has the field, need an administrator with `manage` or the operator. An explicit kinds list, including an empty one, replaces the stored kinds. With no kinds field, the owner of the namespace may set access up to the owner's caps when the credential holds `own`, and a write keeps the stored kinds. A change to read clears them. A sponsor is not that owner. A team name is trimmed and stored in NFC. It cannot be empty, and it cannot be `direct` in any case. A control character or a format character is refused.

When a team grants the namespace, only an administrator with `manage`, or the operator, may change the direct grant. The owner, a sponsor with `own`, and an application get 403. The text names the team. A trashed pin of the same life still counts. A grant from another life does not. With no team grant, today's rules stay. This rule holds only while a team grants the namespace. An owner without `manage` can remove that team grant, then change the direct grant, including a direct `none`, then add the team grant again. That is the same power an owner has when no team grants the namespace. An administrator who must stop an owner needs an organization policy (RFC-0040). This rule does not.

A trashed pin is absent from the effective grant, the count, and the listing. A count matches the listing. The grant list still returns a direct `none` on that pin, and the team row beside it. A direct `read` or `write` on a trashed pin is not a grant-list row. A direct grant stores the pin's incarnation. A grant from an earlier life of that name gives nothing. A stale direct grant does not hide a team grant on the new pin. Unpin, the pending-delete unpin, and the grant sweep delete the team grants with the namespace. A repin to another group gives the direct grants and the team grants of that life the pin's new incarnation. A grant from an earlier life stays on that life. A repin onto the same group changes neither.

A move to another organization removes every team grant on that namespace. The audit row keeps those rows as `team_grants_before`. A reversal of that same move restores a row whose team still exists, and it removes a team grant made in the target organization after the move. A later move back does not restore the old rows.

A sponsor with `read` sees the live namespace record. A sponsor with `own` sees it too. In the trash, a sponsor with `read` does not see the record. The listings show the sponsored namespace.

Proof: `cluster/pkg/cluster/teams_test.go`, `cluster/pkg/cluster/teampolicy_test.go`, `cluster/pkg/api/teams_test.go` (`TestTeamSeatRefusalIsThePolicy`), `cluster/pkg/api/grant_none_test.go` (`TestDirectGrantNone`), `cluster/pkg/api/grant_none_pg_test.go` (`TestRouteSetsDirectNoneOverATeamGrant`), `cluster/pkg/postgres/teams_pg_test.go` (`TestTrashedDirectNoneStaysVisibleToTheGraph`), `cluster/pkg/postgres/teams_life_pg_test.go` (`TestRepinCarriesDirectGrants`, `TestTeamGrantNamesCountsATrashedPin`, `TestSeatTeamListOmitsAHiddenGrant`), `cluster/pkg/postgres/teams_gap_pg_test.go` (`TestStaleDirectGrantGivesNothing`), `cluster/pkg/api/graph_trash_pg_test.go`, and `cluster/pkg/api/repin_grant_pg_test.go`.

## 6. Where it lives (as built)

- Caps: `cluster/pkg/auth/identity.go` (`CapRead/CapWrite/CapOwn/CapManage`,
  `DefaultCaps`, `Identity.Can`); narrowing at mint `identity.go`
  `narrowCaps`; the route's cap `tenantActorCap`.
- Ownership: `namespaces.go` `stampOwnership`, `bearerOwnsNamespace`;
  store `NamespaceOwner` / `SetNamespaceOwner`.
- Grants: `identity.go` `handleGrants`, `ownsNamespace`, `grantsOnMine`;
  store `GrantFor` (the effective grant, §5.8). Minting bound: `withinCaps`.
  Teams: `cluster/pkg/cluster/teams.go` `ResolveGrant`; view
  `statefs_effective_grant`; store `postgres/teams.go` and
  `postgres/teams_write.go`; routes `api/teams.go`; policy
  `cluster/pkg/cluster/teampolicy.go`.
- Allowed kinds: routes, the grant check and the join for the ticket
  `allowedkinds.go`; validation and the join rule
  `cluster/pkg/cluster/allowedkinds.go`; store
  `postgres/allowedkinds.go`; the check on each append
  `node/cmd/statefs-member/kinds.go`.
- Proof: `identity_test.go` `TestOwnCapabilityAndOwnerGrants`;
  `permissions_matrix_test.go` `TestPermissionMatrix`;
  the identity smoke test on a live rig.
- Tickets: `identity.go` `handleTicket`; `pkg/ticket`; member
  `node/cmd/statefs-member/main.go` `verifier.Authorize`.
- Scope wall: `namespaces.go` `scopeContainsClaims`; `authn.go`
  `ClaimsAuthorizer`; `auth.ScopeOf`.
- Namespace move: gate `server.go` `authorizeConsole`; routes
  and request shape `namespacemove.go`; planner/executor/reversal
  `postgres/namespacemove.go` `MoveNamespaces` / `ReverseNamespaceMove` /
  `ListNamespaceMoves`; seat-removal guard `identity.go`
  `removeOrdinaryMember` / store `NamespacesOwnedByCount`; combined
  listing `namespaces.go` `findNamespacesOperator` / store
  `FindNamespaces`.

## 7. How the rules are tested

- `TestMatrixRouteInventory` (`cluster/pkg/api/matrix_full_test.go`) reads every route in `Handler()`. A route with no class fails, so a new route must join the matrix.
- `TestPermissionMatrixFull` runs 27 actors × 8 namespace situations × 44 namespace operations on the in-memory fake, plus the team, seat and name routes for each actor, and two lifecycle sequences (a repin, and a grant change in the trash). Each case is a subtest `actor/situation/op`. An N/A case is in a table with its reason.
- The expected answers come from an oracle (`matrix_oracle_test.go`) written from this document and RFC-0039 §6.3. It calls no production decision function. A line marked `rule from code` records the code where this document is silent.
- On top of the oracle, each case checks isolation: a caller with no path to a namespace gets no 2xx on it, and no answer names it. An access view also names no seat of another tenant, and a namespace view holds exactly the seats that reach the namespace, each with its access.
- `TestPermissionMatrixPostgres` runs the same cases on Postgres, in a database of its own, and asserts that the fake and Postgres agree.
- Run: `cd cluster && go test -race -count=1 -run 'TestMatrix|TestPermissionMatrix(Full|Postgres)' ./pkg/api/`. Set `TEST_PG_DSN` for the Postgres part (see CONTRIBUTING.md).
- The expected answers are also written for people: the permission matrix, generated from these tests, on statefs.io: <https://statefs.io/developers/security/>. Its one data file is [permission-matrix.json](permission-matrix.json), which that page reads from the pinned release. Each cell has the expected answer, the rule text, its citation and its risk group (A to G). The N/A cells have their reason. `TestMatrixExport` writes the file from the oracle. It fails when the committed file does not match the oracle. To write it again: `cd cluster && go test ./pkg/api -run TestMatrixExport -update-matrix`. The file shows expected answers only, not test results.
