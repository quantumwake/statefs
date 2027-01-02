# RFC-0039 — Teams: one grant for a set of seats

- **Decision:** Adopted 2026-12-17. Q1 to Q12 ruled 2026-12-17. Q13 (the owner path around rule 8) ruled 2026-12-19 (§12).
- **Build:** ✅ shipped in statefs v0.7.4 (2026-12-19). ⚠️ Caveat: some parts of the spec are not built, and some parts are built in a different way. The [status note](#status-as-built-v074) lists them.
- **Series:** cluster
- **Parent:** [RFC-0011](RFC-0011-identity-model.md) (identities, seats, grants, tickets)
- **Depends on:** [RFC-0035](RFC-0035-allowed-kinds.md) (allowed kinds; its rules do not change), [RFC-0036](RFC-0036-move-and-clone-a-namespace.md) (the group in the ticket; the pin incarnation)
- **Delivered by:** pull requests #31 (step 0), #32 (step 1, and the move part of step 4), #47 (steps 2 and 5, the rest of step 4), #40 (the access views), #36 (step 3), #44 (the permission matrix), #55, #56 and #57 (fixes and the upgrade notes). Released in v0.7.4.
- **Related:** [PERMISSIONS.md](../../cluster/PERMISSIONS.md) §5.8 (the as-built rules), [RFC-0019](RFC-0019-applications-and-application-keys.md) (applications), [RFC-0034](RFC-0034-sponsored-credentials-for-identity-provider-sessions.md) (sponsored credentials). RFC-0040 (organization policy for owner powers, draft) is the way to limit owners (Q13). RFC-0031 (accounts, sign-up and tenancy) defines the organization. The text of RFC-0031 and RFC-0040 is not in this repository at this commit.
- **Verified:** §1 against `main` at `e5f6398` (before the build). The status note against `6c1bf93` (tag v0.7.4).

## Summary

**Problem.** A grant gives one seat access to one namespace. For ten seats on five namespaces, an administrator makes fifty grants. When a person joins or leaves, the administrator must find all of them. No record shows that these seats belong together.

**Decision.** A team is a named set of seats in one organization. A team has grants on namespaces, with the same two fields as a seat grant (`access` and `kinds`). Each seat in the team gets the team grant. A direct grant (this seat, this namespace) always wins over the team grants. It can give more or less. If two teams of a seat have grants on one namespace, the grants add up (union). The directory resolves one effective grant for each ticket. The ticket, the member and the append path do not change.

**Cost.** Three new tables. One resolver that seven existing grant readers must use (§6.5). Six writers that must handle team grants. New routes and a console page. A removal from a team applies at the next ticket. A ticket that exists stays valid for up to 5 minutes 30 seconds. This is the same as for a revoked direct grant today (§7 S4).

**Status.** Built and released in statefs v0.7.4 (2026-12-19). A person can make a team, add seats, give the team a grant, and see each access path in the home console. The [status note](#status-as-built-v074) lists what differs from the spec below.

## Status as built (v0.7.4)

Verified against `6c1bf93` (tag v0.7.4), 2026-12-19. A path that starts with `api/`, `cluster/` or `postgres/` is under `cluster/pkg/`. Other paths start at the repository root. The spec below this note is the decided design. It is not rewritten. This note says where the build differs.

**Delivery by step.**

| Step (§10) | Pull request | State |
|---|---|---|
| 0. Meta check for a `read` sponsor | #31 | ✅ built |
| 1. Tables, view and resolver | #32 | ✅ built |
| 2. Team routes, rules 8 and 9, CLI | #47 | ✅ built. The one-pair access route and the CLI `access` verb are not built |
| 3. Teams page, grant dialog, operator limits dialog | #36 | ✅ built |
| 4. Teardown, repin and move | #32 (move), #47 (teardown, repin) | ✅ built |
| 5. Owners give a team access | #47 | ✅ built |
| 6. Other team roles | none | ⬜ not started, by decision (Q4) |
| Access views (§6.3) | #40, #57 | ✅ built |

### Built

*Data and the resolver*

- **Tables.** `statefs_team`, `statefs_team_member` and `statefs_team_grant`, as in §6.2 (`postgres/schema.sql:1115-1183`). `UNIQUE (id, tenant_id)` on `statefs_membership` is added in a `DO $$` block (`schema.sql:1103-1113`). A team grant is `read` or `write` only: a `CHECK` refuses `none` (`schema.sql:1174`).
- **Team names.** The name is trimmed and stored in NFC. The directory refuses an empty name, the name `direct` in any case, a control character and a format character. The Go check is `CanonicalTeamName` (`cluster/teamname.go:18`). The table has the same rule as a `CHECK` (`schema.sql:1123-1131`).
- **The view is the resolver.** `statefs_effective_grant` (`schema.sql:1236`) gives one row per seat and namespace. The request path reads only the view: `EffectiveGrant` (`postgres/teams.go:21`), `GrantFor` (`postgres/identity.go:1178`) and `KindsFor` (`postgres/allowedkinds.go:63`). `ResolveGrant` (`cluster/teams.go:65`) has no I/O. It is the test oracle: `TestEffectiveGrantViewMatchesResolver` (`postgres/teams_pg_test.go:75`) runs the view and the function on the same rows.
- **Rules 1 to 7.** `SeatAccess` (`cluster/access.go:57`) is the one access rule. `handleTicket` calls it (`api/identity.go:4255`). The access views call it through `AccessFact.Access` (`postgres/access.go:71`). Rule 2: `KindsFor` reads the kinds of the effective `write` grant for each seat, owners and administrators included.
- **Incarnation binding.** A team grant stores the incarnation of the pin. A direct grant now stores it too (`statefs_grant.incarnation`, `schema.sql:249`, filled for old rows at `schema.sql:1212-1219`). The view reads a row only when its incarnation equals the pin's. A grant from an earlier life of the name gives nothing. A stale direct grant does not hide a team grant on the new pin (`TestStaleDirectGrantGivesNothing`, `postgres/teams_gap_pg_test.go`).
- **Direct `none`.** `statefs_grant.access` accepts `read`, `write` or `none` (`statefs_grant_access_values`, `schema.sql:1201`). A direct `none` wins whole (rule 3). It gives no access. It does not reduce the owner, administrator, sponsor or operator-pin paths. The graph omits a direct `none` and the team edge that it hides (`api/identity.go:3180-3230`). The grant list still returns the row.
- **Trashed pins.** The view gives nothing on a pin in the trash. The counts and the listings agree with it (`TestTrashedPinIsAbsentFromGrantAndListing`). Rule 8 still counts a team grant on a trashed pin of the same life (`TeamGrantNames`, `postgres/teams_write.go:306`).

*Routes*

- **Team routes** (`api/server.go:302-309`, handlers in `api/teams.go`). Each route asks `TeamManagePolicy` (`api/teams.go:35`, `:54`). The bearer must hold `read` (`teamDoor`, `api/teams.go:67`). The team routes are not in `clusterSeatRoutes` (`api/identity.go:437`). Thus an application never reaches them. Each change of a team, a team seat or a team grant writes an event with the caller (`noteTeam`, `api/teams.go:413`).
- **Kinds on a team grant.** A body with a `kinds` field needs the action `set_grant_kinds`: an administrator with `manage` or the operator (`api/teams.go:286-303`). With no `kinds` field, a `write` keeps the stored kinds. A change to `read` clears them (`UpsertTeamGrant`, `postgres/teams_write.go:207`).
- **Rule 8** (`refuseDirectOverTeam`, `api/teams.go:470`). The grant routes call it on `DELETE` (`api/identity.go:2801`) and on `POST` (`api/identity.go:2878`). When a team grants the namespace to that seat, only the operator or an administrator with `manage` passes (`mayChangeDirectOverTeam`, `api/teams.go:454`). An application does not pass, also when `tenantAdminPower` is true for it. The 403 text names the team or teams. Proof: `TestDirectGrantOverTeamNeedsManage` (`api/teams_test.go:302`).
- **Rule 9** (`cluster/teampolicy.go`). The port is `TeamManagePolicy.May(caller, subject, action)` (`:75`). The actions are the eight of rule 9 (`:12-19`). The first adapter is `AdminOnly` (`:100`). The fake is `TeamPolicyFake` (`:148`). `TestTeamManagePolicyConformance` (`cluster/teampolicy_test.go:10`) runs the same table on both. No team route reads `is_admin` or `manage` by itself.
- **Step 5, the owner path.** `AdminOnly` lets the owner seat of the namespace set or remove a team grant when the credential holds `own`, up to the other caps it holds, with no kinds (`cluster/teampolicy.go:122-132`). `manage` counts as `own`. A sponsor is not the owner. The route asks the policy first and reads the owner only after `ErrTeamManage` (`allowOwnerGrant`, `api/teams.go:323`). Thus a refused seat does not learn if the namespace exists. Proof: `TestTeamGrantOwnerNeedsOwn` (`api/teams_test.go:496`).
- **Team list.** `GET /api/v1/tenant/teams` gives all teams to the operator and to an administrator with `manage`. Other seats get the teams they are in (`listTeams`, `api/teams.go:93`). A seat's own list omits a team grant that its direct grant of the same life hides, `none` included (`ListTeams`, `postgres/teams_write.go:343`).
- **Grant list.** `GET /api/v1/tenant/grants` returns the direct rows and the team rows. Each row has `source`: `direct` or the team name. A direct row has `replaces_team` when it hides a live team grant (`ListGrants`, `postgres/identity.go:1108`; `Grant`, `postgres/identity.go:191-204`).

*The access views (§6.3)*

- `GET /api/v1/tenant/access/seat?username=` and `GET /api/v1/tenant/access/namespace?namespace=` (`api/server.go:298-299`; `handleSeatAccess`, `api/access.go:234`; `handleNamespaceAccess`, `api/access.go:287`). The namespace view also takes `username=`, to keep one seat.
- **Readers.** An administrator with `manage` and the operator read both views for all seats. A seat reads the seat view for itself. The owner reads the namespace view of a namespace it owns. All others get 404, with the same text as a name that does not exist. An application is refused: the views are not in `clusterSeatRoutes`.
- **Input checks.** A `username`, `namespace` or `cursor` that is not valid UTF-8, holds a NUL, or has a bad escape gets 400. This check runs before the check of the right to read. Thus each caller gets the same 400.
- **Paging.** `cursor` and `limit`. A page holds at most 500 items (`AccessPageMax`, `postgres/access.go:116`). `next` is empty on the last page. The store reads each page in one read-only `REPEATABLE READ` transaction.
- **Answer.** Each item has `effective` (`access`, and `kinds`: the ticket kinds after `ForWriter`, `null` for a `read` item or a namespace with no rules) and `routes`. A seat item has `namespace`, `display_name`, `kind` and `owner` (the owner's username). A namespace item has `username`, `member_kind` and `is_admin`. Route types are `owner`, `admin`, `operator_pin`, `sponsor` (with `via`, the owner's username), `direct` and `team` (with `team`), in that order (`factRoutes`, `api/access.go:87`). A route has `kinds` only for `write`. Each team route has `replaced: true` when a direct row exists, `none` included.
- **Trash.** A namespace in the trash is in neither view. The namespace view answers 404 for it.
- **What the views describe.** The views describe the seat, not a token. An `act_as` token, or an agent whose sponsor is away, can get a refusal at the ticket while the view lists what the seat reaches.
- **Proof.** `TestAccessViewsMatchTicket` (`api/access_test.go:479`): for each seat and namespace, both views agree with the ticket. `TestAccessViewsMatchStoreReads` (`postgres/access_pg_test.go`) and `TestAccessViewsRandomWorlds` (`postgres/access_random_pg_test.go`) prove that the SQL that picks a page gives the same pairs as the one-pair reads.

*Teardown, repin, move (step 4)*

- `Unpin` deletes the pin and the team grants in one statement (`postgres/postgres.go:357-368`). The pending-delete unpin deletes them in its transaction (`postgres/pendingdelete.go:199-203`). The sweep `DeleteGrantsForNamespace` deletes the direct and the team grants (`postgres/identity.go:1494`).
- A repin to another group gives a new incarnation. The same transaction moves the direct grants and the team grants of the old life to it (`postgres/postgres.go:563-578`). A grant of an earlier life stays inert. A repin to the same group changes nothing. Proof: `TestRepinCarriesTeamGrants`, `TestRepinCarriesDirectGrants` (`postgres/teams_life_pg_test.go`).
- A move to another organization deletes the team grants and records them as `team_grants_before` (`deleteTeamGrants`, `postgres/namespacemove.go:782`). The reversal deletes each team grant on the namespace and restores each recorded row whose team still exists (`postgres/namespacemove.go:1236-1250`). The move result names `team_grants`, `team_grants_removed` and `dropped_teams`. Proof: `TestMoveDropsTeamGrantsAndAForwardMoveDoesNotRestoreThem`, `TestReverseMoveRestoresTeamGrants` (`postgres/teams_pg_test.go`).

*Clients and tests*

- Home console: a Teams page, grant sources in the grant dialog, and the access paths of a seat and of a namespace (PR #36). Operator console: the namespace limits window shows each account once, with its effective grant and its source (`ui/src/components/namespaces/NamespaceLimitsDialog.jsx`).
- CLI: `statefs teams` with `create`, `rename`, `delete`, `members add|remove` and `grants set|remove` (`cli/internal/verbs/teams.go`). `statefs grants` shows `SOURCE` and `REPLACES` (`cli/internal/verbs/grants.go:91`). The Go client `Grant` has `Source` and `ReplacesTeam` (`client/named.go:299-307`).
- The permission matrix runs each actor against the team routes, rule 8, and the Q13 sequence, on a fake and on PostgreSQL (`TestPermissionMatrixFull`, `TestPermissionMatrixPostgres`, `api/matrix_full_test.go`; the team cells in `api/matrix_teams_test.go`).

### Not built

- **A route that writes a direct `none`.** `POST /api/v1/tenant/grants` refuses each access other than `read` and `write` with 400 "access must be read or write" (`api/identity.go:2834`). The CLI refuses it too (`cli/internal/verbs/grants.go:31-32`). Thus the grant routes, the CLI and the consoles do not write `none` (Q8 asked for this). The store, the view, the listings and the move honor a stored `none`. The tests write `none` with SQL (`api/matrix_world_test.go:744`).
- **The one-pair access route** `GET /api/v1/tenant/access?username=&namespace=&verb=&kind=` (§6.3 routes table). No such route is in `api/server.go`. The namespace view with `username=` gives the effective access and the ticket kinds of one seat on one namespace. It takes no `verb` or `kind`.
- **The CLI `access` verb** (§6.5 C2). Not in `cli/internal/verbs`. The Go client has no call for the access views.
- **Route type `join`.** It waits for RFC-0040 step 5, as §6.3 says.
- **A metric of tickets by source** (§8 Operability, proposed). Not built.
- **Mint latency measured on the kind rig** (§8, §9 Drills). The repository holds benchmarks (`BenchmarkGrantRead`, `BenchmarkNamespaceList`, `postgres/teams_bench_test.go`; `BenchmarkAccessViews`, `postgres/access_bench_test.go`; `BenchmarkResolveGrant`, `cluster/teams_bench_test.go`). The grant-read benchmark loads 1,000 teams of 100 seats. No result and no kind-rig drill report is in the repository.

### Where the spec is superseded

- **§6.1 C3 and C4, §6.5 R1 and R2.** The ticket does not call `ResolveGrant`. It reads the view through `GrantFor` and `KindsFor`. `ResolveGrant` is the oracle of the view. The diagram below shows the build.
- **§6.3 rule 5, the order of kinds.** The kinds of the `write` team grants are in byte order of the team name, then in the order inside that team. Each kind is kept once. The source is the team names in byte order (`COLLATE "C"` in the view, `strings.Compare` in `ResolveGrant`).
- **§6.4, one query.** Each read of the view reads the direct row and the team rows in one statement. The mint makes two reads, `GrantFor` for the access and then `KindsFor` for the kinds. They are not in one transaction.
- **§6.5 R4 and R5.** The listings do not join the view. They use `seatGrantVisible` (`postgres/nsclasses.go:123`), the same rule written so that the planner starts at the seat. A join on the view read each team grant first. `TestListingMatchesTicket` (`postgres/teams_pg_test.go:229`) checks that the listings agree with the ticket.
- **§6.2, a direct grant has no incarnation.** v0.7.4 adds `statefs_grant.incarnation`. Thus a stale direct grant of an earlier life gives nothing and hides no team grant.
- **§6.2 Rollback, §7 S8, §11.** The spec says that a rollback past this RFC is not supported once a direct `none` exists. The release gives a rollback in two steps (below).
- **§6.3 access views, answer shape.** `owner` is the owner's username. `display_name` is added. `via` is on the `sponsor` route only. A route has `kinds` only for `write`.

### Upgrade and rollback

- **Upgrade.** The schema run fills `statefs_grant.incarnation` from the pin of each grant. A grant whose pin is gone gets a new random value, so it matches no later pin. Then the column becomes `NOT NULL`. During the rolling update, a v0.7.3 pod cannot write a grant, because it does not set `incarnation`. Reads are not affected. The window ends when the last old pod stops.
- **The access check.** `statefs_grant_access_values` is added `NOT VALID`, so a stored row with another value does not stop the directory. Validate it after the read-only count `SELECT access, count(*) FROM statefs_grant GROUP BY access`.
- **Rollback to v0.7.3.** Do two steps in the directory database before the v0.7.3 pods start. v0.7.3 cannot write a grant on this schema, and it reads a direct `none` as `read`.

  ```sql
  DELETE FROM statefs_grant WHERE access = 'none';
  ALTER TABLE statefs_grant ALTER COLUMN incarnation DROP NOT NULL;
  ```

  A deleted `none` row leaves the seat with no direct grant. v0.7.3 has no teams, so the seat then has no access there. v0.7.3 ignores the three team tables. A later upgrade fills the empty `incarnation` values again.

**C3 — components, as built.** The request path and the listings read the database. The Go resolver is only the oracle in the tests.

```mermaid
flowchart TB
  tk["handleTicket"] --> sa["SeatAccess<br/>(one access rule)"]
  av["access views<br/>seat and namespace"] --> sa
  sa --> gf["GrantFor"]
  tk --> kf["KindsFor"]
  gf --> v["statefs_effective_grant<br/>(SQL view)"]
  kf --> v
  ls["listings<br/>FindByScope, tenantNamespaceBase"] --> sv["seatGrantVisible<br/>(same rule, inline SQL)"]
  v --> db[("statefs_grant<br/>and the three team tables")]
  lg["ListGrants<br/>(stored rows, with source)"] --> db
  sv --> db
  rg["ResolveGrant<br/>(Go, test oracle only)"] -. "same answers, checked by tests" .- v
```

Not shown: the team routes, the policy port and the graph. They do not decide access.

## 1. Context

**The problem.** Access today is a list of grants per seat. No record can say "the reviewers can write decisions in these namespaces". The administrator repeats the same grant for each seat. To change the access of a group, the administrator edits each row. A missed row gives access that nobody wants.

**The direction (2026-12-17, paraphrased).** The organization is the correct wall. In the organization, a team has access to one or more namespaces. Each seat in the team gets the same access. A direct grant to a seat on a namespace is more specific, so it wins. It can give more or less than the team. For each request, the directory must know who asks, which namespace, and which record kind or action the caller wants.

**Code today (`e5f6398`).**

*Organizations, seats and identities*

- An organization is a tenant: `statefs_tenant` (`cluster/pkg/postgres/schema.sql:156`). "Organization" is the display word. "Tenant" stays in the API and the engine (RFC-0011 §2, `docs/rfcs/cluster/RFC-0011-identity-model.md:33`).
- An identity is a person, a service or an agent: `statefs_identity.kind` (`schema.sql:165-171`; `auth.Identity.Kind`, `cluster/pkg/auth/identity.go:73`).
- A seat is a row of `statefs_membership` (`schema.sql:223`). It is one identity in one tenant, with `is_admin` and `UNIQUE (identity_id, tenant_id)`. Ownership and grants attach to the seat. The tenant routes call a seat a member (`/api/v1/tenant/members`, `cluster/pkg/api/server.go:271`). "Member" also names a node of a replication group (`statefs-member`). Thus this RFC says "seat", and does not use "member" alone.
- A seat can have a sponsor: `statefs_membership.sponsor_id` (`schema.sql:305`). The invitation sets the sponsor access, `read` or `own` (`statefs_invitation.sponsor_access`, `schema.sql:285`). The sponsor reads, or acts as owner of, the namespaces that the sponsored seat owns. This is "not symmetric": an agent gets nothing on the namespaces of its sponsor (`docs/cluster/PERMISSIONS.md:359`; `sponsorAccess`, `cluster/pkg/api/invitations.go:672`).
- An enrollment policy has a free-form label `team`. It is "display, never authorization" (`docs/cluster/ENROLLMENT.md:218`). It has no relation to the team of this RFC.

*A grant today*

- `statefs_grant (membership_id, namespace, access, kinds, created_by, created_at)`, key `(membership_id, namespace)` (`schema.sql:237-246`). `kinds` is `NOT NULL DEFAULT '[]'` (`schema.sql:411`). `access` is `read` or `write`. `write` includes `read`.
- A grant has no foreign key to the pin. `DeleteGrantsForNamespace` deletes the grants of a deleted namespace (`cluster/pkg/postgres/identity.go:1443`). This sweep is best effort. It runs after the unpin, outside that transaction, and it only logs a failure (`cluster/pkg/api/namespaces.go:1331-1345`). The removal of a seat deletes its grants by cascade (`RemoveMembership`, `identity.go:673`).
- Seven places read `statefs_grant`. §6.5 lists each one with its callers. A listing must show what a ticket gives (D-A10, `docs/cluster/PERMISSIONS.md:419`).
- A move of a namespace to another tenant reads and writes grants (`planGrantsForMove`, `cluster/pkg/postgres/namespacemove.go:558`). The execute step deletes the grants of the namespace (`namespacemove.go:717`). The reversal restores the pin, deletes the grants again, and restores the grants from the audit row (`grants_before`, `namespacemove.go:1074`). A move and then its reversal must change nothing (`namespacemove.go:539-549`).

*How the directory makes a ticket*

- `GET /auth/ticket?ns=&verbs=` is `handleTicket` (`cluster/pkg/api/identity.go:3979`). The subject is the seat in the acting token (`id.MembershipID`).
- Step 1 is the tenant wall (`nsTenant != id.TenantID`, 403). Step 2 is `namespaceNeedsGrant` (`identity.go:3966`). A seat needs a grant, except when it owns the namespace, is a tenant administrator, or the namespace is an operator-made pin with no owner.
- A sponsor reads or owns through `sponsorGrant` (`invitations.go:697`). A grant "can give more than a sponsorship that only reads, never less" (`identity.go:4141-4155`).
- Then `ticketKinds` (`cluster/pkg/api/allowedkinds.go:192`) runs for each caller, with or without a grant check (called at `identity.go:4172`). It joins the namespace rules and the grant kinds with `AllowedKinds.ForWriter` (`cluster/pkg/cluster/allowedkinds.go:40`). It reads the grant with `KindsFor` (`cluster/pkg/postgres/allowedkinds.go:62`). `KindsFor` reads only the direct row with `access = 'write'`.
- The ticket payload has `sub`, `user` (the seat id), `tenant`, `ns`, `verbs`, `exp`, `act`, `act_membership`, `kinds` and `group` (`pkg/ticket/ticket.go:27`). `verbs` is a subset of `read` and `write`. `kinds: nil` means no limit.
- A ticket lives 5 minutes, unless the installation sets a different time (`identity.go:256-257`). A ticket never lives longer than the acting token (`identity.go:4187`). The acting token lives 15 minutes (`identity.go:226`). The member accepts a ticket for 30 seconds after its end (`pkg/ticket/verifier.go:26`). The directory reads the grants again at each mint. Thus the acting token does not keep an old grant alive.
- The member keeps no rules. `refuseKinds` compares the `kind` of each row with the ticket (`node/cmd/statefs-member/kinds.go:32`, called at `state_routes.go:219`).
- `act_as`: the ticket carries the name of the application for the record only. "The actor is for the record, not for the gate" (D-A12, comment at `identity.go:4192-4196`; `auth.Identity.Actor`, `cluster/pkg/auth/identity.go:89`).

*Who can change grants*

- `handleGrants` (`identity.go:2686`). An owner (cap `own`) can grant on a namespace that it owns, up to its own caps. A tenant administrator with `manage` can grant on all namespaces.
- `DELETE`: an owner, the sponsor of the owner with `sponsor_access: own` (`ownsNamespace`, `identity.go:2894`; `sponsorOwns`, `invitations.go:692`) and an application (`tenantAdminPower`, `identity.go:2702`) can delete any grant of any seat on the namespace. The code says "removing a grant only narrows a seat" (`identity.go:2730`). With teams, this is false (§6.3 rule 8).
- "Administrator with `manage`" in this RFC means a tenant administrator: an admin seat of the organization (`is_admin`) whose token has the cap `manage`. In the home console, this administrator sets the allowed kinds (`kindRulesAdmin`, `allowedkinds.go:114-119`) and the kinds of a grant (`mayGrantKinds`, `allowedkinds.go:155-160`) on each namespace of the organization, not only on the namespaces that it made. The operator can do the same on each namespace.
- Today the owner of a namespace, and its sponsor, cannot set the allowed kinds or the kinds of a grant (`PERMISSIONS.md:43`, table at `PERMISSIONS.md:584-591`; RFC-0035 §180). The recorded reason: an agent owns the namespaces that it makes, so it could give itself each kind (`PERMISSIONS.md:592`). This RFC keeps the rule (Q12).

*The console*

- The home console has a Members page, a Grants page and a grant dialog (`user-ui/src/org/pages/Members.jsx`, `Grants.jsx`, `dialogs/GrantDialog.jsx`). The menu is `user-ui/src/org/sections.js`. The API calls are `user-ui/src/api.js:376-385`. No team entity exists in `user-ui/src` or in `cluster/`. The word occurs as the enrollment label, as a Slack field (`team`, `team_name`, `user-ui/src/lib/pluginPeople.js:110-111`) and in two comments (`api/identity.go:3963`, `api/invitations.go:648`).

*What "action" means today*

- The ticket knows two verbs, `read` and `write`. For `write`, it has a list of row kinds. The directory does not get the kind of the row at mint time. It puts the allowed list in the ticket, and the member compares each row.
- Other actions (cordon, delete, move, set durability, set allowed kinds, share) are not in the ticket. The directory routes decide them from capabilities (`read`, `write`, `own`, `manage`; `cluster/pkg/auth/identity.go:14-17`) and ownership (`PERMISSIONS.md:125-150`). A grant does not carry them.
- The signed-action draft (RFC-0038) is about how a person approves a gated step. It is not about actions on a namespace. No design puts actions other than `read` and `write` in a grant. This RFC keeps them for later (§13, Q6).

**Already decided.**

- Allowed kinds (RFC-0035): `everyone`, `by_grant`, `ForWriter`, the ticket `kinds` list and the member check do not change. A team grant has the same `kinds` field as a seat grant. The resolver output goes into `ForWriter`.
- The existing grant rows and the ticket format do not change. For a seat and a namespace with no team grant, the ticket is byte for byte the same as today. A team grant changes the content of the ticket (the verbs and the kinds, examples 1 and 9), not its format.
- The read and write paths on the member do not change.
- An application cannot set kinds (`PERMISSIONS.md:408`, RFC-0035). This RFC keeps this rule.

**Vocabulary.** These terms go into the glossary (Q9). This repository has no glossary file at this commit; the entries live here, and the statefs-enterprise glossary copies them when it registers this RFC.

- **seat** — one identity (person, agent or service) in one organization: a row of `statefs_membership`. The tenant routes call it a member.
- **member** — two meanings: a seat (in the tenant routes), and a node of a replication group (`statefs-member`). Say "seat" for the first.
- **grant** — the access of a seat (or, with this RFC, a team) on one namespace: `access` (`read`, `write`, or for a direct grant `none`) and `kinds`.
- **ticket** — a short-lived signed token that the directory mints for one seat, one namespace and some verbs. The member checks it offline.
- **allowed kinds** — the rules of a namespace for the `kind` of its rows: `everyone` and `by_grant` (RFC-0035).
- **team** — a named set of seats of one organization. It has grants. It has no credentials and no identity.
- **team grant** — a grant of a team on a namespace: `access` and `kinds`, as for a seat grant.
- **direct grant** — the existing grant of one seat on one namespace.
- **effective grant** — the one grant that the directory resolves for a seat and a namespace, from the direct grant and the team grants. The directory makes the ticket from it.

## 2. Goals and non-goals

**Goals**

- An administrator can make a team, add seats, and give the team a grant on a namespace. Each seat in the team then has that grant.
- A seat can have a direct grant. On its namespace, the direct grant replaces what the teams give. It can give more or less.
- For one seat and one namespace, the directory always gives exactly one effective grant, and its source.
- All readers of grants give the same answer for the same seat and namespace (§6.5).
- A team cannot cross the wall of the organization.
- A namespace and a seat with no team grant work exactly as today (after the defect fix of step 0, §10).

**Non-goals**

- Nested teams (§3 Option E; Q5).
- Deny rules that win over a direct grant (§3 Option F).
- Actions other than `read` and `write` in the grant (§13, Q6).
- A removal faster than the ticket life (§13, Q7).
- Teams across organizations (§3 Option B).
- Changes to the access decision of the owner, administrator, sponsor and operator-pin paths of `handleTicket`. They stay as they are. Their kinds come from the effective grant (rule 2). With no team grant, that is the direct grant, as today.

## 3. Options considered

### Option A — No change: grants per seat only

Keep one grant row per seat and namespace.

- **For:** no change. The model is small. Each reader of grants is correct now.
- **Against:** the work grows with seats × namespaces. No record shows that a set of seats belongs together. Thus the console graph and the grant list cannot show it.
- **Cost:** nothing to build. Each future change of access costs work.

### Option B — A team is a separate organization — rejected

Make each team a tenant, and share namespaces between tenants.

The tenant wall is the hard boundary. The directory answers a ticket for a namespace in another tenant as a namespace that is not pinned (`identity.go`). Credentials stay bound to the tenant where they were minted (D-A7). A share across the wall needs a grant that crosses the wall. The wall exists to prevent this. Rejected.

### Option C — Team tables and one resolver (adopted)

Three new tables (§6.2). The ticket route asks one resolver for the effective grant of the seat on the namespace. The resolver gives the direct grant if one exists. Else it gives the union of the team grants.

- **For:** one place changes the access of many seats. The precedence rule is one check. The ticket, the member and the append path do not change. A removal of a seat from a team needs no row per namespace.
- **Against:** each reader of `statefs_grant` must use the resolver. If one reader does not, a listing shows what a ticket refuses, or the opposite. Seven readers exist (§6.5).
- **Cost:** the resolver and its tests, a SQL view for the readers that join in SQL, three tables, routes and one console page.

### Option D — A team is a template that writes seat grants

When a seat joins a team, copy the team grants into `statefs_grant` rows for that seat. Nothing else changes.

- **For:** the readers stay as they are. The ticket path does not change.
- **Against:**
  - The key `(membership_id, namespace)` allows one row. A direct grant and a copied team grant for the same pair overwrite each other. Rule 3 then cannot be told from rule 2.
  - Two teams on one namespace need the union at write time.
  - A change of a team grant writes one row per seat.
  - A removal must delete exactly the rows that the team made. Each row then needs a provenance column, and the key must change.
  - The team and its copies can drift apart.
- **Cost:** a new key on a table that three writers write with `ON CONFLICT (membership_id, namespace)` (`identity.go:1022`, `postgres/allowedkinds.go:105`, `namespacemove.go:802`). This is more risk than the resolver.

### Option E — Nested teams (a team in a team) — rejected (Q5)

The resolver must walk a tree. It needs a cycle check. The answer to "why does this seat have this grant" needs a path. The first version does not need nesting. A later change can flatten nested teams without a format change. Not ruled out: Q5.

### Option F — Deny rules that win over a direct grant — rejected

A deny that wins over all grants makes the result depend on all rows, not on the most specific row. The rule of §1 is simpler: the more specific grant wins. A direct `read` grant gives less. Q8 asks if a direct grant can also remove all access.

### Comparison

| | A: none | C: resolver | D: copy |
|---|---|---|---|
| One edit changes many seats | no | yes | yes, by writing rows |
| Direct wins over team | not needed | one rule in the resolver | needs a provenance column and a new key |
| Two teams on one namespace | not needed | computed on read | computed on write |
| Readers of grants change | no | seven | no |
| Ticket and member change | no | no | no |
| Risk to existing `ON CONFLICT` writers | none | none | high |
| Answer to "why this access" | the row | the resolver gives the source | the provenance column |

### Prior art

Not researched (Q10: not necessary). One page of the GitHub documentation does not say how a team permission and a direct permission combine. Thus this RFC makes no claim. Before the decision, examine how other systems rank a direct grant against a group grant (Q10).

## 4. Decision

Option C is adopted. A team lives in one organization. It has grants on namespaces. Each seat of the team gets the same grant. The directory resolves one effective grant per seat and namespace. If a direct grant exists, it replaces the team grants whole. Else the effective grant is the union of the team grants. All open questions are ruled (§12).

## 5. Rationale

The rule of §1 is an order: the most specific grant wins. An order needs exactly one winner per seat and namespace. Option C finds that winner at the one place where the directory decides all access: the ticket mint. The result goes into the ticket that exists. Option D tries to keep the readers as they are. But two sources must then share the key of the grant row.

The union between teams (Q1) is the one choice that §1 does not make. Reasons for the union (the higher `access`, and the kinds of each team that gives `write`):

- The model has no order between two teams. Thus no order can decide.
- The union does not depend on the order of rows.
- The only way to remove access is the direct grant. This is the rule of §1.

**Whole replacement, not per field (Q2).** `statefs_grant.kinds` is `NOT NULL DEFAULT '[]'` (`schema.sql:411`). An empty list means "no `by_grant` kinds". It cannot mean "not set". A rule per field needs a column that can be null. Each existing grant would then read as "kinds set to nothing". Whole replacement works with the data as it is. Its cost: a new direct `write` grant with no kinds removes the kinds that a team gives. The console must show this (§6.3).

**Assumptions that change the answer.**

- If organizations need a team role other than administrator (Q4: later), add it as an adapter behind `TeamManagePolicy` (§6.3 rule 9) and reopen the escalation rules of §8.
- If a direct grant must remove all access from a seat, the grant needs the value `none` (Q8).
- If a removal must stop a ticket that exists, a revocation list is necessary. The member then cannot check the ticket offline (Q7).

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — one picture.** A person asks for a ticket for a namespace. The directory examines the seat of that person, its direct grant and its teams. It gives one ticket that says what the person can do. The member reads only the ticket.

```mermaid
flowchart LR
  who["a seat asks for a ticket<br/>for one namespace"] --> dir{"the directory:<br/>direct grant first,<br/>else the teams"}
  dir --> t["one ticket:<br/>read or write,<br/>and the kinds"]
  t --> m["the member checks<br/>each row against the ticket"]
```

Not shown: the organization wall, owners, administrators and sponsors. The directory decides them before the grant (§6.3).

**C1 — context.** The actors around the directory.

```mermaid
flowchart TB
  admin["organization administrator"] -->|"makes teams, adds seats,<br/>sets team grants"| home["home console"]
  owner["namespace owner"] -->|"gives a team access<br/>to a namespace it owns"| home
  home --> dir["directory"]
  seat["person or agent seat"] -->|"asks for a ticket"| dir
  dir --- pg[("directory database")]
  seat -->|"rows + ticket"| member["node member"]
  dir -. "signs the ticket" .-> member
```

Not shown: the operator console, the query service and applications.

**C2 — containers.** What runs where. What is new.

```mermaid
flowchart TB
  ui["home console<br/>[new] Teams page<br/>[changed] Grants page, grant dialog"] --> api["directory API<br/>[new] /api/v1/tenant/teams routes<br/>[changed] handleTicket, listings, grants"]
  api --> res["[new] grant resolver<br/>(one function, one SQL view)"]
  res --> db[("directory database<br/>[new] statefs_team<br/>[new] statefs_team_member<br/>[new] statefs_team_grant<br/>statefs_grant (unchanged)")]
  api --> tk["ticket (unchanged format)"]
  tk --> member["node member (unchanged)"]
```

Not shown: the state of the member, replication and the query service. None of them read grants.

**C3 — components.** In the directory: the seven readers of grants and the one resolver (§6.5).

```mermaid
flowchart TB
  hT["R1 handleTicket"] --> R
  hK["R2 ticketKinds / KindsFor"] --> R
  hM["R3 metaVisibleTo"] --> R
  hL["R4 FindByScope<br/>R5 tenantNamespaceBase"] --> V
  hG["R6 TenantGrantCounts"] --> V
  hLG["R7 ListGrants"] --> V
  R["cluster.ResolveGrant<br/>(pure Go, table-tested)"]
  V["statefs_effective_grant<br/>(SQL view)"]
  R --- Q["store: direct row and team rows<br/>(one query)"]
  V --- DB[("statefs_grant + the three team tables")]
  Q --- DB
```

Not shown: the writers of grants (§6.5 W1-W6). A test runs the Go resolver and the SQL view on the same cases. Thus they cannot disagree (§9).

**C4 — code: a ticket request.** The path where the decision occurs. The existing steps of `handleTicket` keep their order. The new step replaces the `GrantFor` call and the `KindsFor` read.

```mermaid
sequenceDiagram
  participant C as caller (seat)
  participant H as handleTicket
  participant S as store
  participant R as ResolveGrant
  participant M as member
  C->>H: GET /auth/ticket?ns=orders&verbs=read,write
  H->>S: NamespacePin(orders)
  S-->>H: tenant, owner, group, allowed_kinds, incarnation
  Note over H: wall: namespace in the tenant of the token
  Note over H: owner, administrator, operator-made pin: no grant needed (unchanged)
  H->>S: direct row and team rows (one query)
  S-->>H: rows
  H->>R: direct, team rows
  R-->>H: access, kinds, source (direct or team names)
  Note over H: sponsor access and effective access: the higher wins (unchanged)
  Note over H: check each verb
  Note over H: ForWriter(allowed_kinds, effective kinds) gives the ticket kinds (unchanged)
  H-->>C: ticket (same format)
  C->>M: rows + ticket
  M-->>C: stored, or 403 kind_not_allowed (unchanged)
```

Not shown: the trash, move and cordon checks, the sponsor lookup and the signature. They do not change.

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
-- statefs_membership gets UNIQUE (id, tenant_id), so the pair can be a foreign key.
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
    team_id     UUID NOT NULL REFERENCES statefs_team(id) ON DELETE CASCADE,
    namespace   TEXT NOT NULL,
    access      TEXT NOT NULL DEFAULT 'read',       -- read | write
    kinds       JSONB NOT NULL DEFAULT '[]'::jsonb, -- same meaning as statefs_grant.kinds
    incarnation UUID NOT NULL,                      -- the incarnation of the pin when the grant was made
    created_by  UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (team_id, namespace)
);
CREATE INDEX IF NOT EXISTS statefs_team_member_seat ON statefs_team_member (membership_id);
CREATE INDEX IF NOT EXISTS statefs_team_grant_ns ON statefs_team_grant (namespace);
```

- **Tenant wall in the database.** The composite foreign keys prevent a seat of another organization in a team, also if a route has a bug. They do not bind a team grant to the tenant of the pin. Thus the insert of a team grant selects the pin with `tenant_id` equal to the tenant of the team, as `grantPin` does for a seat grant (`identity.go:1041`). The resolver and the view join the pin on the same tenant. Thus they never read a team grant on a pin of another tenant.
- **Indexes.** `statefs_team_member (membership_id)` serves "the teams of this seat" and the cascade from a removed seat. `statefs_team_grant (namespace)` serves the teardown and the move.
- **Upsert rule.** A team grant uses the same statement shape as `UpsertGrant` (`identity.go:1010-1030`). A change to `read` clears the kinds. A change to `write` keeps the existing kinds. A write by an owner never sets kinds. Without this rule, an owner can set `read`, then `write` again, and bring back a kind that an administrator removed.
- **Incarnation.** `statefs_team_grant` has no foreign key to the pin, as `statefs_grant`. A new namespace with an old name must never give its access back to the old team. The seat-grant sweep is best effort and runs outside the unpin (§1). A directory rolled back to a version with no teams does not sweep team grants at all. Thus a team grant records the `incarnation` of the pin (`schema.sql:39`). The resolver and the view read a team grant only when its incarnation equals the incarnation of the pin. A stale team grant then gives nothing, for each path that deletes the pin.
- **Teardown.** Delete the team grants with the pin, on both pin-delete paths. `pendingdelete.go:193-204` deletes the pin in a transaction: add the delete there. `Unpin` (`postgres.go:357-360`) is one `DELETE` with no transaction: make it one statement (`WITH p AS (DELETE FROM statefs_cluster_namespace_pin … RETURNING namespace) DELETE FROM statefs_team_grant …`) or open a transaction. This keeps the table clean. The incarnation keeps a missed row inert (S5).
- **Repin.** Only a repin to another group changes the incarnation (`postgres.go:536`). A move between groups keeps it. The repin MUST update the incarnation of the team grants of the namespace in the same transaction. A rolled-back directory that repins does not do this. The team grants then stop working: less access, never more.
- **Move to another tenant (ruled 2026-12-18).** When a namespace moves to another organization, it leaves the old organization and its teams. The move removes every grant of the old organization on it: the seat grants and the team grants. Only a reversal of that same move (an undo) restores them. A later forward move back starts with no grants.
  - The dry run (`planGrantsForMove`, `namespacemove.go:558`) lists them.
  - The execute step deletes them in its transaction, next to the seat grants (`namespacemove.go:717`). It records them in the audit row as `team_grants_before`.
  - The reversal deletes each team grant on the namespace, also those made in the target tenant after the move. Then it restores the recorded team grants whose team still exists (`namespacemove.go:1074`).
  - Thus a move and then its reversal change nothing, as the contract says (`namespacemove.go:539-549`).
- **The view `statefs_effective_grant`.** One row per `(membership_id, namespace)`, never more: columns `membership_id`, `namespace`, `access`, `kinds`, `source`. It returns the direct row when one exists. Else it aggregates the matching team grants (incarnation and tenant checked) with `GROUP BY membership_id, namespace`: `access` is `write` if one row has `write`, and `kinds` is the union of the `write` rows. The listings join it with a `LEFT JOIN`, as they join `statefs_grant` today. They depend on at most one grant row per pin (`nsclasses.go:121-123`; `FindByScope`, `scopes.go:292-293`, has no `DISTINCT`). A view with one row per team would show a pin twice and inflate `NamespaceClassCounts`.
- **Resolver output** (not stored): `{access, kinds, source}`. `source` is `direct`, or the sorted names of the teams that gave the grant. The console and the log use it.
- **Migration.** `CREATE TABLE IF NOT EXISTS` and `CREATE INDEX IF NOT EXISTS`. Add `UNIQUE (id, tenant_id)` on `statefs_membership` in a `DO $$` block that checks `pg_constraint` first, as at `schema.sql:384-395`. PostgreSQL has no `ADD CONSTRAINT IF NOT EXISTS`. Existing grants stay as direct grants.
- **Rollback.** A rolled-back directory ignores the three tables and reads only `statefs_grant`. The seats then have only their direct grants: less access, never more.

### 6.3 Ports and contracts (normative)

**The resolver.** Input: the seat (`membership_id`, tenant) and the namespace. Output: the effective grant `{access, kinds, source}`.

1. **Access paths do not change.** The caller checks the tenant wall and the owner, administrator, operator-made-pin and sponsor paths first. Teams MUST NOT change these paths. A seat with access from one of these paths needs no grant for access. A direct grant does not reduce this access.
2. **Kinds come from the effective grant, for each seat.** Today an owner or an administrator gets a `by_grant` kind only from its own grant (`allowedkinds.go:186-188`). With teams, the kinds come from the effective grant for each seat, owners and administrators included. Thus an administrator in `reviewers` gets `post.decision`, as each other seat of the team (example 9).
3. **A direct row wins.** If a `statefs_grant` row exists for the seat and the namespace, it is the effective grant, whole (`access` and `kinds`). The resolver MUST NOT read team grants. Source: `direct`.
4. **Else the team grants.** Read the team grants on the namespace of each team of the seat, where the incarnation matches the pin. If none exist, the seat has no grant.
5. **Union.** `access` is `write` if one team grant gives `write`. Else it is `read`. `kinds` is the union of the kinds of the `write` team grants, in order of first appearance, with no repeats. A `read` team grant gives no kinds, as for a seat grant (`PERMISSIONS.md` §5.7, "A read grant has no kinds"). Source: the names of the teams.
6. **Rules filter the kinds.** The caller applies `ForWriter` to `kinds` and the namespace rules, as today. A kind in `kinds` that is not in `by_grant` has no effect, as today.
7. **The caller checks verbs.** The resolver does not check verbs and does not refuse. The caller adds the sponsor access (the higher wins, as today). Then it checks each verb. `write` needs `write`. `read` needs any access. Else 403 with the existing refusal text. The listings and the meta check send no verbs and use only `access`.
8. **A direct grant over a team grant.** A seat is in a team with a grant on the namespace. A direct grant for that pair can now give more or less. Its delete can give back what the team gives. Its save can remove it. Thus, for such a pair, only an administrator with `manage` or the operator can make, change or delete the direct grant. The directory refuses an owner, the sponsor of the owner with `sponsor_access: own`, and an application with 403. (A sponsor with `read` is refused today.) The refusal text names the team. For each pair with no team grant, today's rules stay. This rule MUST land in the same step as the team routes (§10 step 2). This rule holds only while a team grants the namespace. An owner without `manage` can remove that team grant, then change the direct grant, including a direct `none`, then add the team grant again. That is the same power an owner has when no team grants the namespace. An administrator who must stop an owner needs an organization policy (RFC-0040). This rule does not.
9. **One management port.** Each team route asks one port, `TeamManagePolicy.May(caller, team, action)`, if the caller can do the action. The actions are: `create`, `rename`, `delete`, `add_seat`, `remove_seat`, `set_grant`, `set_grant_kinds`, `read`. The first build has one adapter, `adminOnly`: it allows the operator and an administrator with `manage` for each action, and it allows each seat `read` on its own teams (Q4). It refuses all others, applications included. The port has a fake and a conformance test, as each port in this repository. No route checks `is_admin` or `manage` for a team action by itself. A later role (for example a team maintainer) is a new adapter behind the same port, with its own table. It does not change the routes, the access resolver or the ticket. Each adapter MUST refuse a seat that acts on its own team membership (Q3) and MUST keep the limits of S7.

**Worked examples.** Namespace `orders` has the rules `everyone: [post.comment]` and `by_grant: [post.decision]`. Team `reviewers` has `write` with kinds `[post.decision]`. Team `writers` has `write` with no kinds. Team `readers` has `read`.

| # | Seat | Direct grant | Teams | Effective grant | Ticket for `read,write` |
|---|---|---|---|---|---|
| 1 | ana (person) | none | reviewers, readers | `write`, kinds `[post.decision]` (higher access; kinds of the write team) | verbs `read,write`; kinds `[post.comment, post.decision]` |
| 2 | ben (person) | none | writers | `write`, kinds `[]` | verbs `read,write`; kinds `[post.comment]` |
| 3 | cy (person) | `read` | reviewers | `read` (direct replaces the team: less) | `write` refused 403. A `read` ticket has no kinds |
| 4 | dee (person) | `write`, kinds `[]` | reviewers | `write`, kinds `[]` (direct replaces whole; `post.decision` is lost; the console shows it) | kinds `[post.comment]` |
| 5 | eve (person) | `write`, kinds `[post.decision]` | none | `write`, kinds `[post.decision]` (as today) | kinds `[post.comment, post.decision]` |
| 6 | fay (person) | none | none | no grant | 403, as today |
| 7 | `ana-bot` (agent seat, sponsor ana, no team) | none | none | no grant. The teams of ana give nothing to the agent (Q3) | 403 for the agent. Ana still reads what the agent owns, by sponsorship (unchanged) |
| 8 | `ben-bot` (agent seat in writers) | none | writers | `write`, kinds `[]` | kinds `[post.comment]` |
| 9 | `adm` (tenant administrator) | none | reviewers | access: administrator, no grant needed (unchanged). Kinds from the effective grant: `[post.decision]` (rule 2) | verbs `read,write`; kinds `[post.comment, post.decision]` |
| 10 | `own` (owner of `orders`) | none | readers | access: owner (unchanged). Effective grant `read`, thus no kinds | kinds `[post.comment]` |
| 11 | gil, on `ops-log`: an operator-made pin with no owner and the same rules. `reviewers` has `write`, `[post.decision]` on it | none | reviewers | access: operator-made pin (unchanged). Kinds `[post.decision]` | kinds `[post.comment, post.decision]` |

Example 12, a seat removed from a team while it holds a ticket, is scenario S4 (§7).

**Routes.** All on the tenant plane. The bearer is of the organization. The directory takes the tenant from the token. Refusals are uniform, as D-S2.

| Route | Who | Purpose |
|---|---|---|
| `GET /api/v1/tenant/teams` | each seat with `read`. An administrator sees all teams. Other seats see their own teams | list teams, with counts of seats and grants |
| `POST /api/v1/tenant/teams` `{name}` | administrator with `manage` | make a team |
| `PATCH` / `DELETE /api/v1/tenant/teams/{name}` | administrator with `manage` | rename; delete (the cascade deletes its seats and team grants) |
| `PUT` / `DELETE /api/v1/tenant/teams/{name}/members/{username}` | administrator with `manage` only (Q3, Q4; through `TeamManagePolicy`, rule 9). The seat itself is refused, also when `{username}` is the caller | add or remove a seat |
| `PUT /api/v1/tenant/teams/{name}/grants` `{namespace, access, kinds?}`; `DELETE …?namespace=` | administrator with `manage`. The owner of the namespace, when the credential holds `own`, for `access` up to the other caps of the owner and with no `kinds`. `manage` counts as `own`. An administrator with `manage` does not need the word `own` | set or remove a team grant |
| `GET /api/v1/tenant/access?username=&namespace=&verb=&kind=` | administrator with `manage`; a seat for itself | read only: "can this seat do this?" It gives the effective grant, its source, and the ticket `kinds` that the directory would mint. It changes nothing. It answers "who, which namespace, which kind or verb" |

- **Access views (step 2, for the identity view of the home console).** Two read-only routes list all routes at once, from the same view and in the same order as `handleTicket`; there is no second rule set:
  - `GET /api/v1/tenant/access/seat?username=` — each namespace the seat reaches, with its route (owner, administrator, sponsor, operator pin, direct, team, join), the effective access and the ticket kinds. Paged.
  - `GET /api/v1/tenant/access/namespace?namespace=` — each seat that reaches the namespace, and how. Paged.
  - Readers (ruled 2026-12-18), as for the grants list (`grantsOnMine`): an administrator with `manage` reads both for all; a seat reads the seat view for itself; an owner reads the namespace view for the namespaces it owns; others get 404.
  - Oracle `TestAccessViewsMatchTicket`: for each (seat, namespace) cell of the permission matrix, both views agree with the ticket.
  - Answer shape (both routes; `cursor` pages, `next` is empty on the last page):
    ```
    { "items": [ {
        "namespace": "orders", "kind": "conversation", "owner": "own",      // seat answer
        "username": "ana", "member_kind": "person", "is_admin": false,      // namespace answer
        "effective": { "access": "write", "kinds": ["post.comment", "post.decision"] },
        "routes": [
          { "type": "team", "team": "reviewers", "access": "write", "kinds": ["post.decision"], "replaced": false },
          { "type": "owner | admin | sponsor | operator_pin | direct | join", "via": "ana-bot", "access": "read", "replaced": true }
        ] } ],
      "next": "" }
    ```
  - `effective.kinds` are the ticket's kinds after `ForWriter`; `null` when the namespace has no rules (no limit).
  - `routes` lists every route, including those that do not count, with `replaced: true` (for example a team grant under a direct grant, rule 3). The console draws them dashed, and the grant dialog uses them to say what a seat loses.
  - `type: join` exists only after RFC-0040 step 5; its fields follow RFC-0040 §6.5.
  - Built in v0.7.4 (#40, #57). The [status note](#status-as-built-v074) gives the routes, readers and answer shape as built.
- `GET /api/v1/tenant/grants` (existing) also gives team grants, each with `source` (`direct` or the team name). Each direct grant shows `replaces_team: true` when a team grant exists for the pair. The CLI `grants` verb shows both. `POST` and `DELETE` follow rule 8.
- Only the operator and administrators with `manage` can set `kinds` on a team grant, the same rule as `mayGrantKinds` (`allowedkinds.go:155`). The directory refuses an application on all team routes (Q4).
- The directory MUST log each change of a team, a team seat or a team grant, with the caller, as for `namespace-allowed-kinds` (`allowedkinds.go:89`).
- The grant dialog and the Grants page MUST show the effective grant and its source. When an administrator saves a direct grant on a namespace where a team gives more, the dialog MUST say what the seat loses.

### 6.4 State and concurrency

- A team change and a ticket mint are two transactions. The mint reads the direct row and the team rows in one query. Thus it sees one state of the grants. The next ticket sees a change that comes later.
- The removal of a seat from the organization removes it from its teams by cascade (`statefs_team_member.membership_id`). Its tickets stay valid until they end (S4).
- A team grant write takes the same share lock on the pin as a seat grant (`grantPin`, `identity.go:1041`). Thus a team grant cannot land after a tenant move that the API checked before.

### 6.5 Change list (normative)

Each path that reads or writes grants. Each reader MUST use the resolver (C3). Each writer MUST do the stated change. A new reader or writer of `statefs_grant` that is not in this list is a defect (I-6).

**Readers: use the resolver.**

| # | Store read | Callers (route or function) | Change |
|---|---|---|---|
| R1 | `GrantFor` (`postgres/identity.go:1123`) | `handleTicket` (`api/identity.go:4146`), `GET /auth/ticket` | replace with `ResolveGrant`; then join the sponsor access (rule 7) |
| R2 | `KindsFor` (`postgres/allowedkinds.go:62`, join at `:68`) | `ticketKinds` (`api/allowedkinds.go:197`), from `handleTicket` (`api/identity.go:4172`) | kinds from the effective grant, for each seat (rule 2) |
| R3 | `GrantFor` (`postgres/identity.go:1123`) | `metaVisibleTo` (`api/namespaces.go:870`). Its callers: `handleNamespaceMeta` (`namespaces.go:798`); `namespaceReadableByBearer` (`api/indexmanage.go:191-198`), used by `handleNamespaceColumns` (`indexmanage.go:248`) and `handleNamespaceIndexesDetail` (`api/indexes.go:1002`) | replace with `ResolveGrant` (`access` only). The `read` sponsor gap (I-6) is fixed before, in step 0 (§10) |
| R4 | `FindByScope` SQL join (`postgres/scopes.go:292`) | `handleNamespaceFind` (`api/namespaces.go:976`), `GET /api/v1/cluster/namespaces` | join `statefs_effective_grant` (one row per seat and namespace, §6.2), not `statefs_grant` |
| R5 | `tenantNamespaceBase` SQL join (`postgres/nsclasses.go:127`) | `FindTenantNamespaces` (`nsclasses.go:179`) and `NamespaceClassCounts` (`nsclasses.go:212`). Their callers: `findByName` (`api/namespaces.go:1149`, `1165`); `FindByName` (`postgres/scopes.go:345`); `handleGraph` visible counts (`api/identity.go:3082`) | join `statefs_effective_grant` (one row per seat and namespace, §6.2) |
| R6 | `TenantGrantCounts` (`postgres/identity.go:1710`) | `handleGraph` (`api/identity.go:3037`), `GET /api/v1/tenant/graph` | count from `statefs_effective_grant`; give counts by source |
| R7 | `ListGrants` (`postgres/identity.go:1092`) | `handleGrants` GET (`api/identity.go:2705`) and `grantsOnMine` (`api/identity.go:2926`), `GET /api/v1/tenant/grants`; `handleGraph` edges (`api/identity.go:3043`) | add team grants with `source`; add `replaces_team` to direct grants. The JSON body is `postgres.Grant` (`postgres/identity.go:191-198`): add the fields there |

**Writers: handle team grants.**

| # | Store write | Callers | Change |
|---|---|---|---|
| W1 | `UpsertGrant` (`postgres/identity.go:1019`), `UpsertGrantKinds` (`postgres/allowedkinds.go:98`) | `handleGrants` POST through `api/allowedkinds.go:180`, `:183` | rule 8: if a team grant exists for the pair, only `manage` or the operator |
| W2 | `DeleteGrant` (`postgres/identity.go:1065`) | `handleGrants` DELETE (`api/identity.go:2737`); the check at `:2724-2734` | rule 8; change the comment at `identity.go:2730` |
| W3 | `DeleteGrantsForNamespace` (`postgres/identity.go:1443`); pin delete in `pendingdelete.go:193-204` (transaction) and in `Unpin` (`postgres.go:357-360`, no transaction) | namespace teardown (`api/namespaces.go:1340`) | delete team grants with the pin on both paths. `Unpin` needs one statement or a new transaction (§6.2). The incarnation keeps stale rows inert |
| W4 | `planGrantsForMove` (`namespacemove.go:558-560`); execute delete (`:717`); `grantRowsFor` (`:862-863`); reversal delete (`:1074`); re-insert (`:802`) | tenant move and its reversal | list, delete and record team grants (`team_grants_before`); the reversal deletes all and restores the recorded ones |
| W5 | repin upsert (`postgres.go:536`) | operator repin to another group | update the incarnation of the team grants in the same transaction |
| W6 | `RemoveMembership` (`postgres/identity.go:673`) | `DELETE /api/v1/tenant/members/{name}` | no code change: the composite foreign key cascades the team seats |

**New code: the two resolvers.**

| # | Code | Used by | Rule |
|---|---|---|---|
| N1 | `ResolveGrant` (Go) and the view `statefs_effective_grant` (SQL) | R1 to R7 | rules 1 to 7 |
| N2 | `TeamManagePolicy.May(caller, team, action)` | each `/api/v1/tenant/teams` route, and `PUT`/`DELETE` of team grants | rule 9. The first build ships the port, the `adminOnly` adapter, a fake and a conformance test. Later roles are new adapters |

**Clients.**

| # | Path | Change |
|---|---|---|
| U1 | `user-ui/src/api.js:376-385` | team routes; `source` and `replaces_team` on grants |
| U2 | `user-ui/src/org/pages/Grants.jsx`, `dialogs/GrantDialog.jsx`, `inspect/` | show the effective grant and its source; the dialog says what a direct grant removes |
| U3 | `user-ui/src/org/sections.js` | a Teams page in the menu, only when the route exists |
| C1 | `cli/internal/verbs/grants.go:91-93` | show team grants and the source (new columns) |
| C3 | Go client `client/named.go:299` (`Grant`), `ListGrants` (`:319`), `ListGrantsWhere` (`:326`) | add `source` and `replaces_team` to `Grant`. C1 needs this first |
| U4 | operator console: `ui/src/api.js:152` (`namespaceGrants`), `ui/src/components/namespaces/NamespaceLimitsDialog.jsx:23-32`, `ui/src/lib/allowedKinds.js:217-218` | the dialog keys rows by `username`, and `allowedKinds.js` keeps one write row per username (the last wins). With a team row and a direct row for one seat, it keeps one. Key by `username` and `source`, and show the effective grant |
| C2 | new CLI verbs | `teams`, `team members`, `team grants`, `access` |

**No change (checked).**

- The member: `refuseKinds` (`node/cmd/statefs-member/kinds.go:32`) reads only the ticket.
- Trash visibility: `trashVisibleTo` (`api/trash.go:178`) uses ownership and sponsorship, not grants.
- `handleApplicationNamespaceList` (`api/appnamespaces.go:463`) does not read `statefs_grant`.
- The query service, the proxy and the node code do not read `statefs_grant`. All SQL readers and writers are in `cluster/pkg/postgres`.

## 7. Invariants and failure modes

**Invariants**

- **I-1** A seat gets access to a namespace only in its own organization. A team, its seats and its grants are in one tenant: in the database and in the route.
- **I-2** For one seat and one namespace, exactly one effective grant exists, or none. If a direct grant exists, it is the effective grant. The resolver then reads no team grant.
- **I-3** Two teams never cancel each other. The result does not depend on the order of rows or teams.
- **I-4** A team never gives more than the namespace rules allow. The kinds go through `ForWriter`, as today.
- **I-5** The right to change a team never gives a seat access to the namespaces of the team. The manager gets access only from its own grants.
- **I-6** All readers of §6.5 give the same answer for the same seat and namespace. One case is false today: a sponsor with `read` gets a `read` ticket and sees the pin in the listings (`nsclasses.go:141`, `scopes.go:299`). But the meta check uses only `sponsorOwns` (`namespaces.go:866`) and hides the pin. Step 0 (§10) fixes this case before the teams work, as a separate defect fix.
- **I-7** The ticket format and the member check do not change. With no team grants, all behavior after step 0 (§10) is as today.

**Scenarios**

- **S1 — Two teams, different grants, one namespace.** Example 1. The seat gets the union. I-3 and I-4 hold.
- **S2 — A direct grant that gives less.** Example 3. `cy` is in `reviewers`. An administrator then saves a direct `read`. The next ticket has `read` only. The directory refuses a `write` ticket with 403. I-2 holds.
- **S3 — An agent seat whose person is in a team.** Example 7. The agent has its own seat, with no team. Thus it has no access. The teams of the person do not pass to the agent. The sponsorship gives the agent nothing on the namespaces of the person (`PERMISSIONS.md:359`). The person still reads, or owns, what the agent owns, by sponsorship, as today. To give the agent access, an administrator adds the agent seat to the team, or gives it a direct grant (Q3). The agent cannot add itself. I-1 and I-5 hold.
- **S4 — A seat removed from a team while it holds a ticket.** At 10:00:00 an administrator removes ana from `reviewers`. Her ticket from 09:58:30 (end 10:03:30) works until 10:03:30. The member accepts it until 10:04:00 (`DefaultSkew`, `verifier.go:26`). A ticket from 10:00:01 has only the `readers` access. This is the same delay as for a revoked direct grant today (`PERMISSIONS.md` §5.7, "A change can take some minutes"). Thus it is not a new risk. A live read stream (SSE) stops at the end of its ticket. Q7 asks if this is sufficient.
- **S5 — A team grant on a namespace that is deleted and made again.** The new pin has a new incarnation. Thus the old team grant gives nothing, also if the delete did not remove it. I-1 holds.
- **S6 — The directory cannot read the team rows.** The mint fails with 500 and makes no ticket. A ticket with no list has no limit. Thus the failure must never fall back to "no rules" (the same rule as `ticketKinds`, `allowedkinds.go:191`).
- **S7 — A team manager adds itself.** In the first version, only administrators with `manage` manage teams (Q4). They have access to all namespaces already. A later role goes through `TeamManagePolicy` (rule 9). That role MUST NOT add a seat, itself included, to a team with more access than the role holder has. It MUST NOT set kinds.
- **S8 — A rollback to a directory with no teams.** The seats keep only their direct grants: less access, not more. The three tables stay in the database. The old directory can delete and make again, or repin to another group, a namespace. That namespace then gets a new incarnation. Thus after a roll-forward, its old team grants give nothing. Known limit, accepted: an older directory reads a stored direct `none` (Q8) as a non-empty access and so as `read` access. statefs rolls forward only; a rollback past this RFC is not supported once a `none` row exists.
- **S9 — An owner deletes the direct grant of a seat in a team.** Rule 8 refuses it. In example 3, a delete of the `read` of `cy` would give `cy` the `write` and `post.decision` of `reviewers`.

## 8. Cross-cutting considerations

- **Durability and recovery:** the three tables are in the directory database, with the grants. A restore of the database restores the teams. The member stores nothing about teams. The ticket does not change. Thus a member restart changes nothing.
- **Replication and consistency:** no effect on the feed, fencing or forks. The member learns nothing about teams. The directory resolves at mint time. Thus one state of the directory answers each request (§6.4).
- **Compatibility:** the ticket, the member, the grant API shape and the existing tables do not change. New routes only. A new directory works with an old member. An old directory ignores the new tables (S8). The console shows the Teams page only when the route exists.
- **Security and tenancy:** the new trust surface is who can change a team. Escalation paths and answers:
  1. A team manager adds itself: only administrators with `manage` manage teams (rule 9). A later role has the limits of S7.
  2. An owner gives a team a grant on a namespace that it owns: allowed, up to the caps of the owner, when the credential holds `own`. `manage` counts as `own`. An administrator with `manage` does not need the word `own`. The owner cannot set `kinds`, because an agent owns what it makes (`PERMISSIONS.md:592`).
  3. A seat of another organization in a team: the composite keys refuse it (§6.2). The route takes the tenant from the token.
  4. An application: refused on all team routes (Q4), as for `kinds` (`PERMISSIONS.md:408`).
  5. An agent seat gets access through the team of a person: it does not (Q3).
  6. A team as a way to reach a hidden namespace: the listings and the meta check use the same resolver (I-6). Thus a namespace shows only to seats that a ticket would serve.
  7. `act_as`: the resolver does not read the teams of the application. It resolves the seat of the subject. The name of the application is for the record only (D-A12).
  8. An owner deletes the direct `read` of a seat in a team, and the seat gets the `write` and kinds of the team back: rule 8 refuses it. Thus the decision on `by_grant` kinds stays with the administrators (`PERMISSIONS.md:592`).
  9. A stale team grant on a namespace made again with an old name: the incarnation makes it inert (§6.2).
- **Operability:** the event log records each team change with the caller. The console and the access route show the source of an effective grant. Thus an operator can answer "why does this seat have this access". Proposed metric: a count of tickets by source (`direct`, `team`). If the resolver fails, the mint fails with 500. The existing internal-error log and counter apply.
- **Performance and resources:** the ticket route reads the direct row and the team rows in one query (§6.4), not the direct row alone. The team part joins two small indexed tables (`statefs_team_member` by seat, `statefs_team_grant` by team and namespace). No effect on append. Not measured. The test plan measures the mint latency before and after, on the kind rig, with 1000 teams of 100 seats.

## 9. Test plan

- **Oracles.** All exist at v0.7.4, with three name changes. `TestTicketWithTeams` is the ticket cells of the permission matrix (`TestPermissionMatrixFull`, `cluster/pkg/api/matrix_teams_test.go`). `TestTeamGrantUpsertClearsKinds` is part of `TestTeamStoreRoundTrip` (`cluster/pkg/postgres/teams_write_pg_test.go`). `TestMoveDropsTeamGrants` is `TestMoveDropsTeamGrantsAndAForwardMoveDoesNotRestoreThem`. The list as designed:
  - `TestResolveGrant` — the examples of §6.3 and scenarios S1 to S3, on the Go resolver (I-2, I-3).
  - `TestEffectiveGrantViewMatchesResolver` — the same table on a real PostgreSQL (`*_pg_test.go` pattern, as `cluster/pkg/postgres/allowedkinds_pg_test.go`). Thus the SQL view and the Go function cannot disagree (I-6).
  - `TestTicketWithTeams` — `handleTicket` for the examples. The ticket payload has the same fields as today (I-7).
  - `TestListingMatchesTicket` — for each seat and namespace of the table, readers R1 to R7 give the same yes or no. It also checks the row count: a seat in two teams sees each pin once in R4 and R5, and `NamespaceClassCounts` counts it once. It includes the `read` sponsor case (I-6).
  - `TestTeamTenantWall` — a seat of another organization cannot join a team, by route and by direct SQL (I-1).
  - `TestTeardownDeletesTeamGrants`, `TestTeamGrantIgnoredOnNewIncarnation`, `TestRepinCarriesTeamGrants` (S5, S8, W3, W5).
  - `TestMoveDropsTeamGrants`, `TestReverseMoveRestoresTeamGrants` — a move and then its reversal leave the team grants as before, and remove a team grant made in the target tenant (W4).
  - `TestDirectGrantOverTeamNeedsManage` — the directory refuses an owner, the sponsor of an owner with `sponsor_access: own`, and an application on `POST` and `DELETE` of a direct grant for a seat in a team. It allows an administrator (rule 8, S9, W1, W2).
  - `TestTeamGrantUpsertClearsKinds` — `read` clears kinds. A write by an owner keeps them and cannot set them.
  - `TestTeamManagePolicyConformance` — the port contract, run on the fake and on `adminOnly`; a later adapter runs it too.
  - `TestTeamManagePolicy` — each action for operator, administrator with and without `manage`, a seat on its own team, a seat on its own membership (refused), an application (refused) (rule 9).
  - `TestTeamRoutesPermissions` — a matrix in the style of `cluster/pkg/api/permissions_matrix_test.go`: operator, administrator with and without `manage`, owner, grantee, application, agent.
  - No member test: the member code does not change.
- **Drills:** a kind-rig run (isolated kubeconfig, explicit `--context`) with two teams and a removal. It confirms S4 with the real 5-minute ticket. No production drill.
- **Gate:** none. This is not a phase exit.

## 10. Delivery

Each step says if it is usable alone.

0. **Defect fix, before teams: the meta check for a `read` sponsor** (R3, I-6). `metaVisibleTo` uses `sponsorAccess`, not only `sponsorOwns` (`namespaces.go:866`). Usable alone: the meta route then agrees with the ticket and the listings. A separate pull request. It changes an answer today, so it is not part of the no-change claim of step 1.
1. **The tables and the resolver, with no routes.** Not usable alone: no route makes a team. It lands the migration, `ResolveGrant`, the view, readers R1 to R7 (§6.5). With no teams, each answer is the same as today (I-7). Oracles: `TestResolveGrant`, `TestEffectiveGrantViewMatchesResolver`, `TestListingMatchesTicket`.
2. **Team routes, the access route, rules 8 and 9, and the CLI.** Usable with an API client and the CLI. An administrator makes a team, adds seats, sets a team grant, and asks "can this seat do this". The grants list shows `source` and `replaces_team` (R7). Rule 8 lands here (W1, W2): after the first team grant, a direct grant can give or remove access. Client and CLI changes (C1 to C3). Oracles: `TestTicketWithTeams`, `TestTeamRoutesPermissions`, `TestTeamTenantWall`, `TestDirectGrantOverTeamNeedsManage`, `TestTeamGrantUpsertClearsKinds`.
3. **The Teams page and the changed grant dialog in the home console** (U1 to U3), and the operator console limits dialog (U4). Usable by a person with no API client. It shows the effective grant and its source, and what a direct grant removes. Verified in the built console by screenshot.
4. **Teardown, repin and move** (W3 to W5). Not usable alone: it keeps team grants correct. It should land with step 2. Without it, access does not widen: the incarnation check and the tenant join of step 1 make a stale or moved team grant inert (§6.2, S5). But a repin then drops team access, and a move followed by its reversal loses the team grants. Step 4 adds the repin update of the incarnation, the move record `team_grants_before` and its restore, and the delete of team grants with the pin. Oracles: `TestTeardownDeletesTeamGrants`, `TestTeamGrantIgnoredOnNewIncarnation`, `TestRepinCarriesTeamGrants`, `TestMoveDropsTeamGrants`, `TestReverseMoveRestoresTeamGrants`.
5. **Owners give a team access to their namespace.** Usable alone after step 2. Optional (Q4).
6. **Other team roles, later.** Not in the first release (Q4). A new role is a new adapter behind `TeamManagePolicy`, with a table. The routes do not change.

Registration: this repository has no ROADMAP and no glossary. §1 Vocabulary holds the terms. [docs/README.md](../../README.md) points to PERMISSIONS.md §5.8 for teams.

## 11. Consequences



- An administrator changes the access of many seats with one edit. The graph can show the team.
- The readers of §6.5 share one resolver. A new reader of `statefs_grant` that does not use it is a defect (I-6). The oracle `TestListingMatchesTicket` guards this.
- A direct grant gets a second meaning: it replaces the teams. A saved direct grant can remove access that a seat has from a team. The console shows this before it saves.
- A removal from a team is as slow as a revoked grant: up to the ticket life, plus the skew.
- A rollback past this RFC is not supported once a direct `none` exists (S8). statefs rolls forward only.
- The word "team" has three meanings: the display label of an enrollment policy, the Slack workspace field of the Slack plugin, and this entity. The label and the Slack field stay display only.
- No deny rules, no nesting, and no actions other than `read` and `write`, for now.

## 12. Open questions

- **Q1. Ruled 2026-12-17.**
  - *Problem:* a seat is in two teams. Both teams have a grant on the same namespace.
  - *Decision:* the effective grant for that seat and namespace is the union of the team grants: the higher access, and the kinds of each team that gives `write` (§6.3 rule 5).
- **Q2. Ruled 2026-12-17.**
  - *Problem:* a seat has a direct grant on a namespace. It is also in a team with a grant on that namespace.
  - *Decision:* when a direct grant row exists for the seat and the namespace, it always wins, whole: its `access` and its `kinds`. The resolver does not read the team grants. When no direct row exists, the team grants apply (§6.3 rules 3 and 4).
- **Q3. Ruled 2026-12-17.**
  - *Problem:* how does a seat, a person or an agent, become a member of a team?
  - *Decision:* only an administrator with `manage` adds a seat to a team, or removes it. Later, a team maintainer can do this too (Q4). A seat never adds itself, by route or otherwise. An agent seat does not get the teams of its sponsor: the administrator adds the agent seat by name, as for each other seat.
  - *Out of scope:* a namespace that a seat can join by itself (for example, a public channel with a "joinable" tag). That is access to one namespace, not membership of a team. RFC-0040 (organization policy, draft) takes it.
- **Q4. Ruled 2026-12-17.**
  - *Problem:* who can manage a team, and are team maintainers necessary?
  - *Decision:* no maintainer role now. Administrators with `manage` (and the operator) manage teams, team seats and team grants. The design MUST allow other roles later without a new framework: the access resolver (rules 1 to 7) and the management resolver `TeamManagePolicy` (rule 9) are the only places that decide, and a later role extends rule 9.
  - *Decision (owners):* the owner of a namespace can give a team access to that namespace, `read` or `write`, with no `kinds` (step 5), through `TeamManagePolicy` (rule 9). The credential must hold `own`, as a direct grant does. `manage` counts as `own`. An administrator with `manage` does not need the word `own`. Applications: no.
- **Q5. Ruled 2026-12-17.**
  - *Problem:* can a team contain another team?
  - *Decision:* no. A team contains seats only. Nesting needs a tree walk and a cycle check, and the first version does not need it. A later change can add it without a format change (§3 Option E).
- **Q6. Ruled 2026-12-17.**
  - *Problem:* should a grant (seat or team) carry actions such as cordon, delete, move or share, besides `read`, `write` and kinds?
  - *Decision:* yes, but in a later RFC, not in this one. RFC-0039 keeps grants as `read`/`write` plus kinds. The resolver output `{access, kinds, source}` MUST be a struct that a later RFC can extend with actions, without a change to the six readers' callers. Until then, capabilities, ownership and the organization policy (RFC-0040) decide actions.
- **Q7. Ruled 2026-12-17.**
  - *Problem:* how fast must a removal from a team apply?
  - *Decision:* at the next ticket: up to the ticket life plus the skew (5 minutes 30 seconds), as for a revoked direct grant today. No revocation list. The member keeps its offline ticket check (S4).
- **Q8. Ruled 2026-12-17.**
  - *Problem:* can a direct grant remove all access that the teams of a seat give?
  - *Decision:* yes. A direct grant can have `access = none`, for direct grants only (a team grant cannot be `none`). By rule 3 it is the effective grant: the seat gets no grant from its teams on that namespace. It is not a deny rule: it applies to its own seat only, and it does not reduce the owner, administrator, sponsor or operator-pin paths (rule 1). Changes: the `access` values of `statefs_grant` (`read | write | none`); `GrantFor`, `KindsFor` and readers R1 to R7 treat `none` as no access; `UpsertGrant` clears kinds on `none` as on `read`; the grant routes, the CLI and the consoles accept and show it; rule 8 applies.
- **Q9. Ruled 2026-12-17.**
  - *Problem:* the glossary has no entry for seat, grant, ticket or allowed kinds, and "member" has two meanings.
  - *Decision:* add seat, grant, ticket, allowed kinds, team, team grant, direct grant and effective grant to the glossary in the same change, and note the two meanings of "member" (a seat; a replication node).
- **Q10. Ruled 2026-12-17.**
  - *Problem:* is prior art on direct grants against group grants necessary before the ruling?
  - *Decision:* no. The rules are decided (Q1, Q2).
- **Q11. Ruled 2026-12-17.**
  - *Problem:* a seat is in a team with a grant on the namespace. Who can make, change or delete the direct grant of that seat?
  - *Decision:* only an administrator with `manage` or the operator (rule 8). The owner, the sponsor of the owner with `sponsor_access: own`, and an application get 403, with a text that names the team.
- **Q12. Ruled 2026-12-17.**
  - *Problem:* can the owner of a namespace set the allowed kinds of that namespace, and the kinds of grants on it?
  - *Decision:* no change. The RFC-0035 rule stays: only an administrator with `manage` and the operator set them. An organization policy with a per-seat override is a possible later change (RFC-0040, draft). Rule 8, the owner row of the team-grant route (no `kinds`) and security item 2 of §8 stay as written.
- **Q13. Ruled 2026-12-19.** (The permission matrix calls this case N2.)
  - *Problem:* rule 8 stops an owner without `manage` from changing a direct grant while a team grants the namespace. But by Q4 the owner can remove that team grant. The owner can then change the direct grant, and add the team grant again. Is this a hole in rule 8?
  - *Decision:* no. This is by design. Rule 8 holds only while a team grants the namespace. When no team grants it, the owner has this power today. An organization that must stop owners needs an organization policy (RFC-0040). Rule 8 does not do it. The grant routes do not write a direct `none` at v0.7.4 (status note). Thus in this sequence an owner can remove a direct `none`, but not set one.
  - *Proof:* the `lifeN2` cells of the permission matrix (`mxLifeN2`, `cluster/pkg/api/matrix_teams_test.go:539`). While the team grant stands, the owner gets 403 on the direct grant. The owner then removes the team grant, raises a direct `read` to `write`, removes a direct `none` and adds the team grant again as `write` with no kinds: each step gets 200. The next tickets follow the new rows.

## 13. Future work

- Other team roles (Q4) — a new adapter behind `TeamManagePolicy`, with a table. Examine again when an organization needs a team that its administrators do not manage.
- Nested teams (Q5) — examine again when an organization has more than one level of structure.
- Actions in grants (Q6, ruled: a later RFC) — grants and team grants carry actions such as cordon, delete, move and share. The resolver output is the extension point.
- Faster removal (Q7, ruled: next ticket) — examine again only if an organization needs removal in less than one ticket life.
- The team that gave the access, in the ticket, for the audit log (`via_team`). Today the member stamps `_by` and `_act` (`node/cmd/statefs-member/stamp.go`). A new ticket field changes the format. Thus it needs its own decision.
- Teams in the operator console, as a read-only list — examine again with the operator-plane work.
