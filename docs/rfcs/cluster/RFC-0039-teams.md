# RFC-0039 — Teams: give a group of seats the same access to namespaces

- **Decision:** Draft 2026-12-17. Q1 and Q2 ruled 2026-12-17 (§12). The other sections are recommendations until the remaining questions have a verdict.
- **Build:** ⬜ not started
- **Series:** cluster
- **Parent:** [RFC-0011](RFC-0011-identity-model.md) (identities, seats, grants, tickets)
- **Depends on:** [RFC-0035](RFC-0035-allowed-kinds.md) (allowed kinds; its rules are not reopened here), [RFC-0036](RFC-0036-move-and-clone-a-namespace.md) (the group in the ticket)
- **Related:** [PERMISSIONS.md](../../cluster/PERMISSIONS.md), [RFC-0019](RFC-0019-applications-and-application-keys.md) (applications), [RFC-0034](RFC-0034-sponsored-credentials-for-identity-provider-sessions.md) (sponsored credentials). RFC-0031 (accounts, sign-up and tenancy) defines the organization; its text is not in this repository at this commit.
- **Verified against `main` at `e5f6398`.**

## Summary

**Problem.** An organization gives access to a namespace one seat at a time. A grant row names one seat and one namespace. To let ten people write to five namespaces, an administrator makes fifty rows, and must remember all of them when a person leaves or joins.

**Proposal.** A team is a named set of seats inside one organization. A team holds grants on namespaces, with the same two fields as a seat grant (`access` and `kinds`). Every seat in the team gets that grant. A direct grant (this seat, this namespace) wins over every team grant, whether it gives more or less. When a seat belongs to two teams that both have a grant on one namespace, the grants add up. The directory resolves one effective grant when it mints a ticket. The ticket, the member and the append path do not change.

**Cost.** Three new tables, one resolver that six existing grant readers must share, and a new console page. A removal from a team takes effect at the next ticket, so a ticket already minted lives on for up to 5 minutes and 30 seconds, the same as a revoked direct grant today (§7 S4).

## 1. Context

**The problem.** Access today is a list of grants per seat. There is no place to say "the reviewers can write decisions in these namespaces". The administrator repeats the same grant for each seat, and nothing records that those seats belong together. Changing the access of a group means editing every row, and a missed row is an access that nobody meant.

**The direction (2026-12-17, paraphrased because this repository is public).** The organization is the right wall. Inside it, a team should have access to one or more namespaces, and each seat in the team gets the same access. A direct grant to a seat on a namespace is more specific, so it takes precedence, and it may give more or less than the team. For every request the directory must know who asks, for which namespace, and which kind of record the caller wants to write or which action the caller wants to perform.

**As found in code (2026-12-17, `e5f6398`).**

*Organizations, seats and identities*

- An organization is a tenant: `statefs_tenant` (`cluster/pkg/postgres/schema.sql:156`). "Organization" is the display word; "tenant" stays in the API and the engine (RFC-0011 §2, `docs/rfcs/cluster/RFC-0011-identity-model.md:33`).
- An identity is a person, a service or an agent: `statefs_identity.kind` (`schema.sql:165-171`; `auth.Identity.Kind`, `cluster/pkg/auth/identity.go:73`).
- A seat is a row of `statefs_membership` (`schema.sql:223`): one identity in one tenant, `is_admin`, and `UNIQUE (identity_id, tenant_id)`. Ownership and grants hang off the seat. This RFC says "seat" for it. The tenant routes call it a member (`/api/v1/tenant/members`, `cluster/pkg/api/server.go:271`). The word "member" also names a node of a replication group (`statefs-member`), so this RFC does not use "member" alone.
- A seat can have a sponsor: `statefs_membership.sponsor_id` (`schema.sql:305`). The sponsor's access, `read` or `own`, is set on the invitation (`statefs_invitation.sponsor_access`, `schema.sql:285`). The sponsor reads, or acts as owner of, what the sponsored seat owns. It is "not symmetric — an agent gets nothing on its sponsor's namespaces" (`docs/cluster/PERMISSIONS.md:359`; `sponsorAccess`, `cluster/pkg/api/invitations.go:672`).
- A `team` label exists on an enrollment policy. It is "display, never authorization" (`docs/cluster/ENROLLMENT.md:218`). It is a free-form label and is not related to the team of this RFC.

*A grant today*

- `statefs_grant (membership_id, namespace, access, kinds, created_by, created_at)`, key `(membership_id, namespace)` (`schema.sql:237-246`; `kinds` added at `schema.sql:411`, `NOT NULL DEFAULT '[]'`). `access` is `read` or `write`. Write implies read.
- The row has no foreign key to the pin. `DeleteGrantsForNamespace` removes the grants when a namespace is deleted (`cluster/pkg/postgres/identity.go:1443`). This sweep is best effort: it runs after the pin is released, outside that transaction, and a failure is only logged (`cluster/pkg/api/namespaces.go:1331-1345`). A removal of a seat cascades its grants (`RemoveMembership`, `identity.go:673`).
- The ticket route reads the grant with `GrantFor` (`identity.go:1123`, called at `cluster/pkg/api/identity.go:4146`). Five more places read `statefs_grant` to decide or show what a seat may see or open: the namespace meta check (`cluster/pkg/api/namespaces.go:870`), the find-by-scope listing (`cluster/pkg/postgres/scopes.go:292`), the tenant namespace listing (`cluster/pkg/postgres/nsclasses.go:127`), the graph counts (`TenantGrantCounts`, `identity.go:1710`), and `ListGrants` (`identity.go:1092`), which feeds `GET /api/v1/tenant/grants` (`cluster/pkg/api/identity.go:2705`), the graph edges (`identity.go:3043`) and the owner's filtered list (`grantsOnMine`). The listing must answer "what a ticket would" (D-A10, `docs/cluster/PERMISSIONS.md:419`).
- A move of a namespace to another tenant reads and rewrites the grants (`planGrantsForMove`, `cluster/pkg/postgres/namespacemove.go:558`). The execute step deletes the grants of the namespace (`namespacemove.go:717`). The reversal restores the pin, deletes the grants again and puts back the grants recorded in the audit row (`grants_before`, `namespacemove.go:1074`). The contract is that a move followed by its reversal changes nothing (`namespacemove.go:539-549`).

