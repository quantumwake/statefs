# Permission map: who can do what, and why

Status: **as built**, checked against `main` at `ed78527` (2026-12-18). Section 6 is **planned, not built**.

This page is a picture of the permission and grant structure. The normative text stays in [PERMISSIONS.md](PERMISSIONS.md). If a picture here and PERMISSIONS.md disagree, read the code that the tables cite.

Status words in this page: **built** (code on this branch), **merged** (on `main`), **released** (in a public tag), **planned** (a draft RFC, no code). Today all the code here is merged. Two parts are not in the latest public tag, v0.7.1: allowed kinds (RFC-0035) and the node group inside the ticket with the move lock (RFC-0036). The trash, sponsorship, `act_as` and sponsored credentials are in v0.7.1.

Contents: [1 C0](#1-c0--the-whole-thing-in-one-picture) · [2 Actors](#2-the-actors) · [3 Ticket decision](#3-the-ticket-decision) · [4 Who can change what](#4-who-can-change-what) · [5 Data model](#5-the-data-model) · [6 Planned](#6-planned--not-built) · [7 How to read this](#7-how-to-read-this-and-where-the-rules-live) · [8 Unverified](#8-unverified-claims) · [9 Findings](#9-findings-where-permissionsmd-and-the-code-differ)

## 1. C0 — the whole thing in one picture

A person or an agent signs in. Sign-in proves an identity. The identity holds a seat in an organization. The caller asks the directory for a ticket for one namespace. The directory decides. The member then checks each request and each row against the ticket. The member never looks at seats or grants.

```mermaid
flowchart LR
    A["A person or an agent<br/>signs in with a credential"] --> B["Identity<br/>(who is calling)"]
    B --> C["Seat in an organization<br/>member or admin"]
    C --> D["Asks the directory for a ticket<br/>for ONE namespace"]
    D --> E{"The directory decides:<br/>wall, owner, admin,<br/>sponsor, grant, allowed kinds"}
    E -- "refused" --> F["403 / 404 / 423"]
    E -- "allowed" --> G["Signed ticket<br/>namespace, verbs, expiry,<br/>kinds, group"]
    G --> H["The member checks each request<br/>and each row against the ticket"]
```

Three facts to keep in mind:

- A credential only says who calls. It adds no reach. A key can only narrow what the seat may do (`Identity.Can`, `cluster/pkg/auth/identity.go:139`).
- The directory decides once, when it mints the ticket. The member keeps no rules of its own (`pkg/ticket/verifier.go:67`, `node/cmd/statefs-member/kinds.go:32`).
- The organization (the tenant) is a wall. A ticket for a namespace in another organization is always refused (`cluster/pkg/api/identity.go:4120`).

## 2. The actors

### 2.1 The actors in one table

| Actor | How it proves itself | Caps it holds | What it can reach | Code |
|---|---|---|---|---|
| **Operator** | the cluster token (`X-Cluster-Token`); a separate console token for moves | no seat, no caps: the tenant-plane routes accept it, and `?tenant=` names the organization; the application routes refuse it (403, use the cluster routes, `appnamespaces.go:66`) | every tenant-plane route, in the named organization; never `_cluster` as a namespace tenant; no ticket | `operatorActor` `identity.go:561`; `namespaceWritePlane` `namespaces.go:191`; `authorizeConsole` `server.go:1447` |
| **Break-glass** | static users from the environment (`AuthUsersJSON`); answers `/auth/login` only when there is no identity store | claims without a tenant identity: `IdentityFromClaims` answers `ok=false` | no seat: a tenant-plane route answers 401 (`identity.go:361`); on the namespace routes it is a bearer with scope claims only (`namespaces.go:213`) | `authn.go:36-50`; `auth/identity.go:202-205`; `config.go:22` |
| **Tenant administrator with `manage`** | password (all four caps), or a key minted with `manage` | `read write own manage`, seat `is_admin` | every namespace and the whole tenant plane of its organization | `exchangeCaps` `identity.go:3688`; `tenantAdminPower` `identity.go:774` |
| **Tenant administrator without `manage`** | a key narrowed below `manage` on an admin seat | for example `read write` | still reads and writes every namespace of the organization (the seat decides); none of the tenant plane | `handleTicket` `identity.go:4152`; `tenantActorCap` `identity.go:354` |
| **Owner** | any credential of the seat that created the namespace | `own` for lifecycle and sharing; `read` and `write` for data | what it created (pin `owner_membership_id`) | `bearerOwnsNamespace` `namespaces.go:304`; `namespaceNeedsGrant` `identity.go:3983` |
| **Sponsor** (read or own) | any credential of the seat named as the sponsor of an invited agent or service | its own caps; `own` needed to act as the owner | what the sponsored seat owns: read always, write and lifecycle with `sponsor_access: own`; one level, never backwards | `sponsorAccess` `invitations.go:672`; `sponsorGrant` `invitations.go:697` |
| **Grantee** | any credential of the granted seat | its own caps | one namespace, `read` or `write`, as the grant says | `GrantFor` `postgres/identity.go:1123`; `handleTicket` `identity.go:4163` |
| **Person seat** | password, or a key, or an identity-provider session | per credential | per the relations above; a person is the only kind with a password | `keysOnly` `identity.go:2866` |
| **Agent seat / service seat** | keys only (enrolled key or API key); never a password | per credential | per the relations above; made by invitation, or seated directly by an administrator, with or without `is_admin`; only an application is refused an admin seat (`identity.go:1293-1309`, `:1354`; `schema.sql:221`) | `keysOnly` `identity.go:2866`; `invitations.go` `redeemInvitation` |
| **Application** | its own application key (public key), seated only in `_cluster` | scopes, not caps: `tenant.create tenant.read member.create enroll.mint` | the closed route table `clusterSeatRoutes`, in tenants it created; never a ticket | `identity.go:402-446`; `confinedTenant` `identity.go:502`; `handleTicket` `identity.go:4036` |
| **Application acting as** (`act_as`) | an application assertion, with a grant on the application's seat | the target identity's seat and grants. `is_admin` is false and the caps ceiling is `read write own`, unless the request sends `admin:true` on an admin seat; then `is_admin` is true and the ceiling is all four caps (`identity.go:3600-3625`) | what that identity could reach under that token; the application is named in the ticket for the record only | `exchangeActAs` `identity.go:3483`; `ticket.go:35-44` |

"Kind carries no rights": a person, an agent and a service differ in how they sign in, not in what they may do. The seat and the relation to the namespace decide.

### 2.2 How reach is made

Reach is the seat, narrowed by the credential. A relation to the namespace (owner, sponsor, grantee, admin) decides which namespaces.

```mermaid
flowchart TB
    subgraph credential["Credential (how)"]
        K["caps: read, write, own, manage<br/>narrow only"]
    end
    subgraph seat["Seat (who, per organization)"]
        S["member or admin"]
    end
    subgraph relation["Relation to the namespace (what)"]
        R1["owner"]
        R2["sponsor of the owner"]
        R3["grantee"]
        R4["admin seat"]
        R5["operator-made pin<br/>no owner, no creator"]
    end
    T["Acting token<br/>seat caps AND credential caps"]
    K --> T
    S --> T
    T --> R1
    T --> R2
    T --> R3
    T --> R4
    T --> R5
    R1 --> X["reach: the namespace"]
    R2 --> X
    R3 --> X
    R4 --> X
    R5 --> X
```

Rules in the picture:

- `manage` implies `own` (`auth/identity.go:139`). `manage` does nothing without an admin seat (`identity.go:774`).
- A password carries `read write own` on a member seat, and all four on an admin seat. On a non-admin `_cluster` seat it carries `read` only (`exchangeCaps`, `identity.go:3688`).
- The operator-made pin (no owner and no creator) is the one case where every seat of the organization reaches a namespace without a grant (`namespaceNeedsGrant`, `identity.go:3983`). An application-created pin has no owner but has a creator, so it is never tenant-wide.

### 2.3 Applications and `act_as`

An application has no data rights. It manages tenants, seats, keys and grants through four scopes. It reaches data in one way only: `act_as`.

```mermaid
flowchart LR
    OP["Operator"] -- "seats the application in _cluster<br/>and sets act_as on its seat" --> APP["Application<br/>kind application, key = scopes"]
    APP -- "scopes: create tenants, seat members,<br/>mint enrollment, grant" --> T["Tenants it created"]
    APP -- "act_as assertion" --> X{"Seat holds act_as?<br/>target created or invited by the app?<br/>target seated only in its tenants?"}
    X -- "yes" --> TOK["Token that IS the target identity<br/>15 minutes, caps may only narrow<br/>is_admin false unless admin:true asked"]
    X -- "no assertion, no tenant" --> N4["400"]
    X -- "no grant, not its identity,<br/>or admin asked on a non-admin seat" --> NO["403"]
    X -- "target not seated in that tenant" --> N5["404"]
    TOK --> TKT["Ticket: target's grants decide;<br/>act = application name, for the record"]
```

Citations: `setMemberActAs` `identity.go:1798` (operator only); `exchangeActAs` `identity.go:3483` (steps and refusals); `applicationMayNameIdentity` `identity.go:1064` (D-A6); the ticket carries `Act` and `ActMembership` for the record (`handleTicket` `identity.go:4209-4218`).

## 3. The ticket decision

`GET /auth/ticket?ns=&verbs=` is `handleTicket` (`cluster/pkg/api/identity.go:3996`). The order below is the order in the code. Each box is one step. The status code on each exit is the code the handler writes.

### 3.1 Gates before the namespace is read

```mermaid
flowchart TB
    S0["GET /auth/ticket"] --> A1{"Identity store and signer on?"}
    A1 -- "no" --> E1["404 ticket minting not enabled"]
    A1 -- "yes" --> A2{"Acting token valid?"}
    A2 -- "no" --> E2["401 acting token required"]
    A2 -- "yes" --> A3{"Sponsored agent / credential<br/>still active?"}
    A3 -- "no" --> E3["403 sponsor_inactive, seat_retired,<br/>credential_ended; 401 wrong tenant"]
    A3 -- "yes" --> A4{"Seat is in _cluster?"}
    A4 -- "yes" --> E4["403 cluster seat is not a tenant"]
    A4 -- "no" --> A5{"ns given?"}
    A5 -- "no" --> E5["400 ns is required"]
    A5 -- "yes" --> A6["In the trash? Default verbs: read only<br/>else read and write"]
    A6 --> A7{"verbs are read and/or write?<br/>token holds each verb as a cap?"}
    A7 -- "bad verb" --> E6["400"]
    A7 -- "cap missing" --> E7["403 lacks the verb capability"]
    A7 -- "ok" --> NEXT["to 3.2"]
```

Citations, in order: `identity.go:3997`, `4004`, `4010-4024` (`refuseInactiveSponsor`, `refuseSponsoredCredential`, `refuseEndedCredential`, `sponsors.go:210`, `390`, `547`), `4036` (`refuseClusterSeatAsNamespaceTenant` `namespaces.go:163`), `4042`, `4049-4058`, `4060-4075`.

### 3.2 The namespace, the wall and the access paths

```mermaid
flowchart TB
    N0["from 3.1"] --> B1["Is a transfer of this namespace running?<br/>ActiveTransferOf(ns), read before the pin, write verb only"]
    B1 --> B2{"Pin found?"}
    B2 -- "no" --> E1["404 namespace not pinned"]
    B2 -- "yes" --> B3{"Pin tenant = token tenant?"}
    B3 -- "no" --> E2["403 namespace not in your tenant"]
    B3 -- "yes" --> B4{"Write verb and a transfer is running?"}
    B4 -- "yes" --> E3["423 namespace_moving"]
    B4 -- "no" --> B5{"In the trash?"}
    B5 -- "yes, caller may not see it" --> E4["404 namespace not pinned"]
    B5 -- "yes, write verb" --> E5["423 namespace_deleted"]
    B5 -- "no, or read only" --> B6{"Needs a grant?<br/>owner = me: no. Owner nil and no creator: no.<br/>Else yes."}
    B6 -- "no" --> K
    B6 -- "yes, and is_admin" --> K
    B6 -- "yes, not admin" --> B7["access = sponsor (read or own)<br/>raised by the grant if the grant gives more"]
    B7 --> B8{"Access covers every verb?"}
    B8 -- "no" --> E6["403 owned by another member,<br/>or shared by grant"]
    B8 -- "yes" --> K
    K["ticketKinds: write only"] --> M["Mint: exp = min(now + 5 min, token exp)<br/>payload: sub, user, tenant, ns, verbs, exp,<br/>act, kinds, group"]
```

Citations:

| Step | Code |
|---|---|
| move lookup before the pin (so a ticket never names an old group) | `identity.go:4077-4104` |
| pin read, 404 | `identity.go:4108-4117` |
| tenant wall, 403 | `identity.go:4119-4123` |
| move lock, 423 `namespace_moving` | `identity.go:4125-4129` |
| trash: only operator, admin, owner and the owner's `own` sponsor see it; else 404 | `identity.go:4134-4137`; `trashVisibleTo` `trash.go:178` |
| trash: write refused, 423 `namespace_deleted` | `identity.go:4139-4142` |
| who needs a grant | `namespaceNeedsGrant` `identity.go:3983-3994` (owner set: owner differs; owner nil: a creator exists) |
| admin skips the grant check (the seat decides, not `manage`) | `identity.go:4152` |
| sponsor access, then the grant can raise it, never lower it | `identity.go:4159-4172` |
| per-verb refusal; write needs a write grant or `own` sponsor | `identity.go:4174-4184` |
| allowed kinds | `ticketKinds` `allowedkinds.go:192`; `ForWriter` `cluster/pkg/cluster/allowedkinds.go:40`; read failure stops the mint (`identity.go:4189-4198`) |
| expiry never past the acting token; default ticket lifetime 5 minutes | `identity.go:4204-4207`; `WithIdentity` `identity.go:256-260` |
| payload fields | `pkg/ticket/ticket.go:27-60`; mint `identity.go:4215-4218` |

### 3.3 What the member does with the ticket

| Check | Refusal | Code |
|---|---|---|
| Ed25519 signature, namespace equals the ticket's, verb in the ticket, not past expiry plus 30 seconds of skew | 401 | `Verify` `pkg/ticket/ticket.go:137-152`; `VerifyRequest` `pkg/ticket/verifier.go:67-74`; `DefaultSkew` `verifier.go:26` |
| request MAC, fresh timestamp, no replay of the MAC | 401 | `verifier.go:76-104` |
| the ticket names another node group | 421 `wrong_group` | `ticketgate.go:77-79`; `Payload.ForGroup` `ticket.go:65` |
| every row of an append has a `kind` the ticket allows (only when the ticket has a `kinds` list; no list = no limit) | 403 `kind_not_allowed`, nothing stored | `refuseKinds` `kinds.go:32`; call `state_routes.go:219` |

A member with ticket checks off has no verifier and applies no limit (`ticketgate.go:64`). That is an open development rig.

## 4. Who can change what

Each cell answers for the actor in that column, on a namespace in its own organization. A cell with a letter has a condition under the table. `—` means the actor does not use that path.

| Action | Operator | Admin + `manage` | Admin, no `manage` | Owner | Sponsor (`own`) | Sponsor (`read`) | Grantee | Application |
|---|---|---|---|---|---|---|---|---|
| **Create a namespace** | yes (`?tenant=` is optional; without it the pin has no tenant, `namespaces.go:344-349`) | yes, with `write` | yes, with `write` | yes, with `write` | yes, with `write` | yes, with `write` | yes, with `write` | no here; its own route (a) |
| **See the record** (`GET …/namespaces/{ns}`, find) | yes | yes | yes | yes | yes | **no** (b) | yes, if a grant exists | its own list (a) |
| **Delete (trash)** and **restore** | yes | yes | no | yes, with `own` | yes, with `own` | no | no | yes, on what it created (a) |
| **Purge now** (trash, with confirm) | yes | yes | no | **no** | no | no | no | no |
| **Edit scope, cordon, uncordon, durability, indexes** | yes | yes | no | yes, with `own` (k) | yes, with `own` | no | no | scope and display name only, on what it created (a) |
| **Grant or revoke access** | yes | yes, any namespace | no (c) | yes, with `own`; grantee in the same tenant; access at most its own caps | yes, as the owner | no | no | yes, in tenants it created (d) |
| **Set the kinds of a grant** | yes | yes | no | **no** | **no** | no | no | **no** |
| **Set or remove the allowed-kinds rules** | yes | yes (own tenant) | no | **no** | **no** | no | no | **no** |
| **Move to another group or another tenant** | console credential only (e) | no | no | no | no | no | no | no |
| **Mint keys** for the own seat | — | yes | yes, with `own` | yes, with `own` | yes, with `own` | yes, with `own` | yes, with `own` | for identities it created (f) |
| **Mint keys** for another seat | yes | yes, caps at most its own, and refused when the target is also seated in another tenant (j) | no | no | no | no | no | for identities it created (f) |
| **Mint enrollment tokens and invitations** | yes | yes, caps at most its own | no | no | no | no | no | `enroll.mint`, tenants it created |
| **Seat, retire or remove members; set `is_admin`** | yes | yes | no | no | no | no | no | seat and remove: `member.create` (g); never `is_admin` |
| **Set `act_as` on an application** | yes | no | no | no | no | no | no | no |
| **Create or delete an organization** | yes | no | no | no | no | no | no | create: `tenant.create`; delete: no (the `manage` route is unreachable: `applicationKeyCaps`, `identity.go:2214`) (i) |
| **Read or write rows** (ticket) | no ticket | yes, any namespace | yes, any namespace (h) | yes | read and write | read only | per grant | never |
| **See a trashed namespace** | yes | yes | yes | yes | yes, if `own` | no | no | its own, on its own route (a) |

Conditions and citations:

- Create: `handleNamespaceCreate` `namespaces.go:446` runs `namespaceWritePlane` (`namespaces.go:191`) then `bearerCan(write)` (`namespaces.go:229`). A cluster seat is refused (`namespaces.go:163`).
- Record: `metaVisibleTo` `namespaces.go:818-880`. The operator and any admin see all; others need ownership, a grant, `own` sponsorship, or an operator-made pin.
- Delete and restore: `mayDeleteNamespace` `namespaces.go:1253`, which calls `bearerOwnsNamespace` `namespaces.go:246`: owner with `own` (`:304`), admin with `manage` (`:308`), `own` sponsor with `own` (`:316`). Restore uses the same rule (`trash.go:314-330`).
- Purge: `mayPurgeNamespace` `trash.go:368`: operator, or admin seat with `manage`. The owner is refused with 403.
- Lifecycle (scope, cordon, durability, indexes): the same `bearerOwnsNamespace` gate (see (k)). Routes: `handleNamespaceEnrich` `namespaces.go:1178`, `handleNamespaceCordon` `:1457`, `handleNamespaceDurability` `:1501`, `handleNamespaceIndexes` `indexes.go:146`. All refuse a trashed namespace with 409 `namespace_deleted` (`trash.go:239`).
- Grant or revoke: `handleGrants` `identity.go:2703`. The owner path is `ownsNamespace` `identity.go:2899` (owner or `own` sponsor, in this tenant) plus `a.Can(access)` (`identity.go:2791`). The grantee must hold a live seat (`identity.go:2804`). A trashed namespace takes no new grant (`identity.go:2822`).
- Kinds of a grant: `mayGrantKinds` `allowedkinds.go:155`: operator, or an admin seat with `manage` that is not a cluster seat. Else 403 `kindsAdminOnly`. A `read` grant has no kinds (400).
- Allowed-kinds rules: `kindRulesPlane` `allowedkinds.go:97`, `kindRulesAdmin` `:114`: admin seat with `manage`, and the pin's own tenant (not the scope blob). A different tenant is 404.
- Move: `handleNamespaceMove` `namespacemove.go:65` and `handleTransferCreate` `transfer.go:313` call `authorizeConsole` (`server.go:1447`). The cluster token alone is 403 `console_only`. A tenant bearer is 403.
- Mint keys, mint tokens, members: `selfOrAdmin` `identity.go:780`, `tenantActor` `identity.go:346`, `withinCaps` `identity.go:2882` (a key never mints a wider key), `handleEnrollTokens` `identity.go:2392`, `handleInvitations` `invitations.go:139`, `handleMembers` `identity.go:1252`, `setMemberAdmin` `identity.go:1731` (an application never holds `is_admin`).
- Organizations: `handleTenants` `identity.go:819`, `handleTenantDelete` `identity.go:1221` (`authorizeClusterScope`, `server.go:1200`).

Footnotes to the table:

- (a) An application creates, lists, renames the scope of, trashes and restores only namespaces that its own seat created, in tenants it created, through `/api/v1/tenant/namespaces`. Scope `member.create` writes, `tenant.read` lists. It is never the owner and holds no ticket. `appnamespaces.go:52`, `:82`, `:120`, `:375`, `:435`; `identity.go:431-436`.
- (b) A read sponsor gets a read ticket, but the record route refuses it. See finding F1 in section 9. PR #31 (open) fixes this.
- (c) An admin seat with a key that lacks `manage` is not tenant-administrator for grants (`tenantAdminPower`, `identity.go:774`). It can grant only as an owner.
- (d) An application is the administrator of the tenants it created on this route (`tenantAdminPower`, third term). `clusterSeatRoutes` rows `POST` and `DELETE /api/v1/tenant/grants` need `member.create`. It cannot set kinds (`mayGrantKinds`).
- (e) The operator's cluster token (`X-Cluster-Token`) is not enough. The route needs the console token (`X-Console-Token`, `server.go:1404`). Grants map or drop, and the allowed kinds stay on the namespace (`PERMISSIONS.md` sections 5.4 and 5.7).
- (f) Application keys: only for identities the application created or invited, seated only in tenants it created (`applicationMayNameIdentity`, `identity.go:1064`).
- (g) Seating and removal are bounded to identities it created (D-A6). It never seats into `_cluster`.
- (h) The admin seat decides here, not the cap `manage`. The caps `read` and `write` must still be on the token (`identity.go:4070-4075`).
- (i) Any signed-in account can also create an organization for itself under its quota (`handleAccountTenantCreate`, `accounts.go:392`). That is a separate account route, not a seat power.
- (j) `credentialStopsAtTheTenantEdge` `identity.go:1836`, used at `:2040` and `:2458`: an administrator may touch another seat's credential only while every live seat of that identity is in the administrator's own tenant. The operator, the person itself and an unconfined cluster seat are outside the rule.
- (k) A token with no caps list (pre-capability) passes the lifecycle gate on an ownerless pin for any seat (`namespaces.go:299-303`). Current tokens carry a caps list.

## 5. The data model

Seven tables carry the whole permission state. The graph shows keys and the columns that decide a ticket. Where the label says "no FK", the link is by id or name only and the database does not enforce it.

```mermaid
erDiagram
    TENANT ||--o{ MEMBERSHIP : "seats"
    IDENTITY ||--o{ MEMBERSHIP : "holds"
    IDENTITY ||--o{ AUTHENTICATOR : "proves itself with"
    MEMBERSHIP ||--o{ GRANT : "is granted"
    MEMBERSHIP |o--o{ NAMESPACE_PIN : "owns (by id, no FK)"
    TENANT |o--o{ NAMESPACE_PIN : "contains (nullable, no FK)"
    MEMBERSHIP ||--o{ INVITATION : "sponsors"
    INVITATION |o--o{ IDENTITY : "invited_by"
    MEMBERSHIP |o--o{ MEMBERSHIP : "sponsor_id"
    MEMBERSHIP |o--o{ AUTHENTICATOR : "sponsor_id (sponsored credential)"
    NAMESPACE_PIN |o--o{ GRANT : "by name, no FK"

    TENANT {
        uuid id
        text slug "the wall"
        text display_name
        uuid created_by_membership_id "who made it"
    }
    IDENTITY {
        uuid id
        text username "global"
        text kind "person service agent application"
        uuid invited_by "nullable"
    }
    AUTHENTICATOR {
        uuid id
        text kind "password api_key public_key jwt_claims"
        text caps "read write own manage"
        uuid minted_in_tenant_id "binds the plane"
        uuid sponsor_id "sponsored credential, refusal only"
    }
    MEMBERSHIP {
        uuid id "the seat"
        bool is_admin
        uuid sponsor_id "optional"
        bool act_as "applications only"
        bool sponsor_signin "refuses when the sponsor lapses"
        timestamp retired_at
    }
    GRANT {
        uuid membership_id
        text namespace
        text access "read or write"
        jsonb kinds "only with write"
    }
    NAMESPACE_PIN {
        text namespace
        uuid tenant_id "the wall, nullable"
        uuid owner_membership_id "nil = no owner, no FK"
        text created_by_membership_id "who made it"
        jsonb allowed_kinds "rules, nil = none"
        uuid incarnation "one per life of a name"
        text node_id "the group"
        timestamp deleted_at "in the trash"
    }
    INVITATION {
        uuid id
        text kind "service or agent"
        text caps "ceiling"
        uuid sponsor_id
        text sponsor_access "read or own"
    }
```

Where each column lives in `cluster/pkg/postgres/schema.sql`:

| Column | Line |
|---|---|
| tenant | `156` |
| identity | `165` |
| authenticator, `caps` | `183`, `201` |
| membership, `is_admin` | `223` |
| membership `sponsor_id`, `retired_at` | `305-306` |
| membership `act_as` | `583` |
| grant | `237`, `kinds` at `411` |
| invitation, `sponsor_access` | `274`, `285` |
| pin `owner_membership_id` | `362` |
| pin `created_by_membership_id` | `55` |
| pin `allowed_kinds` | `410` |
| pin `incarnation` | `39` |
| authenticator `minted_in_tenant_id` | `459` |
| identity `invited_by` | `319` |
| pin `tenant_id`, `owner_membership_id` (nullable, no FK) | `361-362` |
| pin `deleted_at` | `928` |
| membership `sponsor_signin` | `969` |
| authenticator `sponsor_id` | `997` |

Two meanings of "sponsor" exist in the code. Do not mix them.

- **Ownership sponsor.** `statefs_membership.sponsor_id` plus the invitation's `sponsor_access`. It gives reach to what the sponsored seat owns (`sponsorAccess`, `invitations.go:672`). This is the sponsor in the matrix above. `SponsorOf` reads `coalesce(sponsor_access, 'own')` (`postgres/invitations.go:432`).
- **Sign-in sponsor.** `sponsor_signin` and the sponsored credential (RFC-0031 phase 2, RFC-0034). A sponsored agent or key works only while its sponsor seat keeps signing in through the identity provider. It adds a refusal at the ticket, not a grant (`identity.go:4010-4024`; `sponsors.go:210`, `390`).

The two overlap on the seat, not on the credential. A sponsored enrollment writes `statefs_membership.sponsor_id` (`postgres/sponsors.go:160`), and `SponsorOf` defaults a missing `sponsor_access` to `own`. So the sign-in sponsor of an enrolled agent is also an `own` sponsor of what that agent owns. Only the sponsored credential (`statefs_authenticator.sponsor_id`) is refusal-only: it names the minting seat, adds no reach, and goes with that seat (`ON DELETE CASCADE`).

The pin that decides "who needs a grant" is read by `NamespacePin` (`postgres/identity.go:1359`, tenant, owner, node) and `NamespaceCreator` (`postgres/identity.go:1480`).

## 6. Planned — not built

Everything in this section is **planned**. No code on `main` does any of it. Both drafts have all their questions ruled. Do not read these pictures as the behaviour of a running directory.

### 6.1 RFC-0039 teams (planned; RFC in PR #29, branch `docs/rfc-teams`; build PR #32 open, nothing on `main`)

A team is a named set of seats of one organization. A team has grants, with the same two fields as a seat grant. The directory resolves one effective grant per seat and namespace. Three new tables: `statefs_team`, `statefs_team_member`, `statefs_team_grant`. The ticket, the member and the append path do not change. Source: RFC-0039 sections 4 and 6.3 on that branch.

```mermaid
flowchart TB
    P0["Ticket decision, as built (section 3.2):<br/>wall, owner, admin, operator-made pin,<br/>sponsor access"] --> P1["PLANNED: effective grant for this seat and namespace"]
    P1 --> P2{"Direct grant row exists?"}
    P2 -- "yes" --> P3["Direct grant wins, whole:<br/>access and kinds.<br/>May be more or less than the teams.<br/>May be none."]
    P2 -- "no" --> P4{"Seat is in teams with a grant<br/>on this namespace?"}
    P4 -- "no" --> P5["no grant, as today"]
    P5 --> P10["403, as today<br/>(unless owner, admin, sponsor<br/>or operator-made pin)"]
    P4 -- "yes" --> P6["Union of the team grants:<br/>highest access;<br/>kinds of the write teams"]
    P3 --> P7["Sponsor access and effective access:<br/>the higher wins (unchanged)"]
    P6 --> P7
    P5 --> P7
    P7 --> P8["ForWriter(rules, effective kinds)<br/>gives ticket kinds (unchanged)"]
    P8 --> P9["Ticket: same format"]
    M["PLANNED: TeamManagePolicy port<br/>first adapter adminOnly:<br/>operator and admin with manage;<br/>seat reads its own teams"] -. "guards every team route,<br/>not the resolver" .-> TR["team routes<br/>/api/v1/tenant/teams"]
```

What changes for the reader of the picture above:

- Owners, administrators and the operator-made pin keep their access paths. Their kinds come from the effective grant (rule 2).
- A direct grant for a seat that is also in a team can give more or less than the team. For such a pair, only an administrator with `manage` or the operator can make, change or delete the direct grant (rule 8). An owner is refused.
- A team grant is read only when its incarnation equals the pin's incarnation, so an old team grant gives nothing to a new namespace with the same name.
- Teams cannot cross the organization wall (composite foreign keys).
- An owner may set a team grant on its own namespace, for `access` up to the owner's caps and with no kinds. Only an administrator with `manage` or the operator sets kinds (RFC-0039 section 6.3, route table).

### 6.2 RFC-0040 organization policy (planned; PR #30, branch `docs/rfc-org-channel-policy`)

An organization policy is a closed set of **owner powers**. An administrator with `manage` sets each power for the organization and may set a per-seat value that replaces the organization value, whole. The built-in default of each power is today's behaviour, so a directory with no policy rows behaves as now. Its stated cost is "three tables, one trigger, eight new columns, one resolver, 27 enforcement paths, new routes and a console page" (RFC-0040, Cost line). Three of the columns are on the pin (`visibility`, `join_mode`, `join_access`). It adds a `public` visibility with a self-join, and a join approval. Source: RFC-0040 sections 5 and 6.3 on that branch.

The planned closed list in version 1: `create_private`, `create_public`, `delete`, `change_visibility`, `set_allowed_kinds`, `set_grant_kinds`, `share`, `self_join`. Later: `cordon`, `durability`, `indexes`, `scope_edit`.

```mermaid
flowchart TB
    Q0["Request that uses an owner power<br/>(create, delete, share, set kinds,<br/>change visibility; self-join is on a namespace<br/>the seat does not own)"] --> Q1["As built: wall, capability, ownership,<br/>trash checks run FIRST<br/>(a policy value removes only the role refusal)"]
    Q1 --> Q2{"Operator or admin with manage?"}
    Q2 -- "yes" --> OK["allowed"]
    Q2 -- "no" --> Q3{"PLANNED: seat value for this power?"}
    Q3 -- "yes" --> R1["seat value wins, whole"]
    Q3 -- "no" --> Q4{"set_allowed_kinds, set_grant_kinds<br/>or self_join, and the seat is not a person<br/>or the key is self-minted?"}
    Q4 -- "yes" --> NO["refused: agent-gate"]
    Q4 -- "no" --> Q5{"Organization value?"}
    Q5 -- "set" --> R2["organization value"]
    Q5 -- "not set" --> R3["built-in default<br/>= today's behaviour"]
    R1 --> OUT["allowed, or 403 owner_power_refused"]
    R2 --> OUT
    R3 --> OUT
```

What the picture leaves out, from the draft:

- Rulings since the draft: making a namespace `public` needs `create_public` and `share` both. A write of policy values (organization or seat) for the risky powers refuses a self-minted key and an `act_as` token. An application that acts for many tenants is parked: it is refused now, and the refusal is documented for later.
- `private` is today's rule. `public` is `private` plus a self-join by every live seat of the organization, at once (`open`) or after approval. A self-join writes one grant row, marked `source = 'join'`. It never lowers or overwrites a direct grant.
- The ticket route does not read `visibility`. The policy applies at the route, at the next request, not at the next ticket.
- The two kinds powers apply on the basis `owner` only, never through sponsorship.
- RFC-0040 answers RFC-0039 question 12 by policy. The resolver of RFC-0039 must treat a `join` grant as a floor.

## 7. How to read this, and where the rules live

- [PERMISSIONS.md](PERMISSIONS.md) is the normative text. Section 5 has the as-built rules, 5.2 sponsorship, 5.3 applications and `act_as`, 5.4 moves, 5.7 allowed kinds. It also has the matrix test, `cluster/pkg/api/permissions_matrix_test.go` (`TestPermissionMatrix`), which runs fifteen actor kinds against every permission-bearing route.
- [ENROLLMENT.md](ENROLLMENT.md) covers enrollment tokens, invitations and the passphrase gate.
- Design records: [RFC-0011](../rfcs/cluster/RFC-0011-identity-model.md) (identity model), [RFC-0019](../rfcs/cluster/RFC-0019-applications-and-application-keys.md) (applications, `act_as`), [RFC-0034](../rfcs/cluster/RFC-0034-sponsored-credentials-for-identity-provider-sessions.md) (sponsored credentials), [RFC-0035](../rfcs/cluster/RFC-0035-allowed-kinds.md) (allowed kinds), [RFC-0036](../rfcs/cluster/RFC-0036-move-and-clone-a-namespace.md) (the group in the ticket, moves).
- Line numbers in this page are for `ed78527`. They drift. Search for the function name when a line does not match.
- The code decides. If this page and the code disagree, the code is right and this page needs a fix.

## 8. Unverified claims

These statements were not confirmed against the code or a running system.

- {unverified: whether the operator's cluster token can read or write rows. The member checks tickets, and no code path in this page gives the operator a ticket. The operator plane may reach data through a route not listed here.}
- {unverified: "Application: read the rules yes, on the namespaces it made" in PERMISSIONS.md section 5.7. No route in `allowedkinds.go` reads rules for an application, and the record routes refuse a cluster seat.}
- {unverified: "Tenant administrator with no `manage`: read the rules yes, with `read`" in PERMISSIONS.md section 5.7. The rules appear in the namespace record, which `metaVisibleTo` shows to any admin; not traced to the JSON field.}
- {unverified: the exact refusal an admin seat with a `manage`-less key gets on `DELETE …/namespaces/{ns}` when it is also the owner without `own`. The code returns "this credential lacks the own capability" (`namespaces.go:321`); not run.}
- {unverified: the release state of the sign-in sponsor window values (7-day default) beyond RFC-0034's own status line. The page states only that the code is in v0.7.1.}

## 9. Findings: where PERMISSIONS.md and the code differ

These are observations. PERMISSIONS.md is not changed by this page.

- **F1. A read sponsor gets a ticket but not the record.** PR #31 (open) fixes this. `handleTicket` maps a sponsor with `sponsor_access: read` to read access (`identity.go:4159`, `sponsorGrant` `invitations.go:697`). `metaVisibleTo` uses `sponsorOwns`, which is true only for `own` (`namespaces.go:866`). So a read sponsor can read rows but the record route answers 404. PERMISSIONS.md section 5.2 says a sponsor "may `read` any namespace owned by a seat it sponsors" and the `metaVisibleTo` comment says the sponsor sees it.
- **F2. The trash view omits read sponsors on purpose, and PERMISSIONS.md is silent.** `trashVisibleTo` admits only an `own` sponsor (`trash.go:204`). PERMISSIONS.md has no trash rules at all. The rules in section 3.2 and 4 (trash visibility, restore by owner, purge by admin only, 409 and 423 codes) exist only in code and in `trash.go` comments.
- **F3. PERMISSIONS.md omits two refusals of the ticket route.** 423 `namespace_moving` (`identity.go:4125`) and 421 `wrong_group` at the member (`ticketgate.go:77`) are not in PERMISSIONS.md section 2. Its ticket sequence diagram also shows `{ns, verbs, exp}`; the payload now carries `kinds`, `group`, `act` and `act_membership` (`ticket.go:27-60`).
- **F4. A sponsor can grant but not list grants.** `ownsNamespace` lets an `own` sponsor create and delete grants (`identity.go:2911`). `grantsOnMine` lists only grants on namespaces the seat itself owns (`identity.go:2942-2958`), so that sponsor does not see what it made. PERMISSIONS.md section 2 says the owner sees grants on their namespaces.
- **F5. Stale comments.** The comment on `handleGrants` says "admin-gated" (`identity.go:2701`) but the route is owner or admin. The schema comment on `statefs_authenticator.caps` lists `read | write | manage` (`schema.sql:197-198`), and on `statefs_identity.kind` lists `person | service | agent` (`schema.sql:168`); both miss `own` and `application`.
- **F6. Line citations in RFC-0039 have drifted.** It cites `handleTicket` at `identity.go:3979` and `namespaceNeedsGrant` at `identity.go:3966`. On this commit they are at `3996` and `3983`.