*How a ticket is made*

- `GET /auth/ticket?ns=&verbs=` is `handleTicket` (`cluster/pkg/api/identity.go:3979`). The subject is the seat in the acting token (`id.MembershipID`). The order is: tenant wall (`nsTenant != id.TenantID`, 403), then `namespaceNeedsGrant` (`identity.go:3966`). A seat needs a grant unless it owns the namespace, is a tenant administrator, or the namespace is an operator-made pin with no owner. A sponsor reads, or owns, through `sponsorGrant` (`invitations.go:697`). A grant "can give more than a sponsorship that only reads, never less" (`identity.go:4141-4155`).
- Then `ticketKinds` (`cluster/pkg/api/allowedkinds.go:192`, called at `identity.go:4172` for every caller, gated or not) joins the namespace rules and the grant kinds with `AllowedKinds.ForWriter` (`cluster/pkg/cluster/allowedkinds.go:40`). It reads the grant with `KindsFor` (`cluster/pkg/postgres/allowedkinds.go:62`), which reads only the direct row with `access = 'write'`.
- The ticket payload has: `sub`, `user` (the seat id), `tenant`, `ns`, `verbs`, `exp`, `act`, `act_membership`, `kinds` and `group` (`pkg/ticket/ticket.go:27`). `verbs` is a subset of `read` and `write`. `kinds: nil` means no limit.
- A ticket lives 5 minutes unless the installation sets another time (`identity.go:256-257`). A ticket never outlives the acting token (`identity.go:4187`). The acting token lives 15 minutes (`identity.go:226`). The member accepts a ticket 30 seconds after its end (`pkg/ticket/verifier.go:26`). The grants are read again at each mint, so the acting token does not keep an old grant alive.
- The member keeps no rules. `refuseKinds` compares the `kind` of each row with the ticket (`node/cmd/statefs-member/kinds.go:32`, called at `state_routes.go:219`).
- `act_as`: the ticket carries the application's name for the record only. "The actor is for the record, not for the gate" (D-A12, comment at `identity.go:4192-4196`; `auth.Identity.Actor`, `cluster/pkg/auth/identity.go:89`).

*Who may change grants*

- `handleGrants` (`identity.go:2686`): an owner (cap `own`) may grant on a namespace they own, up to their own caps; a tenant administrator with `manage` may grant on any namespace. For `DELETE`, an owner, the sponsor of the owner and an application (`tenantAdminPower`, `identity.go:2702`) may remove any seat's grant on the namespace, because "removing a grant only narrows a seat" (`identity.go:2730`). Teams make that false (§6.3 rule 8). A request with `kinds` is for the operator and administrators with `manage` only (`mayGrantKinds`, `allowedkinds.go:155`). An owner cannot set allowed kinds because an agent owns the namespaces that it makes (`PERMISSIONS.md:43`, reason at `PERMISSIONS.md:592`).

*The console*

- The home console has a Members page, a Grants page and a grant dialog (`user-ui/src/org/pages/Members.jsx`, `Grants.jsx`, `dialogs/GrantDialog.jsx`). The menu is `user-ui/src/org/sections.js`. There is no team concept in `user-ui/src` or in `cluster/` (`grep -rni team` finds only the enrollment label above).

*What "action" means today*

- The ticket knows two verbs, `read` and `write`, and for `write` a list of row kinds. The directory does not receive the kind of the row at mint time; it puts the allowed list in the ticket, and the member compares each row.
- Other actions (cordon, delete, move, set durability, set allowed kinds, share) are not in the ticket. The directory routes decide them from capabilities (`read`, `write`, `own`, `manage`; `cluster/pkg/auth/identity.go:14-17`) and ownership (`PERMISSIONS.md:125-150`). A grant does not carry them.
- The signed-action draft (RFC-0038) is about how a person approves a gated step, not about actions on a namespace. No design puts actions beyond `read` and `write` in a grant. This RFC treats them as a future idea (§13, Q6).

**Already decided.**

- Allowed kinds (RFC-0035): the semantics of `everyone`, `by_grant`, `ForWriter`, the ticket `kinds` list and the member check do not change. A team grant has the same `kinds` field as a seat grant, and the same resolver output feeds `ForWriter`.
- The existing grant rows and the way tickets are minted do not change. A ticket from a directory with teams is byte-for-byte a ticket from one without.
- The existing read and write paths on the member do not change.
- An application cannot set kinds (`PERMISSIONS.md:408`, RFC-0035). This RFC keeps that.

**Vocabulary.** Each term also goes into the glossary in the same change. The glossary has no entry for seat, grant, ticket or allowed kinds at this commit (§12 Q9).

- **team** — A named set of seats of one organization. It holds grants. It has no credentials and no identity.
- **team grant** — A grant of a team on a namespace: `access` and `kinds`, as for a seat grant.
- **direct grant** — The existing grant of one seat on one namespace.
- **effective grant** — The one grant that the directory resolves for a seat and a namespace from the direct grant and the team grants. The ticket is made from it.

## 2. Goals and non-goals

**Goals**

- An administrator can create a team, add seats, and give the team a grant on a namespace, so that every seat in the team has that grant.
- A seat can have a direct grant that replaces what its teams give on one namespace, to give more or less.
- For one seat and one namespace, the directory always answers with exactly one effective grant, and says which grant it came from.
- The ticket route, the namespace listing, the namespace meta check and the console graph give the same answer for the same seat and namespace.
- A team cannot cross the organization wall.
- A namespace and a seat that have no team behave exactly as today.

**Non-goals**

- Nested teams (§3 Option E; Q5).
- Deny rules that beat a direct grant (§3 Option F).
- Actions beyond `read` and `write` in the grant (§13, Q6).
- A faster removal than the ticket life (§13, Q7).
- Teams across organizations (§3 Option B).
- Changes to the owner, administrator, sponsor and operator-pin paths of `handleTicket`. They stay as they are.

## 3. Options considered

### Option A — Do nothing: grants per seat only

Keep one grant row per seat and namespace.

- **For:** no change; the model is small and every reader of grants is already correct.
- **Against:** the work grows with seats times namespaces. There is no place to record that a set of seats belongs together, so the console graph and the grant list cannot show it.
- **Cost:** none to build. The cost is every future change of access.

### Option B — A team is a separate organization — rejected

Make each team a tenant and share namespaces between tenants.

The tenant wall is the hard boundary: a ticket for a namespace in another tenant is refused (`identity.go`, `namespace not in your tenant`). Credentials are bound to where they were minted (D-A7). Sharing across it would need a second kind of grant that crosses the wall, which is the thing the wall exists to prevent. Rejected.

### Option C — A team is a set of seats with team grants; the directory resolves the effective grant (recommended)

Three new tables (§6.2). The ticket route asks one resolver for the effective grant of the seat on the namespace: the direct grant if there is one, else the combination of the team grants.

- **For:** one place to change the access of many seats; the precedence rule of §1 is one `if`; no change to the ticket, the member or the append path; a removal of a seat from a team needs no row per namespace.
- **Against:** every reader of `statefs_grant` must use the resolver, or a listing will show what a ticket refuses (or the reverse). There are six such readers (§1).
- **Cost:** the resolver and its tests, a SQL view for the readers that join in SQL, three tables, routes and one console page.

### Option D — A team is a template that writes seat grants

When a seat joins a team, copy the team grants into `statefs_grant` rows for that seat. Nothing else changes.

- **For:** the six readers stay as they are; the ticket path does not change at all.
- **Against:** the key `(membership_id, namespace)` allows one row, so a direct grant and a copied team grant for the same pair overwrite each other, and rule 3 cannot be told from rule 2. Two teams on one namespace need the union computed at write time. A change of a team grant rewrites one row per seat. A removal must delete exactly the rows that the team made, so each row needs a provenance column and the key must change. A drift between the team and its copies is possible.
- **Cost:** a changed key on a table that existing code writes with `ON CONFLICT (membership_id, namespace)` (`identity.go:1022`, `postgres/allowedkinds.go:105`, `namespacemove.go:802`). That is more risk than the resolver.

### Option E — Nested teams (a team inside a team) — rejected for this RFC

Resolution would walk a tree, a cycle check is needed, and the answer to "why does this seat have this grant" needs a path. The first version does not need it, and a team set can be flattened later without a format change. Not ruled out for later: Q5.

### Option F — Deny rules that beat a direct grant — rejected

A deny that wins over everything makes the result depend on the whole set of rows, not on the most specific one. The rule of §1 is simpler: the more specific grant wins. "Less" is done with a direct read grant. Whether a direct grant may also remove access completely is Q8.

### Comparison

| | A: none | C: resolver | D: copy |
|---|---|---|---|
| One edit changes many seats | no | yes | yes, by rewriting rows |
| Direct beats team | not needed | one rule in the resolver | needs a provenance column and a new key |
| Two teams on one namespace | not needed | computed on read | computed on write |
| Readers of grants change | no | six | no |
| Ticket and member change | no | no | no |
| Risk to existing `ON CONFLICT` writers | none | none | high |
| Answer to "why this access" | the row | the resolver names the source | the provenance column |

### Prior art

Not researched in this draft. One page of GitHub's documentation was read and does not state how a team permission and a direct permission combine, so no claim is made. Before the Decision, check how mature systems rank a direct grant against a group grant (Q10).

## 4. Recommendation

Option C. A team lives in one organization, holds grants on namespaces, and gives each seat the same grant. The directory resolves one effective grant per seat and namespace: the direct grant if one exists, replacing the team grants as a whole; otherwise the union of the team grants. The precedence and the union are ruled (Q1, Q2). The rest is a recommendation. Nothing is registered in the ROADMAP yet.

## 5. Rationale

The rule of §1 is an ordering, "most specific wins", and an ordering needs exactly one winner per seat and namespace. Option C computes that winner at the one place where all access is decided, the ticket mint, and puts the result in the ticket that already exists. Option D tries to avoid the readers but runs into the key of the grant row, which two sources must share.

The union between teams is the one choice that §1 does not make. The recommendation is the union (the higher `access`, and the kinds of every team that gives write) for these reasons: an order between two teams does not exist in the model, so no order may decide; the union does not depend on the order of rows; and the only way to take something away is the direct grant, which is the rule of §1.

**Whole replacement, not per field (Q2).** `statefs_grant.kinds` is `NOT NULL DEFAULT '[]'` (`schema.sql:411`). An empty list means "no by_grant kinds", and cannot mean "not set". A per-field rule would need a column that can be null, and every existing grant would then read as "kinds set to nothing". Whole replacement works with the data as it is. Its cost is visible: a new direct write grant with no kinds drops the kinds that a team gave. The console must show that (§6.3).

**Assumptions that would change the answer.**

- If administrators need a team maintainer who is not an administrator, the escalation rules of §8 must be reopened (Q4).
- If a seat must be able to lose access completely by a direct grant, the grant needs a value `none` (Q8).
- If a removal must stop a ticket that is already minted, a revocation list is needed, and the ticket is no longer verified offline (Q7).

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** A person asks for a ticket for a namespace. The directory looks at the seat of that person, its direct grant and its teams, and gives back one ticket that says what the person may do. The member reads only the ticket.

```mermaid
flowchart LR
  who["a seat asks for a ticket<br/>for one namespace"] --> dir{"the directory:<br/>direct grant first,<br/>else the teams"}
  dir --> t["one ticket:<br/>read or write,<br/>and the kinds"]
  t --> m["the member checks<br/>each row against the ticket"]
```

Omits: the organization wall, owners, administrators and sponsors (they are decided before the grant, §6.3).

**C1 — context.** Who is around the directory.

```mermaid
flowchart TB
  admin["organization administrator"] -->|"creates teams, adds seats,<br/>sets team grants"| home["home console"]
  owner["namespace owner"] -->|"gives a team access<br/>to a namespace it owns"| home
  home --> dir["directory"]
  seat["person or agent seat"] -->|"asks for a ticket"| dir
  dir --- pg[("directory database")]
  seat -->|"rows + ticket"| member["node member"]
  dir -. "signs the ticket" .-> member
```

Omits: the operator console, the query service and applications.

**C2 — containers.** What runs where, and what is new.

```mermaid
flowchart TB
  ui["home console<br/>[new] Teams page<br/>[changed] Grants page, grant dialog"] --> api["directory API<br/>[new] /api/v1/tenant/teams routes<br/>[changed] handleTicket, listings"]
  api --> res["[new] grant resolver<br/>(one function, one SQL view)"]
  res --> db[("directory database<br/>[new] statefs_team<br/>[new] statefs_team_member<br/>[new] statefs_team_grant<br/>statefs_grant (unchanged)")]
  api --> tk["ticket (unchanged format)"]
  tk --> member["node member (unchanged)"]
```

Omits: the member's own state, replication and the query service. None of them read grants.

**C3 — components.** Inside the directory, the six readers of grants and the one resolver.

```mermaid
flowchart TB
  hT["handleTicket"] --> R
  hK["ticketKinds / KindsFor"] --> R
  hM["namespace meta check"] --> R
  hL["listings: scope search,<br/>tenant namespace list"] --> V
  hG["graph counts"] --> V
  hLG["ListGrants: grants list,<br/>graph edges"] --> V
  R["cluster.ResolveGrant<br/>(pure Go, table-tested)"]
  V["statefs_effective_grant<br/>(SQL view)"]
  R --- Q["store: DirectGrant(seat, ns)<br/>TeamGrants(seat, ns)"]
  V --- DB[("statefs_grant + the three team tables")]
  Q --- DB
```

Omits: the routes that write grants. A test runs the Go resolver and the SQL view over the same cases, so they cannot disagree (§9).

**C4 — code: a ticket request.** The path that the decision turns on. The steps in `handleTicket` that exist today keep their order. The new step replaces the `GrantFor` call and the `KindsFor` read.

```mermaid
sequenceDiagram
  participant C as caller (seat)
  participant H as handleTicket
  participant S as store
  participant R as ResolveGrant
  participant M as member
  C->>H: GET /auth/ticket?ns=orders&verbs=read,write
  H->>S: NamespacePin(orders)
  S-->>H: tenant, owner, group, allowed_kinds
  Note over H: wall: namespace in the tenant of the token
  Note over H: owner, administrator, operator-made pin: no grant needed (unchanged)
  H->>S: DirectGrant(seat, orders)
  S-->>H: row or none
  H->>S: TeamGrants(seat, orders)
  S-->>H: rows of the teams that hold the seat
  H->>R: direct, team rows
  R-->>H: access, kinds, source (direct or team names)
  Note over H: sponsor access and effective access: the higher wins (unchanged)
  Note over H: ForWriter(allowed_kinds, effective kinds) gives ticket kinds (unchanged)
  H-->>C: ticket (same format)
  C->>M: rows + ticket
  M-->>C: stored, or 403 kind_not_allowed (unchanged)
```

Omits: the trash, move and cordon checks, the sponsor lookup and the signing. All stay as they are.

### 6.2 Data and formats

Three new tables. `statefs_grant` and the ticket do not change.

```sql
-- sketch, not run
CREATE TABLE statefs_team (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  UUID NOT NULL REFERENCES statefs_tenant(id) ON DELETE CASCADE,
    name       TEXT NOT NULL,
    created_by UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, name),
    UNIQUE (id, tenant_id)
);
-- membership gets UNIQUE (id, tenant_id) so the pair can be a foreign key.
CREATE TABLE statefs_team_member (
    team_id       UUID NOT NULL,
    membership_id UUID NOT NULL,
    tenant_id     UUID NOT NULL,
    added_by      UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (team_id, membership_id),
    FOREIGN KEY (team_id, tenant_id)       REFERENCES statefs_team(id, tenant_id)       ON DELETE CASCADE,
    FOREIGN KEY (membership_id, tenant_id) REFERENCES statefs_membership(id, tenant_id) ON DELETE CASCADE
);
CREATE TABLE statefs_team_grant (
    team_id    UUID NOT NULL REFERENCES statefs_team(id) ON DELETE CASCADE,
    namespace  TEXT NOT NULL,
    access     TEXT NOT NULL DEFAULT 'read',      -- read | write
    kinds      JSONB NOT NULL DEFAULT '[]'::jsonb, -- same meaning as statefs_grant.kinds
    incarnation UUID NOT NULL,                     -- the pin's incarnation when the grant was made
    created_by UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (team_id, namespace)
);
CREATE INDEX IF NOT EXISTS statefs_team_member_seat ON statefs_team_member (membership_id);
CREATE INDEX IF NOT EXISTS statefs_team_grant_ns ON statefs_team_grant (namespace);
```

- **Rule 1 in the database.** The composite foreign keys make a seat of another organization impossible in a team, even if a route has a bug. They do not bind a team grant to the tenant of the pin. So the insert of a team grant selects from the pin with `tenant_id` equal to the team's tenant, in the same way `grantPin` does for a seat grant (`identity.go:1041`), and the resolver and the view join the pin on the same tenant, so a team grant on a pin of another tenant is never read.
- **Indexes.** `statefs_team_member (membership_id)` serves "the teams of this seat" and the cascade from a removed seat. `statefs_team_grant (namespace)` serves the teardown and the move.
- **Upsert rule.** A team grant is written with the same statement shape as `UpsertGrant` (`identity.go:1010-1030`): a change to `read` clears the kinds; a change to `write` keeps the kinds that exist; a write by an owner never sets kinds. Without it, an owner could set `read` and then `write` again and bring back a kind that an administrator took away.
- **Like `statefs_grant`, `statefs_team_grant` has no foreign key to the pin.** A new namespace with an old name must never give its access back to the old team. The seat-grant sweep is best effort and runs outside the unpin (§1), and a directory rolled back to a version with no teams would not sweep team grants at all. So a team grant records the pin's `incarnation` (`schema.sql:39`), and the resolver and the view read a team grant only when its incarnation equals the pin's. A stale team grant then gives nothing, whatever path deleted the pin. The teardown also deletes team grants in the same transaction as the pin delete (`pendingdelete.go:194`, `postgres.go:359`), to keep the table clean.
- **Repin.** Only a repin to another group changes the incarnation (`postgres.go:536`); a move between groups keeps it. The repin MUST update the incarnation of the team grants of the namespace in the same transaction. A rolled-back directory that repins does not, and the team grants stop working: less access, never more.
- **Move to another tenant.** A team belongs to the old tenant, so its grants cannot follow the namespace. The dry run (`planGrantsForMove`, `namespacemove.go:558`) lists them. The execute step deletes them in its transaction, next to the seat grants (`namespacemove.go:717`), and records them in the audit row as `team_grants_before`. The reversal deletes every team grant on the namespace, including any made in the target tenant after the move, and puts back the recorded ones whose team still exists (`namespacemove.go:1074`). A move followed by its reversal then changes nothing, as the contract says (`namespacemove.go:539-549`).
- **Resolver output** (not stored): `{access, kinds, source}`. `source` is `direct`, or the sorted names of the teams that gave it, for the console and the log.
- **Migration.** `CREATE TABLE IF NOT EXISTS` and `CREATE INDEX IF NOT EXISTS`. The `UNIQUE (id, tenant_id)` on `statefs_membership` is added in a `DO $$` block that checks `pg_constraint` first, as at `schema.sql:384-395` (PostgreSQL has no `ADD CONSTRAINT IF NOT EXISTS`). Existing grants stay as direct grants. A directory that is rolled back to an older version ignores the three tables and reads only `statefs_grant`: the seats then have only their direct grants, which is less access, never more.

### 6.3 Ports and contracts (normative)

**The resolver.** Inputs: the seat (`membership_id`, tenant), the namespace, and the verbs requested. Output: the effective grant.

1. The caller has already checked the tenant wall, the owner, administrator, operator-made-pin and sponsor paths. Teams MUST NOT change any of them. A seat that gets access by one of those paths has no need of a grant for access, and a direct grant does not reduce it. **The kinds are different:** today an owner or an administrator gets a `by_grant` kind only from a grant of its own (`allowedkinds.go:186-188`). With teams, the kinds come from the effective grant for every seat, owners and administrators included. So an administrator in `reviewers` gets `post.decision` like every other seat of the team (example 9).
2. Let `direct` be the row of `statefs_grant` for the seat and the namespace.
3. If `direct` exists, the effective grant is `direct` (`access` and `kinds`, whole). Team grants MUST NOT be read. Source: `direct`.
4. Otherwise let `rows` be the team grants on the namespace of every team that holds the seat. If `rows` is empty, there is no grant.
5. Otherwise `access` is `write` if any row has `write`, else `read`. `kinds` is the union of the `kinds` of the rows with `access = write`, in the order of the first appearance, without repeats. A `read` row gives no kinds, as for a seat grant (`PERMISSIONS.md` §5.7, "A read grant has no kinds"). Source: the names of the teams.
6. The caller joins `kinds` with the namespace rules by `ForWriter`, exactly as today. A kind in `kinds` that is not in `by_grant` does nothing, as today.
7. The resolver returns `{access, kinds, source}` only. It does not check verbs and does not refuse. The caller joins it with the sponsor access (the higher wins, as today) and then checks each verb: `write` needs `write`, `read` needs any access, else 403 with the existing refusal text. The listings and the meta check pass no verbs and use `access` only.
8. **A direct grant over a team grant.** When the seat is in a team that has a grant on the namespace, a direct grant is no longer only "more" or only "less": its delete can give back what the team gives, and its save can take it away. So for such a pair, only an administrator with `manage` or the operator may create, change or delete the direct grant. An owner, the sponsor of the owner and an application are refused with 403, with a text that names the team. Today's rules stay for every pair with no team grant. This rule MUST land in the same step as the team routes (§10 step 2).

**Worked examples.** Namespace `orders` has rules `everyone: [post.comment]`, `by_grant: [post.decision]`. Team `reviewers` has `write` with `kinds [post.decision]`. Team `writers` has `write` with no kinds. Team `readers` has `read`.

| # | Seat | Direct grant | Teams | Effective grant | Ticket for `read,write` |
|---|---|---|---|---|---|
| 1 | ana (person) | none | reviewers, readers | `write`, kinds `[post.decision]` (higher access; kinds of the write team) | `verbs read,write`; kinds `[post.comment, post.decision]` |
| 2 | ben (person) | none | writers | `write`, kinds `[]` | `verbs read,write`; kinds `[post.comment]` |
| 3 | cy (person) | `read` | reviewers | `read` (direct replaces the team, less) | `write` refused 403; a `read` ticket has no kinds |
| 4 | dee (person) | `write`, kinds `[]` | reviewers | `write`, kinds `[]` (direct replaces whole; the decision kind is lost, the console shows it) | kinds `[post.comment]` |
| 5 | eve (person) | `write`, kinds `[post.decision]` | none | `write`, kinds `[post.decision]` (as today) | kinds `[post.comment, post.decision]` |
| 6 | fay (person) | none | none | no grant | 403 as today |
| 7 | `ana-bot` (agent seat, sponsored by ana, no team) | none | none | no grant. Ana's teams give nothing to the agent (recommendation to Q3). | 403 for the agent. Ana still reads what the agent owns by sponsorship (unchanged). |
| 8 | `ben-bot` (agent seat, member of writers) | none | writers | `write`, kinds `[]` | kinds `[post.comment]` |
| 9 | `adm` (tenant administrator) | none | reviewers | access: administrator, no grant needed (unchanged). Kinds from the effective grant: `[post.decision]` (rule 1) | `verbs read,write`; kinds `[post.comment, post.decision]` |
| 10 | `own` (owner of `orders`) | none | readers | access: owner (unchanged). Effective grant `read`, so no kinds | kinds `[post.comment]` |
| 11 | gil, on `ops-log`, an operator-made pin with no owner and the same rules; `reviewers` has `write`, `[post.decision]` there | none | reviewers | access: operator-made pin (unchanged). Kinds `[post.decision]` | kinds `[post.comment, post.decision]` |

Example 12, a seat removed from a team while holding a ticket, is scenario S4 (§7).

**Routes (all tenant plane, bearer of the organization, tenant taken from the token; D-S2 style uniform refusals).**

| Route | Who | Purpose |
|---|---|---|
| `GET /api/v1/tenant/teams` | any seat with `read`: administrator sees all; others see the teams they belong to | list teams, with member and grant counts |
| `POST /api/v1/tenant/teams` `{name}` | administrator with `manage` | create |
| `PATCH` / `DELETE /api/v1/tenant/teams/{name}` | administrator with `manage` | rename; delete (cascades members and team grants) |
| `PUT` / `DELETE /api/v1/tenant/teams/{name}/members/{username}` | administrator with `manage` (Q4) | add or remove a seat |
| `PUT /api/v1/tenant/teams/{name}/grants` `{namespace, access, kinds?}`; `DELETE ...?namespace=` | administrator with `manage`; the owner of the namespace, for `access` up to the owner's caps and with no `kinds` | set or remove a team grant |
| `GET /api/v1/tenant/access?username=&namespace=&verb=&kind=` | administrator with `manage`; a seat for itself | read-only "may this seat do this?" answer: the effective grant, its source, and the ticket `kinds` that would be minted. It changes nothing. This is the answer to "who, which namespace, which kind or verb". |

- The existing `GET /api/v1/tenant/grants` also returns team grants, each with `source` (`direct` or the team name), and every direct grant says `replaces_team: true` when a team grant exists for the pair. The CLI `grants` verb shows both. `POST` and `DELETE` follow rule 8.
- `kinds` on a team grant is for the operator and administrators with `manage` only, the same rule as `mayGrantKinds` (`allowedkinds.go:155`). An application is refused for all team routes (Q4).
- Every change of a team, a member or a team grant MUST be logged with the caller, as `namespace-allowed-kinds` is (`allowedkinds.go:89`).
- The grant dialog and the Grants page MUST show the effective grant with its source. When a direct grant is saved on a namespace where a team gives more, the dialog MUST say what the seat loses.

### 6.4 State and concurrency

- A team change and a ticket mint are two transactions. The mint reads the rows in one statement set per request (the direct row and the team rows in one query), so it sees one state of the grants. A change that lands a moment later is seen by the next ticket.
- A seat that is removed from the organization is removed from its teams by the cascade (`statefs_team_member.membership_id`). Its tickets live on until they end (S4).
- A team grant write takes the same share lock on the pin as a seat grant (`grantPin`, `identity.go:1041`), so a team grant cannot land after a tenant move that the API checked before.

## 7. Invariants and failure modes

**Invariants**

- **I-1** A seat reaches a namespace only in its own organization. A team, its seats and its grants are in one tenant, in the database and in the route.
- **I-2** For one seat and one namespace there is exactly one effective grant, or none. A direct grant, when it exists, is the effective grant and no team grant is read.
- **I-3** Two teams never cancel each other. The result does not depend on the order of rows or of teams.
- **I-4** A team never gives more than the namespace rules allow. The kinds go through `ForWriter` as today.
- **I-5** Being able to change a team never gives a seat access to the namespaces of the team. The manager gets access only by its own grants.
- **I-6** The ticket route, the namespace listing, the namespace meta check, the grants list and the graph give the same answer for the same seat and namespace. This is already false today in one case: a sponsor with `read` gets a read ticket and sees the pin in the listings (`nsclasses.go:141`, `scopes.go:299`), but the meta check uses only `sponsorOwns` (`namespaces.go:866`) and hides it. Step 1 fixes that case.
- **I-7** The ticket format and the member check do not change. Absence of teams is the same as today.

**Scenarios**

- **S1 — Two teams, different grants, one namespace.** Example 1. The seat gets the union. Holds I-3 and I-4.
- **S2 — A direct grant that gives less.** Example 3. `cy` is in `reviewers`, then an administrator saves a direct `read`. The next ticket has `read` only. A write ticket is refused with 403. Holds I-2.
- **S3 — An agent seat whose person is in a team.** Example 7. The agent has its own seat, with no team, so it has no access. The person's teams do not flow to the agent, and the sponsorship gives the agent nothing on the person's namespaces (`PERMISSIONS.md:359`). The person still reads, or owns, what the agent owns, by sponsorship, as today. To give the agent access, add the agent seat to the team, or give it a direct grant. Holds I-1 and I-5.
- **S4 — A member removed from a team while holding a ticket.** At 10:00:00 an administrator removes ana from `reviewers`. Her ticket minted at 09:58:30 (end 10:03:30) still works until 10:03:30, and the member accepts it until 10:04:00 (`DefaultSkew`, `verifier.go:26`). A ticket asked for at 10:00:01 has `readers` access only. This is the same delay as a revoked direct grant today (`PERMISSIONS.md`, "A change can take some minutes", §5.7), so it is not a new risk. A live read stream (SSE) ends at its ticket end. Q7 asks whether this is enough.
- **S5 — A team grant on a namespace that is deleted and made again.** The new pin has a new incarnation, so the old team grant gives nothing, even if the delete did not remove it. Holds I-1.
- **S6 — The directory cannot read the team rows.** The mint fails with 500 and makes no ticket. A ticket with no list has no limit, so the failure must never fall back to "no rules" (the same rule as `ticketKinds`, `allowedkinds.go:190`).
- **S7 — A team administrator adds themselves.** Only administrators with `manage` manage teams in the recommendation (Q4). They have access to everything anyway. If a team maintainer role is added later, it MUST NOT be able to add the maintainer to a team that has more access than the maintainer, and MUST NOT set kinds.
- **S8 — A rollback to a directory with no teams.** The seats keep only their direct grants. Less access, no more. The three tables stay in the database. Namespaces that the old directory deletes and makes again, or repins to another group, get a new incarnation, so after a roll-forward their old team grants give nothing.
- **S9 — An owner removes a direct grant of a seat in a team.** Refused by rule 8 (example 3: deleting `cy`'s `read` would give `cy` the `write` and `post.decision` of `reviewers`).

## 8. Cross-cutting considerations

- **Durability and recovery:** The three tables are in the directory database, with the grants. A restore of the database restores the teams with them. Nothing is stored on the member. The ticket is the same, so a member restart changes nothing.
- **Replication and consistency:** No effect on the feed, fencing or forks. The member learns nothing about teams. The directory resolves at mint time, so one directory state answers each request (§6.4).
- **Compatibility:** The ticket, the member, the API of grants and the existing tables do not change. New routes only. A new directory with an old member works. An old directory ignores the new tables (S8). The console shows the Teams page only when the route exists.
- **Security and tenancy:** The new trust surface is who may change a team. Escalation paths and answers: (1) a person who manages a team adds themselves: only administrators with `manage` manage teams, and a later maintainer role has the limits of S7; (2) an owner gives a team a grant on a namespace they own: allowed up to the owner's caps, and the owner cannot set `kinds`, because an agent owns what it makes (`PERMISSIONS.md:592`); (3) a seat from another organization in a team: refused by the composite keys (§6.2) and by the route, which takes the tenant from the token; (4) an application: refused on every team route until a ruling (Q4), as for `kinds` (`PERMISSIONS.md:408`); (5) an agent seat gains access through a person's team: it does not (Q3); (6) a team is used as a way to reach a hidden namespace: the listing and the meta check use the same resolver (I-6), so a namespace shows only to seats that a ticket would serve; (7) `act_as`: the application's own teams are not read. The subject's seat is resolved, and the application name is for the record only (D-A12); (8) an owner deletes a direct `read` grant of a seat in a team, and the seat gets the team's `write` and kinds back: refused by rule 8, which keeps the decision on `by_grant` kinds with the administrators (`PERMISSIONS.md:592`); (9) a stale team grant on a namespace made again with an old name: inert by the incarnation (§6.2).
- **Operability:** Each team change goes to the event log with the caller. The console and the access route show the source of an effective grant, so an operator can answer "why does this seat have this access". Metric: a count of tickets by source (`direct`, `team`) is proposed. If the resolver fails, the mint fails with 500 and the existing internal-error log and counter apply.
- **Performance and resources:** The ticket route reads the direct row and the team rows in one query (§6.4) instead of the direct row alone. The team part joins two small indexed tables (`statefs_team_member` by seat, `statefs_team_grant` by team and namespace). No effect on append. The cost is not measured. A measurement of ticket mint latency before and after, on the kind rig with 1000 teams of 100 seats, is in the test plan.

## 9. Test plan

- **Oracles (to be written):**
  - `TestResolveGrant` — a table of the examples in §6.3 and the scenarios S1 to S3, run on the Go resolver (I-2, I-3).
  - `TestEffectiveGrantViewMatchesResolver` — the same table on a real PostgreSQL (`*_pg_test.go` pattern, like `allowedkinds_pg_test.go`), so the SQL view and the Go function cannot disagree (I-6).
  - `TestTicketWithTeams` — `handleTicket` for the nine examples, and the ticket payload has the same fields as today (I-7).
  - `TestListingMatchesTicket` — for every seat and namespace of the table, the listing, the meta check and the ticket give the same yes or no (I-6).
  - `TestTeamTenantWall` — a seat of another organization cannot be added, by route and by direct SQL (I-1).
  - `TestTeardownDeletesTeamGrants`, `TestTeamGrantIgnoredOnNewIncarnation`, `TestRepinCarriesTeamGrants` (S5, S8, §6.2).
  - `TestMoveDropsTeamGrants`, `TestReverseMoveRestoresTeamGrants` — move then reverse leaves the team grants as before, and removes a team grant made in the target tenant (§6.2).
  - `TestDirectGrantOverTeamNeedsManage` — owner, owner's sponsor and application refused on `POST` and `DELETE` of a direct grant for a seat in a team; administrator allowed (rule 8, S9).
  - `TestTeamGrantUpsertClearsKinds` — read clears kinds; an owner's write keeps them and cannot set them.
  - The read-only sponsor case in `TestListingMatchesTicket` (I-6).
  - `TestTeamRoutesPermissions` — a matrix in the style of `permissions_matrix_test.go`: operator, administrator with and without `manage`, owner, grantee, application, agent.
  - A member test is not needed: the member code does not change.
- **Drills:** a kind-rig run (isolated kubeconfig, explicit `--context`) with two teams and a removal, to confirm S4 with the real 5-minute ticket. No production drill.
- **Gate:** none: not a phase exit.

## 10. Delivery

Proposed, if Option C is ruled. Each step is usable on its own, except where it says otherwise.

1. **The resolver and the tables, with no routes.** Not usable alone: no way to make a team. It lands the migration, `ResolveGrant`, the view, the change of the six readers to use it, and the fix of the meta check for a read-only sponsor (I-6). With no teams, every answer equals today's (I-7). Oracles: `TestResolveGrant`, `TestEffectiveGrantViewMatchesResolver`, `TestListingMatchesTicket`.
2. **Team routes, the access route, rule 8, and the CLI.** Usable by an API client and the CLI: an administrator makes a team, adds seats, sets a team grant, and asks "may this seat do this". The grants list shows `source` and `replaces_team`. Rule 8 lands here, because the first team grant makes a direct grant two-way. New CLI verbs: `teams`, `team members`, `team grants`, `access`. Oracles: `TestTicketWithTeams`, `TestTeamRoutesPermissions`, `TestTeamTenantWall`, `TestDirectGrantOverTeamNeedsManage`, `TestTeamGrantUpsertClearsKinds`.
3. **The Teams page and the changed grant dialog in the home console.** Usable by a person with no API client. Shows the effective grant and its source, and what a direct grant takes away. Verified in the built console by screenshot.
4. **Teardown, repin and move.** Must land with step 2 or before it is released, so a deleted, repinned or moved namespace never keeps a working team grant. Listed apart only because the move code is a different file. Oracles: `TestTeardownDeletesTeamGrants`, `TestTeamGrantIgnoredOnNewIncarnation`, `TestRepinCarriesTeamGrants`, `TestMoveDropsTeamGrants`, `TestReverseMoveRestoresTeamGrants`.
5. **Owners give a team access to their namespace.** Usable alone after step 2. Optional; Q4.
6. **Team maintainers, if ruled.** Not part of the first release.

Registration (ROADMAP, glossary) is not part of this draft.

## 11. Consequences

Proposed, if adopted.

- An administrator changes the access of many seats with one edit, and the graph can show the team.
- The six readers of grants share one resolver. A new reader of `statefs_grant` that does not use it is a defect (I-6). The oracle `TestListingMatchesTicket` stands guard.
- A direct grant now has a second meaning: it replaces the teams. A saved direct grant can take access away from a seat that had it by a team. The console shows this before it saves.
- A removal from a team is as slow as a revoked grant: up to the ticket life, plus the skew.
- The word "team" now has two meanings in the docs: the display label of an enrollment policy, and this entity. The label stays display only.
- No deny rules, no nesting, no actions beyond `read` and `write` for now.

## 12. Open questions

- **Q1. Ruled 2026-12-17.**
  - *Problem:* a seat is in two teams, and both teams have a grant on the same namespace.
  - *Decision:* the effective grant for that seat and namespace is the union of the team grants: the higher access, and the kinds of every team that gives `write` (§6.3 rule 5).
- **Q2. Ruled 2026-12-17.**
  - *Problem:* a seat has a direct grant on a namespace and is also in a team with a grant on it.
  - *Decision:* when a direct grant row exists for the seat and the namespace, it always wins, whole: its `access` and its `kinds`. The team grants are not read. When no direct row exists, the team grants apply (§6.3 rules 3 and 4).
- **Q3.** (c) Do agent seats join teams directly (recommended: yes, they are seats of the organization, and the sponsorship rule is "not symmetric"), or inherit the teams of their sponsor? Inheritance would let an agent that a person runs reach all that the person's teams reach.
- **Q4.** (d) Who may manage a team? Recommended for the first release: administrators with `manage` for teams and members and for team grants; owners for team grants on a namespace they own, with no `kinds`; applications nothing. Later: a team maintainer. Are maintainers wanted at all?
- **Q5.** (e) Nested teams: no (recommended for now), or yes?
- **Q6.** (f) Naming and scope of "action". Recommended: keep "allowed kinds" for row kinds and "verb" for `read` and `write`; call the pair a request. Actions such as cordon, delete, move or share are decided today by capabilities and ownership at the directory routes, not by tickets. Should a grant carry them in a later RFC, or is the current split right?
- **Q7.** (g) How fast must a removal take effect? Recommended: the ticket life (5 minutes, plus 30 seconds), as for a revoked grant today. A faster rule needs a revocation list, and the member would then call the directory or hold a list, which the offline check avoids. Another option: a lower ticket life for a namespace.
- **Q8.** May a direct grant also remove access completely (an access value `none`)? Rule 3 says "more or less". A direct `read` is "less", but not "none". `none` is not a deny rule that beats other grants; it is a direct grant, and it wins only for its own seat. Recommended: yes, as a value of the direct grant only. It needs a change to the `access` values and to every reader of `statefs_grant`.
- **Q9.** The glossary has no entry for seat, grant, ticket or allowed kinds, and the word "member" has two meanings (§1). Add them with this RFC?
- **Q10.** Prior art on direct against group grants has not been checked (§3). Is it wanted before the ruling?
- **Q11.** Rule 8: when a seat is in a team with a grant on the namespace, may an owner, the owner's sponsor or an application create, change or delete that seat's direct grant? Recommended: no, only an administrator with `manage` or the operator, because each such change can give or take what an administrator set on the team.

## 13. Future work

- Team maintainers (Q4) — revisit when an organization asks for a team that its administrators do not manage.
- Nested teams (Q5) — revisit when an organization has more than one level of structure.
- Actions in grants (Q6) — a separate RFC; revisit when an organization needs a grant that limits cordon, delete, move or share.
- Faster removal (Q7) — revisit if an organization needs removal inside one ticket life.
- The team that gave the access, in the ticket for the audit log (`via_team`) — the member stamps `_by` and `_act` today (`node/cmd/statefs-member/stamp.go`). A new ticket field is a format change, so it needs its own decision.
- Teams in the operator console, a read-only listing — revisit with the operator-plane work.
