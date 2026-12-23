# RFC-0040 — Organization policy for owner powers

- **Decision:** All questions ruled 2026-12-18 (§12). Option C adopted. Accepted when this document merges.
- **Build:** ⬜ not started
- **Series:** cluster
- **Parent:** [RFC-0011](RFC-0011-identity-model.md) (identities, seats, ownership, capabilities)
- **Depends on:** [RFC-0035](RFC-0035-allowed-kinds.md) (allowed kinds; its rule "an owner cannot set them" becomes the built-in default of two powers here)
- **Related:** [PERMISSIONS.md](../../cluster/PERMISSIONS.md), [RFC-0019](RFC-0019-applications-and-application-keys.md) (applications, `act_as`), [RFC-0034](RFC-0034-sponsored-credentials-for-identity-provider-sessions.md) (sponsored credentials). RFC-0039 (teams) is a sibling draft on another branch, so it has no link here. This RFC works without it, with one exception: the direct `none` that keeps one seat out of a `public` namespace (§12 Q19, §6.3 rule 16) needs the writer and reader changes of RFC-0039. Today `handleGrants` refuses every access except `read` and `write` (`cluster/pkg/api/identity.go:2764`), and a grant row with any other value would pass a read verb, because the ticket route refuses only an empty access (`identity.go:4146-4163`). So a `none` row MUST NOT exist before RFC-0039 lands (§10 step 5). This RFC answers Q12 of RFC-0039 by policy (§5, §12 Q5). RFC-0039's resolver must treat a grant with `origin = 'join'` as a floor (§6.3 rule 18). RFC-0039 uses `source` on the Grant JSON for `direct` or a team name, so this RFC names its own column `origin` (§6.2). RFC-0031 (accounts, sign-up and tenancy) defines the organization. Its text is not in this repository at this commit.
- **Verified against `main` at `e5f6398`.** The parley citations are against parley `origin/main` at `c6bf5e4`, read only. The review fixes of 2026-12-18 were checked in code on the tree of this branch (`54c6222`): the `file:line` cites that they add are on that tree.

## Summary

**Problem.** An organization cannot say what a non-administrator seat may do with the namespaces that the seat owns. Today every seat with the `write` capability can create a namespace, and its owner can delete it. An organization may want "everyone can start a channel, only administrators can delete one". It may also want to refuse some seats the right to make a channel open to the whole organization, or the right to share one at all. The only way to say this today is to give nobody `write`.

**Proposal.** An organization policy is a small closed set of *owner powers*. Each power is *allowed* or *refused* for the non-administrator seats of the organization. An administrator with `manage` sets the value of each power for the organization. The same administrator can set a value for one power on one seat. That seat value replaces the organization value for that power, whole. It can give more or less. One resolver answers "may seat S use power P": operator and administrator first (always yes), then the seat value, then the organization value, then the built-in default. The built-in default of each power is what the code does today. A directory with no policy rows behaves exactly as now.

**Safety.** Two powers are refused for every owner today: set the allowed kinds of a namespace, and set the kinds of a grant. The reason is on record: an agent owns every namespace it makes. If an owner could set the rules, an agent could put a gated kind (for example `post.decision`) on its own namespace and grant it to itself. It could then approve its own steps. This RFC keeps both powers refused by default. An organization value never turns on these two powers, or the self-join, for a seat that is not a person (a service counts), or for a key that a person minted for its own seat. An administrator must set a per-seat value. The two kinds powers apply on the basis `owner` only, never through sponsorship. The policy routes refuse a self-minted key or an `act_as` token that writes a value for one of these three powers (§6.3 rule 21). §6.3 rule 6 and §8 state what the administrator accepts, and the limit: a password sign-in carries no mark.

**Findings that change the request.** Statefs has no "channel" and no "public" or "private" channel (§1). A parley channel is one namespace. Parley's `private` and `shared` are display labels, "never an access rule". Parley's "shared" is a private namespace that has grants. The smallest honest design adds three pin columns: `visibility`, `join_mode` and `join_access`. `visibility` has two values:

- `private` — the default, and today's behavior. The owner, the sponsor of the owner (by today's sponsorship rule), the tenant administrators and the operator reach it, and so does any seat or team that holds a grant on it. Grants are allowed on it. Every existing namespace is `private`.
- `public` — `private`, and also every live seat of the organization can see it and can join it by itself, by one new route, the self-join.

Each `public` namespace has two join settings. `join_mode` is `open` (the join is at once) or `approval` (the join is a request that the owner or an administrator approves). `join_access` is `read` or `write`. The default is `write`, because the channel is public. The policy gates who may create each visibility, who may change it, who may share, and which seats may join. To make a namespace `public` a seat needs `create_public` and also `share`, because a public namespace with open join is a share to the whole organization.

**Self-join.** A seat of the organization can give itself access to one `public` namespace, without an administrator, at once or after an approval. The result is one grant row on one namespace, marked `origin = 'join'`. It is not team membership. It never lowers access that the seat has and never writes over a direct grant (§6.3 rules 15 to 18). A seat that is not a person cannot self-join without a seat value.

**Cost.** Three new tables, one trigger, nine new columns (three on the pin, one on the grant, three on the move audit row, one on the authenticator, one on the enrollment token). One resolver. 29 enforcement and change paths in the directory (§6.5), among them the join route, the leave route, 3 approval routes, an expiry sweep and 4 readers of the new column. New routes and one console page. A policy change applies at the next request, not at the next ticket, because no ticket carries it. Two separate fix PRs land before the build (§10 steps 0a and 0b).

## 1. Context

**The problem.** An administrator cannot limit what an owner does. The only levers are the capabilities of a credential (`read`, `write`, `own`, `manage`) and the owner rule of each route. Two needs follow.

- Limit the owners. A non-administrator may create a channel but must not delete it. A non-administrator may be refused the right to make a channel public. The same non-administrator may, or may not, create private channels.
- Open one power for one seat. Today an owner cannot set the allowed kinds of its own namespace. Some organizations want to allow it for trusted people. They must not allow it for agents without a deliberate step.

The requirement, as plain statements:

- An organization can block or allow channel creation by non-administrators.
- It can do this separately for public and for private channels.
- It can block deletion of channels by non-administrators, also of channels that they own, public or private.
- A typical setting: non-administrators can create a channel, public or private, but cannot delete it.
- An organization can allow owners to set the allowed kinds of their namespaces, and the kinds of grants on them.
- An administrator can override each such value for one seat. The override can give more or less than the organization value.
- An administrator sets all of this. It does not depend on teams.

**As found in code (`e5f6398`).**

*What a channel is*

- Statefs has no channel. It has a namespace: one row in `statefs_cluster_namespace_pin` (`cluster/pkg/postgres/schema.sql`, pin columns read at `cluster/pkg/postgres/scopes.go:161`). A namespace has a tenant, an optional owner seat, an optional creator seat and a `scope` JSON blob that the caller writes. The directory does not interpret the scope for access (`cluster/pkg/api/namespaces.go:100-117`).
- A parley channel is one namespace. `CreateShared` calls `st.Open(ctx, name, naming.Shared{...}.Scope())` (parley `pkg/plugin/shared.go:197`). The adapter calls `CreateNamespaceWith`, which is `POST /api/v1/cluster/namespaces` (parley `pkg/store/statefs/statefs.go:96-100`; statefs client `client/named.go:37-44`). The scope is `{kind: conversation, mode: shared, class: [shared]}` (parley `pkg/naming/naming.go:48-51`). A duplicate name returns the existing namespace (parley `statefs.go:107-120`).
- Parley creates by display name. It sends no namespace ID, so the directory makes the ID. A duplicate name is not found at the reuse check (`reuseExistingNamespace` answers only for a chosen ID, `namespaces.go:618-623`). It shows at `labelNamespace` (`namespaces.go:411`, called at `:551`), after the pin and the claim exist. The refusal there answers 409 and returns with no unpin (`namespaces.go:551-554`). The namespace stays: claimed, scoped, usable and unnamed. Parley then reads the 409 as "the name is taken" and finds the existing one (parley `statefs.go:102-120`). This leftover exists today. It matters here, because an owner whose `delete` is refused cannot remove it. A separate fix closes it before this RFC's build (§10 step 0a).
- Parley makes other namespaces the same way. An agent session record is `kind: conversation, mode: agent`, class `[private, session]` (parley `pkg/naming/class.go:62-66`, `pkg/capture/push.go:334`). An agent record is class `[private, agent]`. These are namespaces that agent seats create on every session. Capture fails the push when the create fails: `push: open conversation: …` (parley `push.go:334-337`). The class is a display label. Today these records have no extra protection: the owner can grant on them. The only grant call in parley is the user command `parley grant` (parley `shared.go:1621`).
- Parley deletes a channel with `DeleteConversation`, which calls `DeleteNamespace` (parley `pkg/plugin/delete.go:26-47`; statefs client `client/client.go:1236`, `client/trash.go:79`). That is `DELETE /api/v1/cluster/namespaces/{ns}`. Parley reads a 403 as "this identity does not own it with the own capability" (parley `delete.go:18-20`, the call at `:47`). A second caller is the conformance cleanup (parley `pkg/plugin/cleanup.go:65`). Its refusal text says "manage capability" (`cleanup.go:75`).

*What public and private mean today*

- No public or private concept exists in statefs. Access to a namespace is by owner, grant, sponsorship or administrator. `namespaceNeedsGrant` is the rule (`cluster/pkg/api/identity.go:3966`): a seat needs a grant unless it owns the namespace, or the namespace has no owner and no creator (an operator-made pin). That pin is "tenant-wide" (`docs/cluster/PERMISSIONS.md:96`, `:439`). The listings use the same test in SQL (`cluster/pkg/postgres/nsclasses.go:127-141`, `cluster/pkg/postgres/scopes.go:292-299`).
- Parley's `private` and `shared` are classes in the scope. The code says "A class is a DISPLAY group, never an access rule: grants alone decide who reads a namespace" (parley `pkg/naming/class.go:5-10`).
- Thus every namespace that a seat makes today is `private` in the sense of this RFC: the owner, the administrators and the operator reach it, and so does any seat that holds a grant. Parley shows one that has grants as "shared". A "public channel" does not exist. A non-administrator cannot make a tenant-wide namespace. Only a caller with no seat can: the operator, or a break-glass bearer that names `?tenant=` (`stampOwnership`, `namespaces.go:347-383`, `IdentityFromClaims` answers "no identity" for it, `cluster/pkg/auth/identity.go:203-227`). Both leave a pin with no owner and no creator.

*How a seat joins a channel today*

- No "public", "open", "joinable" or "discoverable" flag exists in statefs core (a search of `cluster/`, `docs/`, `user-ui/src`, `node/`, `client/` and `cli/` finds none that concerns access) or in parley (a search of `pkg/`, `cmd/` and `docs/` finds none). {unverified: the search was by name; a flag under another name would be missed.}
- In parley, `join` is a local subscription. It first proves read access: `st.Head` must not be refused, and a refusal says "no read access; ask a tenant admin for a grant" (parley `pkg/plugin/shared.go:300-349`). It writes a cursor on the machine, not on the directory. The access itself is a statefs grant, made by an administrator or by the owner: `parley grant` calls `GrantNamespace` (parley `shared.go:1599-1627`; statefs `client/named.go:307`), which is `POST /api/v1/tenant/grants` (`handleGrants`, `identity.go:2686`).
- A seat cannot give itself a grant. On the owner path `handleGrants` requires `ownsNamespace` (`identity.go:2882`). On the administrator path it requires `manage`. So a seat that holds neither cannot reach a channel that it was not given. No route lets a seat ask for access.
- A seat finds a channel it has no grant on only if it can see it: the listings show a namespace to its owner, a grantee, the sponsor of the owner, or to every seat when the pin is operator-made (`nsclasses.go:139-141`, `scopes.go:296-299`), and `GET …/namespaces/{ns}` follows `metaVisibleTo` (`namespaces.go:818`, called at `:798`).

*Who creates a namespace*

- A bearer (a seat) creates with `handleNamespaceCreate` (`cluster/pkg/api/namespaces.go:446`). The only gate is the capability `write` (`:448`, `bearerCan`, `:229`). The seat becomes the owner (`stampOwnership`, `:342`; `ClaimNamespace`, `cluster/pkg/postgres/identity.go:1409`). Order on this path: reuse check (`:488`), name wall (`:495`), placement `router.Resolve` (`:506`), claim (`:518`), scope, display name. The pin is born at `:506`. A refusal after `:506` must unpin (`unpinAfterFailedCreate`).
- An application creates with `handleApplicationNamespaceCreate` (`cluster/pkg/api/appnamespaces.go:120`). The application is seated in `_cluster`. It owns nothing. The creator column holds the application seat.
- The cluster credential creates with `handleResolve` (`POST /api/v1/cluster/resolve/{id}`, route `cluster/pkg/api/server.go:312`, handler `:1040`). `handleRepin` (`POST /api/v1/cluster/state/{id}/repin`, route `server.go:364`, handler `:984`) moves a pin between nodes and creates nothing. Both call `authorizeCluster` (`server.go:1173-1190`). It accepts the cluster token, or a bearer seated in `_cluster` with `write` or `manage`. A seat of a tenant gets 401. Neither route checks a tenant. The operator also creates through `handleNamespaceCreate` with no claims.
- A data-plane write creates nothing. The ticket route answers 404 "namespace not pinned" when no pin exists (`cluster/pkg/api/identity.go`, after the pin read near `:4096`). There is no create-on-first-write for a seat.

*Who deletes, restores and purges*

- Delete moves the namespace to the trash (`handleNamespaceDelete`, `namespaces.go:1228`; `moveToTrash`, `cluster/pkg/api/trash.go:130`). Without a trash store it tears down at once (`namespaces.go:1240`). The trash keeps the data for the retention window of the tenant (`trash.go:1-33`). A trashed namespace takes no writes and still holds its name.
- The delete rule is `mayDeleteNamespace` (`namespaces.go:1253`). It calls `bearerOwnsNamespace` (`namespaces.go:246`). Allowed: the operator; the owner with `own` (`:304`); an administrator with `manage` (`:308`); the sponsor of the owner with `own` (`:316`, `sponsorOwns`, `cluster/pkg/api/invitations.go:691`). An unowned namespace is admin-managed. The code comment says "A future manage GRANT level (not built) is one more clause here and nowhere else" (`namespaces.go:1250-1252`).
- Restore uses the same rule: `handleNamespaceRestore` (`trash.go:314`) calls `mayDeleteNamespace` (`trash.go:325`).
- Purge now is an administrator with `manage` or the operator, never the owner (`mayPurgeNamespace`, `trash.go:368`; `handleNamespacePurge`, `trash.go:386`). The retention sweep purges by itself (`DuePurges`, `trash.go:503`).
- An application deletes and restores what it made: `handleApplicationNamespaceDelete` (`appnamespaces.go:435`), `handleApplicationNamespaceRestore` (`trash.go:609`). Its guard is `applicationOwnsNamespace` (`appnamespaces.go:70-100`).
- So delete is not admin-only today. An owner can delete. An administrator can delete any namespace of the tenant. The operator can delete any.

*Other powers of an owner*

`bearerOwnsNamespace` is one gate used by seven routes. The owner, an administrator and the sponsor pass it alike.

| Power | Route | Handler and gate |
|---|---|---|
| change scope (labels, class, tags, description) | `PATCH /api/v1/cluster/namespaces/{ns}` | `handleNamespaceEnrich`, `namespaces.go:1178`, gate `:1194` |
| cordon, uncordon (write freeze) | `POST …/cordon`, `…/uncordon` | `handleNamespaceCordon`, `namespaces.go:1457`, gate `:1464` |
| set the durability floor | `POST …/durability` | `handleNamespaceDurability`, `namespaces.go:1510`, gate `:1518` |
| declare indexes | `PATCH …/indexes` | `handleNamespaceIndexes`, `cluster/pkg/api/indexes.go:149`, gate `:158` |
| add, drop, rebuild one index | `POST/DELETE …/indexes…` | `changeIndexDeclaration`, `cluster/pkg/api/indexmanage.go:66`, gate `:71` |
| delete, restore | `DELETE …/{ns}`, `POST …/restore` | `mayDeleteNamespace`, `namespaces.go:1253` |
| share: grant and revoke access | `POST/DELETE /api/v1/tenant/grants` | `handleGrants`, `identity.go:2686`; an owner needs cap `own` and `ownsNamespace` (`identity.go:2882`); an owner grants at most what its own credential holds |

*Allowed kinds today*

- Set or remove the rules of a namespace: the operator, or an administrator with `manage` in the tenant of the namespace (`kindRulesPlane`, `cluster/pkg/api/allowedkinds.go:97`; `kindRulesAdmin`, `:114-119`). Never an owner, a sponsor, a grantee or an application. The refusal text is `kindsAdminOnly` (`:27`). Both routes call it (`handleAllowedKindsPut`, `:33`; `handleAllowedKindsDelete`, `:55`).
- Set the kinds of a grant: the operator, or an administrator with `manage` who is not cluster-seated (`mayGrantKinds`, `allowedkinds.go:155-160`, called at `identity.go:2769`). An application is refused.
- The recorded reason is in the file header (`allowedkinds.go:1-7`), in `PERMISSIONS.md:592` and in RFC-0035: "An agent owns the namespaces that it makes. If an owner could set the rules, an agent could give itself each kind."
- The owner and the administrator also need a grant for a `by_grant` kind (`PERMISSIONS.md:593`; `ticketKinds`, `allowedkinds.go:186-188`). An owner cannot set `kinds` on any grant. An owner can still change the access of a grant.

*Tenant settings today*

- A tenant is `statefs_tenant` (`schema.sql:156`). It has one setting: `namespace_retention_days INTEGER NOT NULL DEFAULT 30` (`schema.sql:938-941`, with a range check added by a `DO $$` block). No policy table exists.
- The operator writes it (`handleTenantSettingsPut`, `trash.go:549`, route `server.go:262`). The code says "never a tenant admin" (`trash.go:546-548`). A tenant administrator can only read it (`handleTenantSettingsGet`, `trash.go:586`, route `server.go:263`).
- The setting is read on the request path with one indexed query per use (`NamespaceRetentionDays`, `cluster/pkg/postgres/trash.go:368`). Nothing is cached. A tenant policy that an administrator writes would be the first.

*Who is the caller*

- The acting token carries the seat (a token from `act_as` names the target seat, so it is a seat token, not an application token): `MembershipID`, `IsAdmin`, `Caps`, `Kind` (`person`, `service` or `agent`), and for `act_as` the application as `Actor` (`cluster/pkg/auth/identity.go:69-90`; `Kind` is a token claim, `:165`, `:209`). The code states that nothing in the authorization path may branch on the actor (`identity.go:77-87`, D-A12). The subject seat decides.
- "Administrator with `manage`" in this RFC means an admin seat (`is_admin`) whose token holds the capability `manage` (`tenantAdminPower`, `identity.go:757`). A seat of an administrator whose token was narrowed to `own` is a non-administrator for this RFC. A token with no caps list (a pre-capability token) leaves the decision to the seat alone: `bearerOwnsNamespace` passes the owner, the admin and any seat on an ownerless pin (`namespaces.go:299-303`). §6.3 rule 3 defines the subject for it.
- A caller with no seat is the operator class: no claims, the cluster credential, or a break-glass bearer. `IdentityFromClaims` answers `ok=false` for the last (`cluster/pkg/auth/identity.go:203-227`, test `identity_test.go:35`). Such a caller has no membership, so it holds no seat value. The policy never asks it (§6.3 rule 1).
- An application's own key is seated in `_cluster`. `act_as` is different. The token that `act_as` mints names the target seat. It is not cluster-seated. With `admin: true` on an admin seat it holds `manage` (`identity.go:3581-3604`). So it passes an administrator check as that seat (D-A12).
- `person`, `service` and `agent` are the kind of the seat. A person can mint a key for its own seat (`cluster/pkg/api/sponsors.go:38-41`), and the token carries the kind of the seat (`identity.go:3384`). A program that runs on a key of a `person` seat is a `person` for every kind test. The directory cannot tell it apart. This RFC adds a mark for it (§6.2, §6.3 rule 6).
- A sponsor may act as owner of what its sponsored seat owns, with `sponsor_access: own` (`sponsorOwns`, `invitations.go:691`; `PERMISSIONS.md:359`).

*The console and the clients*

- Create button: `Namespaces.jsx:16` opens the dialog in `dialogs.jsx:80-110`. The call is `api.createNamespace` (`user-ui/src/api.js:321`).
- Delete button: shown when `canShare` is true, that is the owner or an administrator (`user-ui/src/org/inspect/inspect.jsx:396`, `:443`). The dialog says "This cannot be undone" (`:449`). That text is stale: delete moves to the trash. This is a finding, not part of this RFC.
- Allowed kinds editor: `user-ui/src/org/inspect/allowedKinds.jsx:35`. Grant dialog: `user-ui/src/org/dialogs/GrantDialog.jsx`. Menu: `user-ui/src/org/sections.js:6-19` (no policy page). The CLI has `delete` and `restore` (`cli/internal/verbs/trash.go:33-66`, `:82-99`) and create (`cli/internal/verbs/identity.go:48`).

**Already decided.**

- RFC-0035: allowed kinds, `everyone`, `by_grant`, the ticket `kinds` list and the member check do not change. This RFC changes only who may set them.
- RFC-0019 (D-A12): the actor of `act_as` is for the record, not for the gate.
- Purge now stays an administrator power (`trash.go:368`). This RFC does not move it.
- The ticket format and the member do not change.

**Vocabulary.** The glossary is not in this branch at this commit. New terms are listed for the change that registers this RFC (§10 step 6).

- **owner power** — an action that the owner of a namespace, or the sponsor of the owner, may take on that namespace, or take when it makes one. The list is closed (§6.2).
- **organization policy** — the values of the owner powers for the non-administrator seats of one organization.
- **seat value** — a value of one power for one seat. It replaces the organization value for that power.
- **visibility** — a property of a namespace, one of two values. `private`: the default and today's behavior; the owner, the sponsor of the owner, administrators and the operator reach it, and so does any seat or team that holds a grant. `public`: `private`, and every live seat of the organization may see it and join it by itself. It is new. `public` alone gives no read and no write. Parley's "shared" is a display class for a `private` namespace that has grants. It is not a visibility.
- **self-join** — the act of a seat that gives itself access to one `public` namespace. The access is the namespace's `join_access`. The grant row is marked `origin = 'join'`. It is not team membership.
- **join mode** — `open` or `approval`: how a self-join becomes access on one `public` namespace. `open`: at once. `approval`: the join is a join request, and the owner or an administrator approves it. Default `open`.
- **join access** — `read` or `write`: the access that a self-join gives on one `public` namespace. Default `write`.
- **join request** — one pending row for a seat that asked to join a `public` namespace with join mode `approval`. It expires 7 days after it was made, and a sweep deletes it. It stores whether the key that asked was self-minted. An approval turns it into the same grant that an open join writes.
- **self-minted key** — a key that a person mints for its own seat (RFC-0034). It carries a mark that the policy reads. For the risky powers it counts as a seat that is not a person (§6.3 rule 6). A password sign-in session has no mark (§8 Security 25).
- **basis** — why a caller passed the lifecycle gate: `operator`, `admin`, `owner` or `sponsor`. It is new in the code (§6.3). The *strict owner basis* (`ownsAsOwner`, rule 12) is the owner alone: the pin has an owner, the owner is the caller's seat, and the token holds `own`. It excludes the sponsor.

## 2. Goals and non-goals

**Goals**

- An administrator with `manage` can set, for the organization, a value for each owner power in the v1 list (§6.2).
- The same administrator can set a value for one power on one seat. It wins whole over the organization value, for that power only.
- "Non-administrators create, but do not delete" is one setting, and it works on the first delivery step (§10 step 2).
- The organization can refuse the creation of each visibility (`private`, `public`) on its own.
- A `public` namespace can be joined by any live seat of the organization, at once or by an approval of the owner or an administrator. A join never lowers access that the seat has.
- The built-in default of every power equals today's behavior. A directory with no policy rows behaves as now.
- One resolver answers every "may this seat use this power". Each route that needs it calls it (§6.5). A route that does not is a defect (I-6).
- The two kinds powers, and the self-join, cannot be turned on for a seat that is not a person, or for a key that a person minted for its own seat, by accident.
- A client cannot bypass the policy: the check is in the directory, at the route.

**Non-goals**

- Teams, and a team-level value. This RFC does not depend on RFC-0039. A team value is future work (§13). Precedence then would be seat, team, organization.
- Policy for administrators or the operator. They are never limited by it (§6.3 rule 1).
- Policy for applications on their own routes (`/api/v1/tenant/namespaces`). An application is not a seat. Its scopes are the limit (§12 Q11).
- Purge now. It stays an administrator power.
- Policy that depends on the content or the kind of a namespace ("channel" against "data"). Statefs does not know what a channel is (§3 Option C).
- A faster apply than the next request. Nothing is cached, so none is needed.
- Deny rules that win over an administrator.
- The owner powers of cordon, durability, indexes and scope edit in v1 (§6.2 lists them as v2).

## 3. Options considered

### Option A — No change

Keep the owner rules in code. An organization that wants "no delete" removes `own` from the credentials of its seats.

- **For:** nothing to build.
- **Against:** the capability `own` also opens sharing, cordon and every other owner power. The lever is too coarse. It cannot give a power to one seat. It cannot express "create but not delete" for one organization only. A seat that holds `write` and not `own` still owns what it creates, but cannot manage it at all.
- **Cost:** none. Each organization that wants the rule works around it.

### Option B — Enforce in parley only — rejected

Parley refuses to create or delete a channel when a local rule says so.

Rejected. Parley is one client. A client with a valid credential can call the directory directly: `POST /api/v1/cluster/namespaces`, `DELETE /api/v1/cluster/namespaces/{ns}`, the statefs CLI, the Python client and the home console all do it. The directory is the only place that every path passes. Parley may still read the policy to show or hide buttons (§6.5 clients).

### Option C — A per-organization policy in the directory, enforced at the routes (adopted)

Two tables: the organization values and the seat values. One resolver. Each route that creates, deletes or lets the owner use a power calls it, after the existing checks.

- **For:** one rule for every client. Defaults equal today's behavior. A seat value gives the per-seat exception that the requirement asks for. The resolver is small and testable. The code already has the right seam: one lifecycle gate (`bearerOwnsNamespace`) and one delete rule (`mayDeleteNamespace`).
- **Against:** every route must call it. A missed route is a bypass. §6.5 lists every path, and an oracle walks the route table.
- **Cost:** three tables, one trigger, nine new columns, one resolver, 29 enforcement paths, new routes and a console page.

### Option D — Per-namespace flags

An administrator, or the creator, sets a flag on each namespace: "undeletable by its owner", "owner cannot change visibility".

- **For:** fine control. The flag travels with the namespace.
- **Against:** the creator is the non-administrator. A flag that the creator sets is no limit. A flag that an administrator sets must be set after each create, so the window between create and flag is open. It cannot say "block creation". It leaves the organization with no default.
- **Cost:** a column per power. A route to set each. No fix for creation.

### Option E — Put the policy in the tenant row as one JSON column

One `policy JSONB` column on `statefs_tenant`.

- **For:** one read per request. No new table.
- **Against:** a seat value needs a place. A second JSON on the membership row repeats the same shape. A JSON blob has no foreign key from a seat, so a removed seat keeps its value, and no constraint says which powers exist. Row per power gives a key, a cascade and a closed list.
- **Cost:** about the same. Less safe.

### Comparison

| | A: none | B: parley only | C: directory policy | D: namespace flags | E: JSON column |
|---|---|---|---|---|---|
| A client can bypass it | not applicable | yes | no | no | no |
| Blocks creation | no | no (a client can call the API) | yes | no | yes |
| Blocks owner delete, not admin delete | no | no | yes | partly | yes |
| Per-seat exception | no | no | yes | per namespace | needs a second JSON |
| Default equals today | yes | yes | yes | yes | yes |
| Cascade when a seat is removed | not applicable | not applicable | yes | not applicable | no |
| Route changes | none | none | 29 paths | many | 29 paths |

### Prior art

Not researched. {unverified: how other chat and storage systems separate "create", "delete" and "make public" at organization level, and how they rank a per-user value against an organization value.} Q13 ruled that it is not needed.

## 4. Decision

**Adopted.** Option C. An organization policy of owner powers, with a seat value per power. One resolver in the directory: operator and administrator first, then the seat value, then the organization value, then the built-in default. The built-in default of each power is today's behavior. The two kinds powers and the self-join are refused for a seat that is not a person, and for a key that a person minted for its own seat, unless a seat value exists. A new `visibility` column gives "private" and "public" a meaning: `private` is today's rule, and `public` is `private` plus a self-join by every live seat of the organization, at once or by approval. All questions are ruled (§12).

## 5. Rationale

The requirement has two halves that look different and are one mechanism.

- *Limit what owners do today:* create, delete, share. The default is "allowed". The policy subtracts.
- *Open what owners cannot do today:* make a namespace public, change visibility, set kinds. The default is "refused". The policy adds.

Both are "an owner power with a default and an override". One table shape and one resolver serve both. The route code already has one place where owner, sponsor and administrator are told apart (`bearerOwnsNamespace`). The only new fact is the *basis* of the pass. If the basis is `owner` or `sponsor`, the policy applies. If it is `admin` or `operator`, it does not. This keeps rule 1 simple: administrators are never limited, so an administrator cannot lock itself out.

**Why the seat value wins whole.** The shape is the same as the grant precedence ruled for teams: the most specific setting wins, for its own power. A power has one boolean value, so "whole" and "per field" are the same. An override for `delete` says nothing about `create_private`. That is why overrides are per power and not per policy.

**Why the kinds powers need more than a value.** The risk is in the file header of `allowedkinds.go:1-9`: an agent owns what it makes, so an owner who could set the rules could give itself each kind. The code shows what that means. A new namespace has no rules, and a namespace with no rules gives a ticket no limit (`ticketKinds`, `allowedkinds.go:192-202`). So an owner already writes any kind on a namespace that has no rules. The owner gains nothing by setting rules on it. The real risk is on a namespace where an administrator set rules: for example `post.decision` in `by_grant`, so that only a granted seat writes it. An owner who may set the rules can then widen them (`PUT` with `everyone: [post.decision]`) or remove them (`DELETE`, `allowedkinds.go:33-62`). Either act ends the limit that the administrator set. If a person must approve a gated step by a `post.decision` row, an agent that owns the namespace could then write that row itself. The damage is limited to namespaces that the agent owns and namespaces where it may grant. It cannot touch the rules of a namespace that it does not own. Thus a gate that matters must live on a namespace that an administrator or a person owns. But an organization that turns the power on for "all seats" would turn it on for agents, and nobody would notice. The ruling closes this: an organization value cannot turn on the two kinds powers, or the self-join, for a seat whose kind is not `person`, or for a key that a person minted for its own seat. The administrator must write a seat value for that seat. This is a deliberate act with a name on it, in the log. The two kinds powers apply on the basis `owner` only, never through sponsorship. The gate tests the kind of the seat and the mark of the key. It cannot see what runs on a key that an administrator minted for a person seat (§6.3 rule 6, §8 Security 4).

**Why a new `visibility` column and not the scope.** The scope is a blob that the owner writes (`PATCH …/{ns}` accepts any key, `namespaces.go:1178`). The directory must not read access from it. The code says the pin column is the wall, not the scope (`namespaces.go:279-285`). A pin column that only the directory writes is safe. It also gives "private" and "public" one definition in code, which today does not exist.

**Why `private` stays open to grants.** A first draft made `private` refuse every grant, and gave today's namespaces a third value. The ruling keeps today's behavior: grants are allowed on a `private` namespace, and `private` is the default. A `private` namespace that has grants is what parley shows as "shared", a display class. So no grant writer needs a visibility guard, no change to `private` needs a grant count, and there is no lock race between a grant and a change of visibility. The new column matters for `public` only.

**Why `public` gives no access by itself, and a join writes a grant.** The first idea was to reuse the operator-made pin, which every seat can read and write because `namespaceNeedsGrant` answers "no" for it (`identity.go:3966-3985`). Rejected: it would change the ticket route and every reader of access for every namespace, and a seat could not leave. With a self-join that writes an ordinary grant, the ticket route, the member and the grant readers do not change. The ticket route does not read `visibility`. The access is visible in the grants list, with its `origin`. An administrator can revoke it. It is the same access that parley already needs: a seat reads a channel only after it holds a grant (parley `pkg/plugin/shared.go:347-349`). `public` changes only who may *see* the namespace and who may *ask* for the grant. The join mode (`open` or `approval`) and the join access (`read` or `write`) are per-namespace values (§12 Q6, Q20). With `approval`, a request is a row that an owner, an administrator or the operator turns into the same grant, so the ticket route, the member and the floor rule need no second path.

**Assumptions that change the answer.**

- If "public" in the requirement means only a label in the console list, with no access change, the join routes and the readers of `public` (§6.5 V1 to V4, J1, J5, J6) are not needed. The policy then gates a scope label that has no security value, and the powers `create_public` and `self_join` drop out. Q6 ruled that `public` means a join.
- If an organization needs one value for a group of seats, a team value is needed (§13).
- If a refused owner needs a "request deletion" flow, that is a separate feature (§13). It would reuse the join-approval flow.

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** A seat asks to do something with a namespace that it owns, or to make a new one. The directory first checks the old rules. Then it asks the policy: administrators always pass; for other seats the seat value, then the organization value, then the built-in default decide. A namespace also has a visibility. `private` is today's rule. A `public` namespace can be joined by any seat of the organization, at once or after an approval.

```mermaid
flowchart LR
  who["a seat asks:<br/>create, delete,<br/>make public, set kinds,<br/>join..."] --> old{"the old checks:<br/>wall, capability,<br/>owner or sponsor"}
  old --> pol{"the policy:<br/>administrator passes;<br/>else seat value,<br/>else organization value,<br/>else today's default"}
  pol -->|allowed| do["the route does its work<br/>(a join writes one grant,<br/>or one request to approve)"]
  pol -->|refused| no["403 with a code<br/>and the power's name"]
```

Not shown: the operator, who is never asked, and the ticket path, which the policy does not touch.

**C1 — context.** The actors around the directory.

```mermaid
flowchart TB
  admin["organization administrator<br/>(admin seat with manage)"] -->|"sets values for the organization<br/>and for one seat; approves joins"| home["home console"]
  owner["non-administrator seat<br/>(person or agent)"] -->|"creates, deletes, shares,<br/>joins, approves joins to its own"| home
  owner -->|"same calls"| cli["statefs CLI and parley"]
  home --> dir["directory"]
  cli --> dir
  op["operator"] -->|"never limited"| dir
  dir --- pg[("directory database")]
  dir -. "unchanged" .-> member["node member"]
```

Not shown: applications, the query service, and the sponsor. An application is not a seat. The sponsor is a seat and the policy applies to it (§6.3 rule 3).

**C2 — containers.** What runs where. What is new.

```mermaid
flowchart TB
  ui["home console<br/>[new] Policy page, seat override,<br/>join requests panel, Join button<br/>[changed] create dialog, Delete button,<br/>kinds editor, grant dialog"] --> api["directory API<br/>[new] /api/v1/tenant/policy routes<br/>[new] namespaces/{ns}/visibility<br/>[new] namespaces/{ns}/join (join, leave)<br/>[new] /api/v1/tenant/join-requests<br/>[changed] gates (6.5)"]
  cli["CLI and parley<br/>[changed] refusal texts, visibility on create"] --> api
  api --> res["[new] policy resolver<br/>MayUse(seat, power)"]
  res --> db[("directory database<br/>[new] statefs_tenant_policy<br/>[new] statefs_seat_policy<br/>[new] statefs_join_request<br/>[new] pin.visibility, join_mode, join_access<br/>[new] grant.origin<br/>[new] authenticator.self_minted<br/>[new] enrollment_token.self_minted")]
  api --> tk["ticket and member<br/>(unchanged format, unchanged route)"]
```

Not shown: replication, the member state and the query service. None of them read the policy.

**C3 — components.** Inside the directory API.

```mermaid
flowchart TB
  create["handleNamespaceCreate<br/>G1"] --> R
  del["mayDeleteNamespace<br/>G2 delete + G3 restore"] --> B["bearerOwnsNamespace<br/>[changed] returns the basis"]
  B --> R
  share["handleGrants<br/>G4 share, G5 kinds of a grant"] --> R
  kr["kindRulesPlane<br/>G6 allowed kinds"] --> R
  vis["POST .../visibility<br/>G7 [new]"] --> R
  join["POST .../join<br/>J1 [new]: self_join, then<br/>one grant row or one request,<br/>never lowers"] --> R
  appr["join-requests list, approve, deny<br/>J6 [new]: strict owner, administrator,<br/>operator; share for an owner"] --> R
  R["policy.MayUse<br/>(pure Go, table-tested)"] --- S["store: one query<br/>tenant rows + seat rows"]
  S --- DB[("statefs_tenant_policy<br/>statefs_seat_policy")]
  w["grant writers: UpsertGrant,<br/>UpsertGrantKinds, join insert<br/>[changed] set origin"] --- DB2[("statefs_grant, pin")]
  rd["metaVisibleTo, FindByScope,<br/>tenantNamespaceBase<br/>[changed] show a public pin"] --- DB2
  join --- DB3[("statefs_join_request")]
  appr --- DB3
```

Not shown: the policy routes themselves (§6.3), the leave route, and the v2 powers (§6.2), which would add gates on the same resolver. The ticket route does not appear: it reads grants as before and does not read `visibility`.

**C4 — code: a non-administrator seat creates a public channel.** The new steps go after the reuse check, the name wall and a display-name check, and before placement, so a refusal leaves no pin.

```mermaid
sequenceDiagram
  participant C as caller (person seat, not admin)
  participant H as handleNamespaceCreate
  participant P as policy.MayUse
  participant S as store
  C->>H: POST /api/v1/cluster/namespaces {display_name, scope, visibility: public}
  H->>H: namespaceWritePlane, bearerCan(write)
  H->>H: reuseExistingNamespace (name is new)
  H->>H: refuseBadNamespaceName, refuseChosenID
  H->>S: display name taken in this tenant? (no)
  H->>P: MayUse(seat, create_public) (then MayUse(seat, share), Q37)
  P->>S: tenant rows and seat rows (one query)
  S-->>P: org: create_public=refused - seat: none
  Note over P: not operator, not admin - no seat value -<br/>org value refused
  P-->>H: refused, source org
  H-->>C: 403 {error, code owner_power_refused, power create_public}
  Note over H: router.Resolve was not called: no pin, nothing to unpin
```

Same path when the value is allowed: `MayUse` answers allowed, the handler asks `share` too (a `public` create needs both, Q37), and goes on to `router.Resolve`, `stampOwnership` and the scope write. The claim stamps `visibility`, `join_mode` and `join_access` in the same statement as the owner (§6.2). If the display name is taken, the handler answers 409 before it asks the policy, so a refused power never hides a name conflict (§6.3 rule 9).

**C4 — code: an owner tries to delete.**

```mermaid
sequenceDiagram
  participant C as caller (owner, person seat, not admin)
  participant H as handleNamespaceDelete
  participant M as mayDeleteNamespace
  participant B as bearerOwnsNamespace
  participant P as policy.MayUse
  participant S as store
  C->>H: DELETE /api/v1/cluster/namespaces/orders
  H->>H: namespaceWritePlane
  H->>M: mayDeleteNamespace(ns, claims)
  M->>B: bearerOwnsNamespace(ns, claims)
  B-->>M: allowed, basis owner (owner clause, cap own)
  M->>P: MayUse(seat, delete)
  P->>S: tenant rows and seat rows
  S-->>P: org: delete=refused - seat: none
  P-->>M: refused
  M-->>C: 403 {error, code owner_power_refused, power delete}
  Note over H: moveToTrash was not called. The same gate stops restore.
```

If the same caller is an administrator with `manage`, `bearerOwnsNamespace` returns basis `admin` (the owner clause is skipped because the admin clause matches first in the new order), and the policy is not asked.

**C4 — code: a join with approval.** The namespace is `public` with `join_mode: approval`.

```mermaid
sequenceDiagram
  participant B as ben (seat, no access)
  participant J as join route
  participant P as policy.MayUse
  participant S as store
  participant A as ana (owner)
  participant H as approve route
  B->>J: POST /api/v1/cluster/namespaces/lounge/join
  J->>J: ticket preamble, tenant wall, public test, state checks, access table (row)
  J->>P: MayUse(ben, self_join)
  P-->>J: allowed
  J->>S: upsert join request (lounge, ben, write, self_minted, expires_at)
  J-->>B: 202 {namespace, requested: true, expires_at}
  A->>H: POST /api/v1/tenant/join-requests/{id}/approve
  H->>H: strict owner basis (ownsAsOwner), cap of the request access
  H->>P: MayUse(ana, share) (owner basis)
  P-->>H: allowed
  H->>P: MayUse(ben, self_join) from the stored facts
  P-->>H: allowed
  H->>S: re-check, then INSERT grant origin join (grantPin), delete request
  H-->>A: 200 {namespace, seat, access, joined: true}
```

With join mode `open` the join route skips the request: it writes the grant row at once, in the same statement that the approval uses.

### 6.2 Data and formats

**The closed list of powers.** The list is a Go constant, not a table. A value in the tables that is not in the list is refused by a named CHECK.

| Power | Meaning | Built-in default (today) | In v1 |
|---|---|---|---|
| `create_private` | create a namespace with visibility `private` (all creation today) | allowed. Without it parley's session records (§6.6) would fail on a default directory | yes |
| `create_public` | create a namespace with visibility `public`. A `public` create or a change to `public` also needs `share` (Q37) | refused (a non-administrator cannot make a tenant-wide namespace today) | yes (from step 5) |
| `delete` | move an owned namespace to the trash, trash it by the console, and restore it | allowed. Refused means only an administrator or the operator deletes, trashes or restores | yes |
| `change_visibility` | change the visibility, the join mode or the join access of an owned namespace. A change to `public`, or of the join settings of a `public` namespace, also needs `create_public` and `share`. A change to `private` needs only this power: it widens nothing | refused (the property does not exist today) | yes (from step 5) |
| `set_allowed_kinds` | set or remove the allowed kinds of an owned namespace | refused (RFC-0035) | yes |
| `set_grant_kinds` | set `kinds` on a grant on an owned namespace | refused (RFC-0035) | yes |
| `share` | grant and revoke access on an owned namespace; also approve a join request on it; also make or change a namespace to `public` (Q37) | allowed | yes |
| `self_join` | the seat joins a `public` namespace by itself (§6.3 rules 15 to 18). It is a power of the *joining* seat, not of the owner | allowed for a `person` seat; refused for any other kind, and for a self-minted key, unless a seat value exists. No namespace is `public` today, so this changes nothing today | yes (from step 5) |
| `cordon` | freeze and thaw writes | allowed | v2 |
| `durability` | set the durability floor | allowed | v2 |
| `indexes` | declare, add, drop, rebuild indexes | allowed | v2 |
| `scope_edit` | change the labels of the scope | allowed | v2 |

Why these are in v1: they are the powers in the requirement, plus `share`. Without `share` an owner can give every seat in the organization a grant, one by one. That makes a namespace as open as a public one while `create_public` is refused. In the same way, a `public` namespace with open join is a share to the whole organization, so a `public` create or a change to `public` asks `share` too (Q37). The v2 powers change cost and availability, not who sees the data. They use the same gate (`bearerOwnsNamespace`) and can be added without a format change: a new name in the closed list, a gate call, a default, and a new list in the named constraint. Not in the list at all: purge now (already administrator-only), move between groups and between tenants (operator console only, `server.go:340-346`), and the member management routes (administrator only).

A new organization can be seeded with other values at creation: the creation writes the organization rows that the operator names. Without them the built-in defaults apply, which are today's behavior.

**Tables (sketch, not run).** Which step lands what: step 1 lands the membership unique constraint, `statefs_tenant_policy`, `statefs_seat_policy`, their constraints and indexes, and the trigger with its first function body. Step 2 lands `authenticator.self_minted` and `enrollment_token.self_minted`. Step 5 lands the pin columns (Q34), `statefs_grant.origin`, the move audit columns, `statefs_join_request`, and the second function body.

```sql
-- sketch, not run
-- A pin has a visibility and two join settings. Every existing pin is private: the value
-- of today's access rule. The join settings have no effect on a private pin.
ALTER TABLE statefs_cluster_namespace_pin
    ADD COLUMN IF NOT EXISTS visibility TEXT NOT NULL DEFAULT 'private';
ALTER TABLE statefs_cluster_namespace_pin
    ADD COLUMN IF NOT EXISTS join_mode TEXT NOT NULL DEFAULT 'open';
ALTER TABLE statefs_cluster_namespace_pin
    ADD COLUMN IF NOT EXISTS join_access TEXT NOT NULL DEFAULT 'write';
-- One named constraint per rule, each in its own DO block. A later value is a new
-- migration that drops and adds the constraint by its name. An inline CHECK in a
-- CREATE TABLE IF NOT EXISTS can never grow: the statement does nothing on a table
-- that exists.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_pin_visibility_values'
           AND conrelid = 'statefs_cluster_namespace_pin'::regclass
    ) THEN
        ALTER TABLE statefs_cluster_namespace_pin ADD CONSTRAINT statefs_pin_visibility_values
            CHECK (visibility IN ('private', 'public'));
    END IF;
END $$;
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_pin_join_values'
           AND conrelid = 'statefs_cluster_namespace_pin'::regclass
    ) THEN
        ALTER TABLE statefs_cluster_namespace_pin ADD CONSTRAINT statefs_pin_join_values
            CHECK (join_mode IN ('open', 'approval') AND join_access IN ('read', 'write'));
    END IF;
END $$;

-- A grant says where it came from. 'direct' is every grant that exists today, and every
-- grant that an owner or an administrator writes. 'join' is a self-join row, written by an
-- open join or by the approval of a request. The column is `origin`, not `source`:
-- RFC-0039 uses `source` on the Grant JSON for 'direct' or a team name.
ALTER TABLE statefs_grant ADD COLUMN IF NOT EXISTS origin TEXT NOT NULL DEFAULT 'direct';
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_grant_origin_values'
           AND conrelid = 'statefs_grant'::regclass
    ) THEN
        ALTER TABLE statefs_grant ADD CONSTRAINT statefs_grant_origin_values
            CHECK (origin IN ('direct', 'join'));
    END IF;
END $$;

-- A key that a person mints for its own seat carries a mark. The policy reads it from the
-- acting token (auth.Identity.SelfMinted, a new claim). false = every key that exists.
ALTER TABLE statefs_authenticator ADD COLUMN IF NOT EXISTS self_minted BOOLEAN NOT NULL DEFAULT false;
-- The same mark on an enrollment token that a person minted for its own seat: the redemption
-- copies it onto the authenticator that it creates (identity.go:2658).
ALTER TABLE statefs_enrollment_token ADD COLUMN IF NOT EXISTS self_minted BOOLEAN NOT NULL DEFAULT false;

-- The tenant move audit row keeps the join settings, so a reversal can restore them
-- (statefs_namespace_move, schema.sql:631-648, has no such column today).
-- NULL = a row written before this RFC: a reversal restores private and the defaults.
ALTER TABLE statefs_namespace_move ADD COLUMN IF NOT EXISTS visibility_before  TEXT;
ALTER TABLE statefs_namespace_move ADD COLUMN IF NOT EXISTS join_mode_before   TEXT;
ALTER TABLE statefs_namespace_move ADD COLUMN IF NOT EXISTS join_access_before TEXT;

-- The organization value of one power. No row = the built-in default.
CREATE TABLE IF NOT EXISTS statefs_tenant_policy (
    tenant_id  UUID NOT NULL REFERENCES statefs_tenant(id) ON DELETE CASCADE,
    power      TEXT NOT NULL,
    allowed    BOOLEAN NOT NULL,
    set_by     UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    set_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, power)
);

-- The pair (id, tenant_id) on statefs_membership must be unique so that the pair can be the
-- target of the two composite foreign keys below. The table has only PRIMARY KEY (id) and
-- UNIQUE (identity_id, tenant_id) today (schema.sql:223-231). The id is already unique, so
-- the constraint can never fail on existing data. A DO $$ block that checks pg_constraint
-- first, as the pin foreign key does (schema.sql:384-395).
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_membership_id_tenant_unique'
           AND conrelid = 'statefs_membership'::regclass
    ) THEN
        ALTER TABLE statefs_membership ADD CONSTRAINT statefs_membership_id_tenant_unique
            UNIQUE (id, tenant_id);
    END IF;
END $$;

-- The value of one power for one seat. No row = no override.
CREATE TABLE IF NOT EXISTS statefs_seat_policy (
    membership_id UUID NOT NULL,
    tenant_id     UUID NOT NULL,
    power         TEXT NOT NULL,
    allowed       BOOLEAN NOT NULL,
    set_by        UUID REFERENCES statefs_identity(id) ON DELETE SET NULL,
    set_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (membership_id, power),
    FOREIGN KEY (membership_id, tenant_id) REFERENCES statefs_membership(id, tenant_id) ON DELETE CASCADE
);
-- The primary key leads with membership_id, so the cascade from a seat is indexed.
-- The tenant cascade and the console list (all seat values of one tenant) need tenant_id first.
CREATE INDEX IF NOT EXISTS idx_seat_policy_tenant ON statefs_seat_policy(tenant_id);

-- A pending join request: a seat asked to join a public namespace with join mode approval.
-- There is one row per seat and namespace. A new ask refreshes the row. There is no status
-- column: an approval or a denial deletes the row, and the event log keeps the outcome.
-- The namespace has no foreign key, as statefs_grant has none: the teardown deletes the rows
-- (DeleteGrantsForNamespace, §6.5 T1), so a reused name never inherits a request.
-- `kind` and `self_minted` are the facts of the asking seat and key at the time of the ask.
-- An approval has no token of the seat, so it re-runs the policy from these facts (rule 20).
CREATE TABLE IF NOT EXISTS statefs_join_request (
    id            UUID PRIMARY KEY,
    tenant_id     UUID NOT NULL,
    membership_id UUID NOT NULL,
    namespace     TEXT NOT NULL,
    access        TEXT NOT NULL,
    kind          TEXT NOT NULL,
    self_minted   BOOLEAN NOT NULL DEFAULT false,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at    TIMESTAMPTZ NOT NULL,
    UNIQUE (namespace, membership_id),
    FOREIGN KEY (membership_id, tenant_id) REFERENCES statefs_membership(id, tenant_id) ON DELETE CASCADE
);
-- tenant_id first: the tenant cascade and the console list. membership_id first: the cascade
-- from a seat and the trigger. expires_at alone: the sweep (rule 20).
CREATE INDEX IF NOT EXISTS idx_join_request_tenant ON statefs_join_request(tenant_id, expires_at);
CREATE INDEX IF NOT EXISTS idx_join_request_membership ON statefs_join_request(membership_id);
CREATE INDEX IF NOT EXISTS idx_join_request_expires ON statefs_join_request(expires_at);

-- The closed list of powers: one named constraint on each table, in a DO block.
-- To add a power, a later migration drops and adds the same name with the longer list.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_tenant_policy_power_values'
           AND conrelid = 'statefs_tenant_policy'::regclass
    ) THEN
        ALTER TABLE statefs_tenant_policy ADD CONSTRAINT statefs_tenant_policy_power_values
            CHECK (power IN ('create_private', 'create_public', 'delete',
                             'change_visibility', 'set_allowed_kinds', 'set_grant_kinds',
                             'share', 'self_join'));
    END IF;
END $$;
-- (the same block for statefs_seat_policy, name statefs_seat_policy_power_values;
--  and one for statefs_join_request.access IN ('read', 'write'),
--  name statefs_join_request_access_values)

-- A seat that is retired loses its seat values. Retire is an UPDATE of retired_at, not a
-- delete, so the foreign keys never fire. This is the first trigger in schema.sql.
-- STEP 1 creates the function below, which touches only statefs_seat_policy: the join
-- request table and the grant `origin` column do not exist yet, and a plpgsql function that
-- names a missing table fails at run time, on every retire.
CREATE OR REPLACE FUNCTION statefs_seat_policy_on_retire() RETURNS trigger AS $$
BEGIN
    DELETE FROM statefs_seat_policy WHERE membership_id = NEW.id;
    RETURN NEW;
END $$ LANGUAGE plpgsql;
-- STEP 5 runs CREATE OR REPLACE FUNCTION again, in the same migration that creates
-- statefs_join_request and statefs_grant.origin, with the full body. The trigger keeps its
-- name and is not recreated:
--   DELETE FROM statefs_seat_policy WHERE membership_id = NEW.id;
--   DELETE FROM statefs_join_request WHERE membership_id = NEW.id;
--   DELETE FROM statefs_grant        WHERE membership_id = NEW.id AND origin = 'join';
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_trigger
         WHERE tgname = 'statefs_membership_retire_policy'
           AND tgrelid = 'statefs_membership'::regclass
    ) THEN
        CREATE TRIGGER statefs_membership_retire_policy
            AFTER UPDATE OF retired_at ON statefs_membership
            FOR EACH ROW WHEN (OLD.retired_at IS NULL AND NEW.retired_at IS NOT NULL)
            EXECUTE FUNCTION statefs_seat_policy_on_retire();
    END IF;
END $$;
```

- **Defaults.** No row means the built-in default. A directory with the schema changes and no rows behaves as now (I-4). `visibility` has default `private`, `join_mode` has default `open` and `join_access` has default `write`. Each pin that exists is `private`, so nobody can self-join it. A namespace that is made `public` starts with join mode `open` and join access `write`. There is no organization default for these two settings in v1: the owner or an administrator changes them per namespace.
- **Storing the same value as the default.** An administrator can store `delete = allowed`. The row stays if a later version changes the default. This is intended: an explicit value is a decision.
- **Tenant wall in the database.** The composite foreign key keeps a seat value, and a join request, inside the tenant of the seat. The route takes the tenant from the token (or from `?tenant=` for the operator). The composite key needs the unique constraint on `(id, tenant_id)` of `statefs_membership`: the sketch adds it (it holds for any data, because `id` is the primary key).
- **Cascade and retire.** Removing a seat deletes its seat values and its join requests (`RemoveMembership`, `cluster/pkg/postgres/identity.go:673`, by the foreign keys). Removing a tenant deletes the rows of the three tables. Retiring a seat does not delete the membership row, so the foreign keys do not fire. The seat keeps `retired_at` and a later re-seat clears `retired_at` on the same row (`postgres/accounts.go:667`, `postgres/jwtclaims.go:205`). Without a rule, the old values would come back with the seat, and nobody would know. The trigger above deletes, at the moment of retire and whichever path retires: the seat values; from step 5, also the pending join requests and the grants of the seat with `origin = 'join'`. A join row is access that the seat took by itself, so it ends with the seat. A direct grant stays, as today. The paths that exist now are five: leave (`LeaveAccountTenant`, `postgres/accounts.go:365`), retire of the seats of a sponsor (`postgres/sponsors.go:222`), retire of the seats of a lapsed invitation (`postgres/invitations.go:486`), loss of a claim mapping (`postgres/jwtclaims.go:238`) and the retire of one named seat, `RetireMembership` (`postgres/applications.go:143`, called by `revokeApplication`, `api/identity.go:1639`). A trigger covers all five and every path that a later change adds. The oracle `TestRetirePathsAreKnown` (§9) greps `cluster/pkg/postgres` for each statement that sets `retired_at` to a value, and fails on a path that the list does not name. It is the first trigger in `schema.sql`.
- **`visibility`, `join_mode` and `join_access` written by the claim.** `ClaimNamespace` (`postgres/identity.go:1409`) takes the three values and writes them with tenant, owner and creator in the one statement. The claim is the only writer at birth. A later change goes through the new route (§6.3). The three values are never written through the scope. A pin that an operator makes with no owner is `private`. A namespace that an application makes is `private` (Q11).
- **`origin` of a grant.** `UpsertGrant` (`postgres/identity.go:1010-1030`) and `UpsertGrantKinds` (`postgres/allowedkinds.go:96-112`) set `origin = 'direct'` on conflict. A deliberate grant by an owner or an administrator on a self-join row turns it into a direct grant: it then wins whole over team grants as any direct grant does (§6.3 rule 18). Only the join insert writes `'join'`. The name is `origin` on the column and on the Grant JSON. RFC-0039 uses `source` on the Grant JSON for `direct` or a team name. The two never share a field name. `created_by` is not used to find a self-join. `UpsertGrant` keeps `created_by` on conflict (`postgres/identity.go:1021-1025`). An administrator can grant to its own seat, so `created_by` equal to the seat does not prove a join. `ListGrants` does not return it (`postgres/identity.go:1092-1098`). The tenant move re-insert (`insertGrantRow`, `namespacemove.go:802`) writes no `origin` today, so a reversal would bring a join row back as a direct row. §6.5 M1 closes this.
- **`self_minted` of a key.** A key is self-minted when the minting seat is the target seat and the seat kind is `person`. Every path that creates a credential for the own seat sets the mark. There are four, and the oracle `TestSelfMintedMarkOnEveryOwnSeatPath` walks them (§9):
  1. *The ordinary own-seat mint.* `selfOrAdmin` (`api/identity.go:763`, called at `:2015`) answers the membership that a caller may manage: its own, or any for an administrator. The mint then calls `AddAuthenticator` (`api/identity.go:2061`; interface `:77`; `postgres/identity.go:792`). When `m.ID == a.MembershipID` and the kind is `person`, it passes `selfMinted = true`. This is the main path: a person who has a password or id_token session mints a key for itself and gives it to a program. `AddAuthenticator` gets one more parameter.
  2. *The sponsored door of RFC-0034.* `credentialMintSponsor` (`api/sponsors.go:297`) then `mintSponsoredCredential` (`:355`) and `AddSponsoredAuthenticator` (`:367`, `postgres/sponsors.go:376`). It mints for the own seat only (`refuseSponsoredCredentialTarget`, `api/identity.go:2034`). It sets the mark.
  3. *The enrollment token for the own seat.* `createEnrollmentToken` (`api/identity.go:2505-2512`) marks the token row when the minting seat is the target seat and a person. The redemption (`api/identity.go:2658`, `AddAuthenticator` with a public key) copies the mark onto the authenticator.
  4. *The token-to-token exchange.* The exchange that builds the acting token (`api/identity.go:3384`) reads the mark from the authenticator row that the credential presented. It never reads it from an incoming token, so a token minted from a marked key stays marked. The `act_as` token (`:3611`) is built from the target seat and carries no mark. It carries an `Actor` instead, and rule 21 reads that.

  The exchange copies the mark into the acting token (`auth.Identity.SelfMinted`, next to `SponsoredCredential`, `cluster/pkg/auth/identity.go:106-110`). A key that an administrator mints for another seat is not marked. A password or id_token sign-in session creates no key and has no mark (§8 Security 25). {unverified: whether any other statement inserts into `statefs_authenticator` or `statefs_enrollment_token`; the oracle `TestEveryCredentialInsertSetsTheMark` greps for them and fails on one that the list does not name.}
- **Moving a namespace to another tenant.** `public` means "joinable by the organization that owns it". After a move it would mean another organization's seats. Thus the move sets `public` to `private`, and `join_mode` and `join_access` to their defaults, in the same transaction, next to the grant deletion (`cluster/pkg/postgres/namespacemove.go:717`). It also deletes the pending join requests of the namespace. The audit row keeps `visibility_before`, `join_mode_before` and `join_access_before`, and the reversal restores them (`namespacemove.go:1074`) before it re-inserts the grants of `grants_before`. The audit JSON of a grant (`grantRowsFor`, `GrantRow`) also keeps `origin`, and `insertGrantRow` (`namespacemove.go:802`) writes it back. A row of an audit written before this RFC has no `origin` and comes back as `direct`. The forward move maps the grants of the seats to the new tenant as `direct`: a self-join is a rule of the old organization. Join requests are not restored: they expire anyway. A move between node groups keeps the settings (RFC-0036; same tenant).
- **Migration.** `ADD COLUMN IF NOT EXISTS`, `CREATE TABLE IF NOT EXISTS` and `DO $$` blocks for each named constraint and the trigger, as the retention column does (`schema.sql:938-946`). No data change. Step 5 also runs `CREATE OR REPLACE FUNCTION` on the trigger function (the trigger keeps its name).
- **Rollback.** A directory without this RFC ignores the tables, the trigger and the columns. Creation and delete then work as today: all allowed. A `public` namespace is treated as `private`: it is no longer listed to seats without a grant, nobody can self-join, and the pending requests wait unseen. Grants that a self-join wrote stay, as ordinary grants (the old code ignores `origin`). A refused power becomes allowed after a rollback, because the old code does not read the policy. A self-minted key is no longer marked. §8 states this as an operational fact.

### 6.3 Ports and contracts (normative)

**The resolver.** `MayUse(ctx, seat, power) (allowed bool, source string, err error)`. Input: the acting seat (`MembershipID`, `TenantID`, `IsAdmin`, `Caps`, `Kind`, `SelfMinted`) and a power. The approval route has no token of the asking seat: it builds the input from the stored facts of the request (rule 20). Output: the answer and its source (`operator`, `admin`, `seat`, `organization`, `agent-gate`, `default`). It reads the tenant rows and the seat rows in one query.

1. **Operator and administrator pass.** The operator MUST be allowed, for every power. The operator is every caller with no seat: no claims, the cluster credential, and a break-glass bearer (`IdentityFromClaims` answers `ok=false`). An administrator MUST be allowed too: an admin seat whose token holds `manage`, or an admin seat with a token that has no caps list. The resolver MUST NOT read the tables for them. The policy never limits them. A break-glass bearer that names `?tenant=` makes a tenant-wide pin (`stampOwnership`). This is the same as the operator, so the sentence "only the operator can" in §1 means "only a caller with no seat".
2. **The caller asks only after the old checks.** The route MUST pass the existing wall, capability and ownership checks first. A policy value of `allowed` removes only the role refusal of that power. It never removes the tenant wall, the capability (`write`, `own`, `read`), the ownership test, the trash checks, or the check that a grant is at most what the credential holds.
3. **The subject is the acting seat.** For a sponsor acting as the owner of its sponsored seat, the subject is the sponsor. The sponsor's seat values and the organization value apply. The values of the sponsored seat do not. For `act_as`, the subject is the seat that the token names. The application is not asked and does not change the answer (D-A12). A seat narrowed to a token without `manage` is a non-administrator. A token with no caps list (a pre-capability token) has the subject `MembershipID`. It is an administrator if `IsAdmin`. Otherwise it is a non-administrator, and the basis is `owner`: this holds both when the seat is the owner and when the pin has no owner (`namespaces.go:299-303`), so the policy applies there too. Agents and people follow the same organization values for create, delete, visibility and share.
4. **A seat value wins whole.** If a seat value exists for the power, it is the answer, whether it gives more or less than the organization value. The organization value is not read.
5. **Else the organization value.** If an organization row exists for the power, it is the answer.
6. **The agent gate.** For `set_allowed_kinds`, `set_grant_kinds` and `self_join`, if the seat kind is not `person` (a `service` counts), or if the acting token carries the self-minted mark, and no seat value exists, the answer is *refused*, whatever the organization value is. The source is `agent-gate`. Thus the organization value for these three powers applies to the person seats that act with their own session or a key that an administrator minted. For any other seat or key, an administrator MUST write a seat value to turn the power on. A seat value for a person seat admits all its keys, marked or not: the gate cannot tell them apart once the value exists. **Basis owner only.** The two kinds powers apply on the basis `owner` only, never through sponsorship: a sponsor of an agent cannot set kinds on its agent's namespace, or grant them, as owner (rule 12). **The limit of this gate:** it reads the kind of the seat and the mark of the key. It does not test what runs. A program that runs on a key that an administrator minted for a `person` seat is a `person` for the gate. This RFC accepts that: it is a person's seat, with an administrator's act in the log. **A second limit (Q36):** the mark covers a key that a person mints for its own seat. It does not cover a password sign-in. A person who gives an agent its own password gives it a session with no mark, and the gate sees a `person`. The directory cannot tell a person from a program that holds the person's password (§8 Security 25).
7. **Else the built-in default** of §6.2.
8. **A read error refuses.** If the query fails, the resolver returns an error. The route MUST answer 500 and MUST NOT proceed. The existing pattern is `ticketKinds` ("a ticket with no list allows everything", `allowedkinds.go:191`).
9. **Create asks before placement.** `handleNamespaceCreate` MUST run these steps in this order: the reuse check (`reuseExistingNamespace`), the name wall, the chosen-ID wall, a **display-name check**, the policy, then `router.Resolve`. The display-name check is a new read: is the display name taken in the tenant (`uq_pin_tenant_display_name`, `schema.sql:364`)? If so, the route answers the same 409 that `labelNamespace` gives today, and the policy is not asked. Reason: parley creates by display name and sends no ID, so `reuseExistingNamespace` never answers for it (`namespaces.go:618-623`). Today a duplicate name is found only at `labelNamespace` (`namespaces.go:551`), after the pin and the claim. With `create_private` refused, parley would get 403 and not 409. `Open` returns that error (parley `statefs.go:103`) and does not look for the existing namespace. Then a re-open or a resume fails (parley `push.go:334-337`). The power is `create_<visibility>` for the visibility of the request. For `public` the route asks `create_public` first and then `share` (Q37): both MUST allow, and a refusal names the power that refused. Neither is asked for a create that makes no namespace. If the request has no `visibility`, the visibility is `private` (today's behavior). A `visibility` that is not `private` or `public` is 400. `visibility: public` before delivery step 5 is 400, code `visibility_unavailable`: the directory never makes a namespace of another visibility than the one asked. `join_mode` or `join_access` with `visibility: private` is 400. The answer carries the `visibility` that the directory set. A create that answers "existing" by a chosen ID never asks: it makes no namespace. **The race on the display name.** Two creates with one name at once both pass the new check. Today the loser stops at `labelNamespace` with a 409 and leaves a claimed, scoped, unnamed namespace (`namespaces.go:551-554`). An owner whose `delete` is refused cannot remove it. A separate fix PR (§10 step 0a) makes that path unpin, as `unpinAfterFailedCreate` does for a failed claim (`appnamespaces.go:273`). It lands before this RFC's build. With it, the race leaves nothing behind.
10. **Delete and restore share one power.** `mayDeleteNamespace` MUST ask for `delete` when the basis is `owner` or `sponsor`. It MUST NOT ask when the basis is `operator` or `admin`. The same call covers restore (`trash.go:325`). When `delete` is refused, only an administrator or the operator deletes, trashes or restores. Purge now and the sweep MUST NOT ask.
11. **Visibility change.** The route sets `private` or `public`, and for `public` the `join_mode` and the `join_access`. Which powers it asks (Q2, Q37):
    - A change **to `public`**, and a change of `join_mode` or `join_access` on a namespace that is `public`, needs `change_visibility`, `create_public` and `share`. A route that makes a namespace more open MUST NOT be cheaper than a create of a public namespace. Without this, the owner makes a `private` namespace and then makes it `public`, or turns an `approval` namespace to `open`.
    - A change **to `private`** needs `change_visibility` only. It does not ask `create_private`. Closing a namespace widens nothing, so an organization that refuses `create_private` can still let an owner close a public namespace. (A change from `private` to `private` is a no-op: 200, nothing written.)
    - A change to `private` is not refused for existing grants: grants are allowed on a `private` namespace. It deletes the pending join requests of the namespace in the same transaction.
    - A seat that sets `join_access` (on a create or a change) MUST hold the capability of that access in its own token when the basis is `owner` or `sponsor`: "an owner grants at most what its credential holds" (`handleGrants`, `identity.go:2774`). Else 403, the text `this credential lacks the write capability it would grant`.
    - A change of `join_mode` from `approval` to `open` leaves the pending requests as they are. They are not approved by the change. The owner or an administrator still approves or denies each one, and each expires on its own date. New asks write a grant at once.
    The check and the update MUST run in one transaction that holds the pin `FOR UPDATE` (§6.4). A change to `public` before step 5 is 400 `visibility_unavailable`. A change away from `public` ends new joins at once. The self-join rows stay as grants (rule 19).
12. **Kinds powers on an owned namespace.** `kindRulesPlane` and `mayGrantKinds` MUST first run the existing administrator check. If it passes, they proceed as today. If it fails, they MUST ask the resolver for `set_allowed_kinds` or `set_grant_kinds` and MUST also run a new check, **`ownsAsOwner`** (the strict owner basis): the pin exists, its tenant is the tenant of the caller, its owner is the caller's seat, and the token holds `own` (a pre-capability token: the seat alone). `ownsAsOwner` is not `ownsNamespace` (`identity.go:2882-2897`). `ownsNamespace` also admits the sponsor of the owner (`identity.go:2894`), and on a refusal it writes its own 404 and 403 texts. `ownsAsOwner` writes nothing: it answers true or false from `NamespaceOwner`. Every false answer (a sponsor, a grantee, an application, a pin of another tenant, an ownerless pin, a pin that is not found) becomes the one existing answer `kindsAdminOnly`, 403, in `kindRulesPlane` and in `handleGrants` alike. It never answers 404 or the text of `ownsNamespace`. The order of answers MUST stay as today (I-4). In `handleGrants` the kinds check stays first (`identity.go:2769`), and a non-administrator who sends `kinds` and does not own the namespace gets the 403 `kindsAdminOnly`, as now. In `kindRulesPlane` the 404 of `kindRulesAdmin` stays for administrators. A grantee, a sponsor, an application and a non-owner stay refused with the existing text. **No rule limits what an owner with `set_allowed_kinds` puts in the rules, and no rule stops a grant of kinds to the own seat.** The owner can `PUT` `{everyone: [post.decision], by_grant: []}` or `DELETE` the rules, and then `ticketKinds` gives no limit (`allowedkinds.go:192-202`). §5 and §8 Security 4 state the risk: an owner removes or widens rules that an administrator set. The control is who holds the power (rule 6), and the event log records each change.
13. **Share.** `handleGrants` POST and DELETE, on the owner path (`!admin`), MUST ask for `share`. An owner who approves a join request asks for `share` too (rule 20). The grant of `kinds` is a second, separate question (rule 12). An administrator path does not ask. An administrator can refuse `share` for the organization or for one seat. The same power is asked when a seat makes or changes a namespace to `public` (rules 9 and 11, Q37).
14. **Who sets `public` and the join settings.** A namespace becomes `public` only through a create with `visibility: public` (power `create_public`) or through the visibility route (rule 11). The route that sets it MAY also set `join_mode` and `join_access`. The owner, the sponsor of the owner (basis `sponsor`, as for `delete`), an administrator with `manage` and the operator can use it, as rule 11 says. A grantee cannot: it gets the existing refusal of `bearerOwnsNamespace`, `namespace is owned by another member`, 403.
15. **The join route.** `POST /api/v1/cluster/namespaces/{ns}/join` MUST run the same preamble as `handleTicket` (`identity.go:3979-4019`): an acting token (401 if none); the sponsor check of a sponsored agent (`refuseInactiveSponsor`, `:3993`); the sponsored credential checks (`refuseSponsoredCredential` `:3999`, `refuseEndedCredential` `:4005`); and `refuseClusterSeatAsNamespaceTenant` (`:4019`). The order of the route is fixed, and each step has its status:
    1. *A seat is needed.* A caller with no seat (the operator, a break-glass bearer) gets 403 `this route needs a seat`. An application's own credential is refused because the three new route families are NOT added to `clusterSeatRoutes` (`identity.go:370`: a route that is not in that closed list is refused).
    2. *The namespace.* The pin must exist, be in the tenant of the caller, be `public` and not be trashed. Else 404 "namespace not pinned", for each of the four cases alike. **A pin in another tenant answers 404, not the 403 that `handleTicket` gives ("namespace not in your tenant", `identity.go:4104`).** A 403 tells a caller that the name exists in another tenant. Any case that is not `public`, and a trashed one (a trashed namespace is visible only to its owner, sponsor and administrators, V1), answers the same 404, so a seat learns nothing about a `private` or a deleted namespace.
    3. *A transfer.* `refuseIfTransferring`: 409 `transfer_running`. A cordon does not block a join: a cordon freezes data writes, and a join writes a grant, not data.
    4. *The access table* of rule 16. If it says "no row", the route answers 200 and stops. If it says direct `none`, the route answers 409 `join_blocked`.
    5. *The capability.* The token holds the capability of the access that the join would take (`read` for `read`, `write` for `write`): else 403 `this credential lacks the write capability it would take`. This step comes after the table, so a seat that already has access is never refused for its token.
    6. *The policy.* Only now does the route ask the resolver for `self_join` (rules 1, 4, 5, 6, 7). The policy is asked last, and only when the table says "row" or "request": a refused power then costs a caller that has access nothing, and a caller that has none learns only that the policy refuses it. Order: pin, state, table, capability, policy, write. The diagram of §6.1 shows the same order.
    7. *The write* of rule 17.
    Every read that the route makes MUST turn a read error into 500: the pin, the owner, the sponsor, the grant and the team grant. The sponsor read uses `sponsorAccess` after the separate fix of §10 step 0b: it returns its read error, and every caller answers 500. Before that fix `sponsorAccess` (`invitations.go:672-687`) swallows its read error and answers "no access", which would lead the join to a write.
16. **A join never lowers access and never writes over a direct grant.** The route reads the access that the seat already has, in the order owner, administrator, sponsor of the owner, ownerless pin, direct grant, team grant. Then it acts by this table. "Row" means one row in `statefs_grant` with `origin = 'join'` and `kinds = []`. In join mode `approval`, "row" reads "request" (rule 17). "No row" means the route writes nothing and answers 200 with `joined: false` and the access that exists.

    | Access that the seat has before the join | `join_access` read | `join_access` write |
    |---|---|---|
    | owner | no row; access `own` | no row; access `own` |
    | administrator with `manage` (or `IsAdmin` on a token with no caps) | no row; access of the administrator | no row; the same |
    | ownerless pin (operator-made: tenant-wide read and write) | no row; read and write | no row; read and write |
    | sponsor of the owner with `own` | no row; access `own` | no row; access `own` |
    | sponsor of the owner with `read` | no row; access `read` | row `write`; access `write`. The sponsor access stays as it is: it is not a grant |
    | direct grant `write` | no row; `write` | no row; `write` |
    | direct grant `read` | no row; `read` | no row; `read`. The route does not raise a direct grant. An owner or an administrator raises it, as today |
    | direct grant `none` (RFC-0039; this row exists only after RFC-0039 lands) | refused: 409 `join_blocked`, no row | refused: 409 `join_blocked`, no row |
    | team grant `write` (RFC-0039), no direct row | no row; the team access | no row; the team access |
    | team grant `read`, no direct row | no row; `read` | row `write`; access `write`. A team `read` has no kinds, so nothing is lost |
    | no access | row `read`; `joined: true`; access `read` | row `write`; `joined: true`; access `write` |

    The seat that has a direct `none` is told 409 `join_blocked` (one status for this code on every route: the seat is in a state that blocks the act): the namespace is `public`, so the seat may already see it, and a silent "no row" would leave the caller with no reason. This is the only grant-based way to keep one seat out of a `public` namespace: a direct `none` on that namespace blocks that seat's join, and there is no separate deny list. It exists only after RFC-0039 lands (§10 step 5). Before that, an administrator keeps a seat out by a seat value `self_join` refused (rule 4), and it does not remove a join row that already exists: an administrator or the owner deletes that row. The rule behind the table: a join writes at most one new row; it writes it only when the seat has no direct row and the new access is higher than every access that it has; it never changes a row that exists. The answer is always `{namespace, access, joined}` for a row, or `{namespace, requested, expires_at}` for a request.
17. **What a join writes.** With join mode `open`: one row in `statefs_grant`: `membership_id` = the caller's seat, `namespace`, `access` = the join access, `kinds` = `[]`, `created_by` = the caller's own identity, `origin` = `'join'`. The write MUST be one statement: `INSERT … SELECT … FROM grantPin … WHERE p.visibility = 'public' ON CONFLICT DO NOTHING RETURNING …`. It is not a plain `INSERT`: the plain insert drops the pin share lock of `grantPin`, so a tenant move or a change of visibility could run between the check and the write (`postgres/identity.go:1034-1044`). The `grantPin` share lock and the `public` test then hold in the statement. `ON CONFLICT DO NOTHING`, not the upsert of `handleGrants`, so that two joins, or a join and an owner's grant that race, never overwrite each other. **When the statement writes 0 rows** the route does not guess: it re-reads the pin and the grant. If the pin is gone, is not `public` any more or is trashed, it answers 404 "namespace not pinned". Else a row exists (a race): it answers 200 `{namespace, access, joined: false}` with the access that it just read. With join mode `approval`: the route writes no grant. It upserts one join request (namespace, seat, `access` = the join access, `kind` and `self_minted` of the asking seat and token, `created_at`, `expires_at`) and answers 202 `{namespace, requested: true, expires_at}`. A second ask while a request is pending refreshes `expires_at` and keeps one row. The upsert has the same `grantPin` form (`INSERT … SELECT … FROM grantPin WHERE visibility = 'public'`) and the same 0-row answer. A self-join is a row with `origin = 'join'`. `created_by` is not the mark (§6.2). The grants list shows `origin`. The owner and an administrator can delete it with the existing `DELETE /api/v1/tenant/grants` (the `share` power for an owner). The seat can delete it with the leave route (rule 19). A join gives no `kinds`, so it never gives a by-grant kind.
18. **Teams (RFC-0039): a join row is a floor.** RFC-0039 §6.3 rule 3 says a direct grant replaces the grants of a seat's teams, whole. A join row is a plain row of `statefs_grant`, so RFC-0039's resolver would read it as a direct row. Take a seat that joined `public` with `read`, and later a team that gives it `write` with kinds. The direct row would win, and the seat would get less than its team gives. This RFC closes it by a rule that RFC-0039's resolver MUST adopt when it lands: *a row with `origin = 'join'` is a floor, not a replacement*. The effective grant of a seat is: the direct row with `origin = 'direct'`, if one exists (whole, as RFC-0039 says: only a direct grant that the owner or an administrator set wins whole); else the team result `T`, if the seat has teams, raised to the join row `J` only when `J` gives more than `T` (then `J`, with no kinds); else `J`; else none. The rule leaves a direct `none` as it is: it blocks the join (rule 16), so no join row exists beside it. A deliberate grant by an owner or an administrator sets `origin = 'direct'` (§6.2). Then it replaces the teams as in RFC-0039. This RFC adds no code to RFC-0039, and RFC-0039 is a draft that may change. **Reconciling RFC-0039 rule 8** (as the review reads it: only an administrator makes or deletes a direct row for a seat that holds a team grant). That rule is about rows with `origin = 'direct'`. It does not apply to the join rows of this RFC: (a) a join row beside a team grant is allowed, because it is a floor and not a direct row (rule 16 writes it only when it gives more than the team); (b) the leave route deletes the own join row even when a team grant exists, and touches no direct row (rule 19); (c) the owner's `DELETE` of a join row (J3) is allowed, because it removes a floor, not a direct row; (d) an owner's `POST` over a join row turns it into a direct row, so RFC-0039 rule 8 applies to it: where a team grant exists, only an administrator may do it, and for an owner the join row stays and the call answers RFC-0039's refusal. {unverified: RFC-0039 is on another branch; its rule 8 and its resolver are read from the review of this RFC, not from its text.} {unverified: RFC-0039 is a draft; its resolver may change.}
19. **Leaving.** A seat leaves a namespace by itself with `DELETE /api/v1/cluster/namespaces/{ns}/join` (v1). The route runs the same preamble as the join route (rule 15 steps 1 and 3, and the tenant wall: a pin of another tenant or a missing pin answers 404). It does NOT test `public`, trash, cordon or the policy: a seat can always drop its own join row, also on a namespace that became `private` (rule 11) and on a trashed one. It deletes only the caller's own grant with `origin = 'join'` on that namespace, and the caller's own pending request. It answers 200 `{left: true}` when it deleted a row or a request. When it finds neither (the seat has only a direct grant, or nothing), it touches nothing and answers 200 `{left: false}`. A grant with `origin = 'direct'` is not touched. The directory does not ban a seat from a `public` namespace: after a leave, or after an administrator revokes a grant, the seat can join again. To end it for one seat, set a direct `none` for it (rule 16, after RFC-0039) or a seat value `self_join` refused. To end it for all, an owner or an administrator sets the namespace `private`: new joins end, the pending requests go, and the join rows stay as grants that the owner or an administrator can delete.
20. **The approval flow.** A join request is one row of `statefs_join_request`. It expires 7 days after it was made or refreshed (`expires_at`; Q33). The lifetime is a constant in v1. Readers MUST ignore a row whose `expires_at` has passed, and a new ask replaces it. **A sweep deletes the expired rows** (`DELETE FROM statefs_join_request WHERE expires_at < now()`, on `idx_join_request_expires`). It is a loop in `cluster/cmd/statefs-node-cluster/main.go` in the shape of `trashPurgeLoop` (`main.go:380`): the ticker `cfg.SweepInterval`, and only the sweeper-lock holder runs it (`lead`). It is J7. A reader that ignores an expired row stays correct if the sweep is late.

    *Who decides.* Three callers, and no one else: (1) the operator; (2) an administrator with `manage` (basis `admin`; a token with no caps list and `IsAdmin` counts, rule 1); (3) the owner on the **strict owner basis** (`ownsAsOwner`, rule 12): the pin has an owner, the owner is the caller's seat, and the token holds `own`. J6 does NOT use `bearerOwnsNamespace`: that function also passes the sponsor of the owner (`namespaces.go:316`), and a token with no caps list on an ownerless pin (`namespaces.go:299-303`), and it writes 403 texts. The sponsor of the owner does not decide (Q32). An application's own credential does not (it is not in `clusterSeatRoutes`). A grantee does not. **Every refusal of this kind is 404**, with no text that names the namespace: a request that does not exist, that expired, that is in another tenant, or that the caller may not decide. The caller learns nothing. For the list route a caller that may decide nothing gets an empty list, 200.

    *What the owner must hold, after the strict basis is shown.* The owner basis alone proves ownership, so these two refusals are 403 and tell nothing new: (a) `share` is allowed for the owner (Q31): the policy asks `share` for the basis `owner`, and a refusal is 403 `owner_power_refused`, power `share`. An administrator and the operator are never asked. (b) The owner's token holds the capability of the access that the request would give (`own` holds both, `write` holds `read`): "an owner grants at most what its credential holds" (`handleGrants`, `identity.go:2774`). Else 403 `this credential lacks the write capability it would grant`.

    *Where it shows and how.* The home console shows the requests of a namespace to its owner and to administrators, in the namespace view, and administrators also see a list of every pending request of the organization. The API lists them: `GET /api/v1/tenant/join-requests` (an administrator or the operator: every pending request of the tenant; an owner on the strict basis: the requests on its own namespaces; `?namespace=` narrows). Approve: `POST /api/v1/tenant/join-requests/{id}/approve`. Deny: `POST /api/v1/tenant/join-requests/{id}/deny`.

    ***Approve MUST re-run the checks of the join*** (rules 15 and 16) at the time of the approval, with the facts stored in the request, because the asking seat has no token in this call: the pin is still `public` and live and not in a transfer; the seat is still live (a retired seat has no request: the trigger deleted it); the access table still says "row" and has no direct `none`. The policy is asked again for `self_join`, as the subject that the request describes: the `kind` and `self_minted` of the request, `TenantID` and `MembershipID` of its seat, `IsAdmin` false, and the seat values of the seat read now. The seat kind is read now, too, and a kind that is not `person` in either place counts as not a person. So a seat value that an administrator removed since the ask, a key that was self-minted, or a seat that became an agent, each ends the approval (rule 6). The capability that the asking token held is not re-tested: the grant is for the seat, and the token that asked is gone. The access that it writes is the access of the request, at most the current `join_access` of the namespace. It writes the same row as an open join: `origin = 'join'`, `kinds = []`, by the same single statement (rule 17), and deletes the request in the same transaction. Results: the table now says "no row": delete the request, 200 `{joined: false}`. A direct `none` exists, or the policy refuses the seat: delete the request, 409 `join_blocked`. The pin is no longer `public`, is trashed or is gone: a change to `private` already deleted the request, and a trashed pin is hidden, so the route answers 404. Deny deletes the request and writes nothing. An approval, a denial and a created request are events: `join-request` with the caller, the seat, the namespace and the outcome. A denial sets no ban: the seat can ask again. The operator and administrators are never asked about `share`.

21. **A policy write for a risky power refuses a self-minted key and an `act_as` token (Q35).** `PUT` and `DELETE` on `/api/v1/tenant/policy` and on `/api/v1/tenant/members/{name}/policy`, when `power` is `set_allowed_kinds`, `set_grant_kinds` or `self_join`, MUST refuse a caller whose acting token has the self-minted mark (`SelfMinted`) or an actor (`Actor` is not empty: a token from `act_as`). The answer is 403 `{error, code: "policy_write_refused", power}`, with the text "a value for this power cannot be set with a key that you minted for your own seat, or through an application that acts as you. Sign in to the console, or use a key that another administrator minted for you." The check runs after the administrator check (a non-administrator keeps the existing refusal) and before any write. It does not apply to the operator (no seat), to the other five powers, or to `GET`. *Why:* an administrator's key that the administrator minted for its own seat is a key that an agent can hold, and a token from `act_as` of an administrator holds `manage` (`identity.go:3581-3604`). Both pass the administrator test, and both could otherwise write a seat value that turns on a risky power for an agent seat. A key that another administrator minted for this administrator has no mark, and a console session has no mark, so both pass. The directory cannot tell what runs on them (rule 6, §8 Security 6 and 25). **Parked (§13):** an application that controls many tenants and acts as their administrators (`act_as`), when the calling OAuth client is bound to that application. For now it is refused here, and the refusal is documented in `PERMISSIONS.md` (D1) and in the CLI text.

**Routes.** All on the tenant plane. The directory takes the tenant from the token. The operator names `?tenant=<slug>`. An application's own credential (a key seated in `_cluster`) is refused on the policy routes, as for `kinds` (`PERMISSIONS.md:408`; `mayGrantKinds` tests `clusterSeated`, `allowedkinds.go:155-160`). A token from `act_as` is not an application credential: it is the named seat. With `admin: true` on an admin seat it holds `manage` (`identity.go:3581-3604`), and it passes the administrator check as that seat. This holds today for the kinds routes, and rule 3 and D-A12 say the same: the subject decides, the actor does not. The one exception is rule 21: a policy write for a risky power refuses a token that carries an actor.

| Route | Who | Purpose |
|---|---|---|
| `GET /api/v1/tenant/policy` | administrator with `manage`; the operator | the organization values, the seat values, the built-in defaults, each with who set it and when |
| `PUT /api/v1/tenant/policy` `{power, allowed}` | administrator with `manage`; the operator. For `set_allowed_kinds`, `set_grant_kinds` and `self_join` not a self-minted key and not an `act_as` token (rule 21) | set the organization value of one power |
| `DELETE /api/v1/tenant/policy?power=` | the same | remove the row: the power returns to its built-in default |
| `PUT /api/v1/tenant/members/{name}/policy` `{power, allowed}` | only an administrator with `manage`, or the operator. Never the seat itself (another administrator does it). Never the sponsor of the seat. For the three risky powers not a self-minted key and not an `act_as` token (rule 21). An unknown power, or a power of a later version, is 400. A `{name}` that is not a seat of the tenant of the token (or of `?tenant=`) is 404 | set the value of one power for one seat |
| `DELETE /api/v1/tenant/members/{name}/policy?power=` | the same | remove the seat value: the seat follows the organization again |
| `GET /api/v1/tenant/policy/effective` | each seat, for itself | the answer for each power and its source, and for a refused power the reason. For the console only: it disables buttons and says why. It is never the guard |
| `POST /api/v1/cluster/namespaces/{ns}/join` | each live seat of the tenant, for itself, when the policy allows `self_join` (rule 15). Never an application's own credential, never the operator | with join mode `open`: give the caller a grant on a `public` namespace. With `approval`: make a join request (rules 15 to 17) |
| `DELETE /api/v1/cluster/namespaces/{ns}/join` | each live seat, for itself | leave: delete the caller's own `origin = 'join'` grant and own pending request (rule 19) |
| `GET /api/v1/tenant/join-requests` | administrator with `manage`; the operator; an owner for its own namespaces | list the pending requests (rule 20) |
| `POST /api/v1/tenant/join-requests/{id}/approve`, `…/deny` | the owner of the namespace on the strict owner basis (rule 20), an administrator with `manage`, the operator. Never the sponsor | decide one request (rule 20). Any caller that may not decide, and any request that is missing, expired or in another tenant, gets 404. `?tenant=` names the tenant for the operator, and a request of another tenant is 404 |
| `POST /api/v1/cluster/namespaces/{ns}/visibility` `{visibility, join_mode?, join_access?}` | the owner or sponsor (rule 11), an administrator with `manage`, the operator | change the visibility and the join settings of one namespace. Refused on a trashed namespace and during a transfer (`refuseIfTrashed`, `refuseIfTransferring`) |

- `POST /api/v1/cluster/namespaces` also takes `visibility` (`private` by default, see rule 9; or `public`), `join_mode` (`open` by default, or `approval`) and `join_access` (`write` by default, or `read`). A value that is not one of these is 400. `join_mode` and `join_access` with a `visibility` other than `public` are 400. The directory does not read unknown fields on create (`namespaces.go:452-461`). So a client that sends `visibility` to a directory that predates it gets a `private` namespace and no error. The client MUST compare the `visibility` in the answer with the one it asked for (§8 Compatibility).
- A seat MUST NOT set a value on its own seat (the route answers 403, "ask another administrator"). An administrator is not limited by the policy, but an administrator who is later demoted would keep a value that it wrote for itself.
- The directory MUST log each change of a value, with the caller, the target seat, the power and the old and new value. The existing pattern is `RecordEvent("warn", "", "namespace-allowed-kinds", …)` (`allowedkinds.go:89`). The new event name is `tenant-policy`. The log MUST name the application when the token came from `act_as` (`callerName`, `allowedkinds.go:130`).
- A refusal by the policy MUST be HTTP 403 with the body `{"error": <text>, "code": "owner_power_refused", "power": <power>, "source": <source>}`. `source` is the answer of the resolver: `seat`, `organization`, `agent-gate` or `default` (the examples of §6.3 read it). `writeErrorCode` has no `power` or `source` field today (`invitations.go:74-76` writes `error` and `code`); the body is built with `writeJSON`. A state refusal is 409 with its own code: `join_blocked` (rules 16 and 20), always 409. A refused policy write is 403 `policy_write_refused` (rule 21). For `set_allowed_kinds` and `set_grant_kinds` refused by default or by the agent gate, the `error` text stays the existing `kindsAdminOnly` text, so a client that matches it still works, and the body still carries `code`, `power` and `source`. For the others the texts are below. Each text ends with "An administrator can change this." The console shows it beside the disabled action (§6.5 U2 to U4).
  - `create_public`: "your organization does not allow this seat to create a public namespace"
  - `create_private`: "your organization does not allow this seat to create a private namespace"
  - `delete`: "your organization does not allow this seat to delete a namespace"
  - `change_visibility`: "your organization does not allow this seat to change the visibility of a namespace"
  - `share`: "your organization does not allow this seat to share a namespace"
  - `self_join`: "your organization does not allow this seat to join a namespace by itself"
  - `self_join`, `source` `agent-gate` (a seat that is not a person, or a key that a person minted for its own seat): "this seat is not a person, or this key was minted by a person for its own seat: an administrator must set a value for this seat before it may join a namespace by itself"
  - `share`, asked for a `public` create or a change to `public` (Q37): "your organization does not allow this seat to share a namespace, and a public namespace is shared with the whole organization"
- A refusal by the policy is told only after ownership is established (rule 2). A caller that does not own the namespace gets the existing refusal. Thus the policy tells a non-owner nothing. The two 403 of the approval route (`share` and the capability, rule 20) come after the strict owner basis, so they tell only an owner.
- A general "request" flow for a refused action does not exist in v1. The refused action says to ask an administrator (§13).

**Worked examples.** Organization values: `create_private` allowed, `create_public` allowed, `delete` refused. Other powers at their built-in defaults. `ana` and `ben` are person seats. `bot` is an agent seat sponsored by `ana` with `sponsor_access: own`. `bot2` is an agent seat sponsored by `ben` with `sponsor_access: read`. `adm` is an administrator with `manage`. Namespace `orders` is `private` and owned by `ana`. Namespace `notes` is owned by `bot`. Namespace `scratch` is `public`, owned by `bot2`, join access `write`. Namespace `lounge` is `public`, owned by `ana`, join mode `open`, join access `write`, unless the example says otherwise.

| # | Caller | Action | Policy step | Result |
|---|---|---|---|---|
| 1 | `ana` | create a public channel | no seat value; org `create_public` allowed, then org `share` (default allowed) | allowed. Pin: owner `ana`, visibility `public`, join mode `open`, join access `write` |
| 2 | `ana` | create a channel with no `visibility` | org `create_private` allowed | allowed. Pin: visibility `private` (today's behavior). It can take grants |
| 3 | `ana` | delete `orders` (owner) | basis owner; no seat value; org `delete` refused | 403, code `owner_power_refused`, power `delete` |
| 4 | `ana` | trash it by the console | same route, same gate | 403, as 3 |
| 5 | `ana` | restore `orders` after an administrator trashed it | `mayDeleteNamespace`, basis owner, org `delete` refused | 403 |
| 6 | `adm` | delete `orders` | basis admin; policy not asked | allowed (trash) |
| 7 | `adm` | purge `orders` now | `mayPurgeNamespace`, not asked | allowed, as today |
| 8 | operator | any of the above | never asked | allowed |
| 9 | `ben`, has no seat value | delete `ben`'s own namespace | org `delete` refused | 403 |
| 10 | `ben`, seat value `delete` allowed (set by `adm`) | delete `ben`'s own namespace | seat value wins whole | allowed |
| 11 | `ana`, seat value `create_public` refused | create a public channel | seat value refused; org not read | 403 |
| 12 | `ana` | set the allowed kinds of `orders` | no seat value; org has no row; default refused | 403, text `kindsAdminOnly` (as today) |
| 13 | `adm` sets org `set_allowed_kinds` allowed. `ana` (own session) | set the allowed kinds of `orders` | person seat, no mark; org allowed | allowed (log names `ana`) |
| 14 | the same org value. `bot` | set the allowed kinds of `notes` | agent kind, no seat value: agent gate | 403, source `agent-gate` |
| 15 | `adm` writes seat value `set_allowed_kinds` allowed for `bot`. `bot` | set the allowed kinds of `notes` | seat value | allowed. The administrator accepted the risk of §8 |
| 16 | `ana` (sponsor, `own`) | delete `notes` (owned by `bot`) | basis sponsor; subject `ana`; org `delete` refused | 403. The values of `bot` are not read |
| 17 | `ana` (sponsor of `bot`), org `set_allowed_kinds` allowed | set the allowed kinds of `notes` | rule 12: basis owner only; `ana` does not own `notes` | 403, text `kindsAdminOnly` |
| 18 | `ana` on a key that she minted for her own seat, org `set_allowed_kinds` allowed, no seat value | set the allowed kinds of `orders` | self-minted mark: agent gate | 403, source `agent-gate` |
| 19 | `ana` (own session), org `set_allowed_kinds` allowed | remove the rules that `adm` set on `orders` (`DELETE`), or `PUT` `{everyone: [post.decision]}` | rule 12: owner, `own`, person, org allowed | allowed. The limit of the administrator ends. This is the accepted risk of §8 Security 4. Rule 12 has no check on it |
| 20 | `ana`, org `set_grant_kinds` allowed | grant `write` with kinds to `ben` on `orders` | owner, `own`, rule 12 | allowed |
| 21 | application `reports`, `act_as` `ana` | delete `orders` | token names `ana`; actor ignored | 403, as 3 |
| 22 | application `reports`, own route `DELETE /api/v1/tenant/namespaces/{ns}` | delete a namespace it made | not a seat; route not gated | allowed, as today (Q11) |
| 23 | `ana` | change `orders` from `private` to `public` | needs `change_visibility` (default refused) | 403 |
| 24 | `ana`, org `change_visibility` allowed, `create_public` refused | change `orders` to `public` | rule 11: also `create_public` | 403, power `create_public` |
| 25 | `ana` | create a namespace with the chosen ID `orders` again | `reuseExistingNamespace` answers existing | 200, existing. Policy not asked |
| 26 | `ben` | open a channel that `ana` made (`private`) and `ben` has no grant on | no policy step | as today: needs a grant |
| 27 | `ben`, has no access | join `lounge` | org `self_join` default allowed (person) | 200 `joined: true`, access `write`. Row: `ben`, `write`, `origin` `join` |
| 28 | `ben`, already has a direct `write` grant on `lounge` | join `lounge` | rule 16 | 200 `joined: false`, access `write`. No write, no lowering |
| 29 | `ben`, has a direct `read` grant on `lounge` | join `lounge` (join access `write`) | rule 16: a direct row is never raised | 200 `joined: false`, access `read` |
| 30 | `cy` is in team `reviewers`, which has `write` with kinds on `lounge`; join access `read` | join `lounge` | rule 16: access already above the join access | 200 `joined: false`. No direct row, so the team grant is not replaced |
| 31 | `bot` (agent seat), no seat value | join `lounge` | agent gate (rule 6) | 403, power `self_join`, source `agent-gate` |
| 32 | `adm` writes seat value `self_join` allowed for `bot`. `bot` | join `lounge` | seat value | 200 `joined: true`, access `write` |
| 33 | `ben` | join `orders` (`private`) | rule 15 | 404 "namespace not pinned" |
| 34 | `ben`, seat value `self_join` refused | join `lounge` | seat value refused | 403 |
| 35 | `ana` creates `lounge2` with `visibility: public`, `join_mode: approval` | create | `create_public` allowed | allowed. A join to it is a request |
| 36 | `ben`, has no access | join `lounge2` | rules 15 to 17: mode `approval` | 202 `{requested: true, expires_at}`. No grant row. One request row |
| 37 | `ana` | approve the request of `ben` | rule 20: owner; policy asks `share` (allowed); re-check | 200 `joined: true`, access `write`. Row `origin` `join`. Request deleted |
| 38 | `adm` | deny the request of `ben` | rule 20 | 200. Request deleted. No grant. `ben` can ask again |
| 39 | `ben` | approve its own request | not owner, not administrator | 404 |
| 40 | `ben`'s request is older than 7 days | `ana` approves | rule 20: expired rows are ignored | 404 |
| 41 | `ben` has a request on `lounge2`. `adm` then sets a direct `none` for `ben` (after RFC-0039). `ana` | approve | rule 20: re-check | 409 `join_blocked`. Request deleted |
| 42 | `ana`, seat value `share` refused | approve a request on `lounge2` | rule 13: owner asks `share` | 403. `adm` can still approve |
| 43 | `ben`, has a join row on `lounge` | leave `lounge` | rule 19 | 200 `{left: true}`. The row and any request are deleted |
| 44 | `ben`, has a direct row (an owner grant) on `lounge` | leave `lounge` | rule 19 | 200 `{left: false}`. Nothing changes |
| 45 | `ben`, direct grant `none` on `lounge` (after RFC-0039) | join `lounge` | rule 16 | 409 `join_blocked`. No row |
| 46 | `ben` (sponsor of `bot2` with `read`; `bot2` owns `scratch`, join access `write`), no direct grant | join `scratch` | rule 16: sponsor `read`, join access `write` | 200 `joined: true`, access `write`. Row `write`, `origin` `join`. The sponsor access does not change |
| 47 | `ana` owns `lounge` with join rows and one pending request | change `lounge` to `private` (org `change_visibility` allowed) | rule 11: `change_visibility` only | allowed. The join rows stay as grants. The request is deleted |
| 48 | `ana`, org `create_private` refused. `ana`'s agent re-opens a session record by its display name, which exists | create | rule 9: the display-name check answers first | 409, as today. The client finds the existing namespace. The policy is not asked |
| 49 | break-glass bearer with `?tenant=acme` | create a namespace | no seat: operator class (rule 1) | allowed. A tenant-wide pin: no owner, no creator, `private` |
| 50 | `bot` retired by its sponsor, then seated again. `adm` had written a seat value `set_allowed_kinds` allowed for `bot` before, and `bot` held a join row on `lounge` | `bot` sets the allowed kinds of `notes`; `bot` writes to `lounge` | the trigger deleted the value, the pending requests and the join row at retire; the agent gate applies | 403, source `agent-gate`; the ticket for `lounge` is refused (no grant) |
| 51 | `adm` | set a value on its own seat | rule: never the seat itself | 403, "ask another administrator" |
| 52 | `ana` (the sponsor of `bot`) | set a seat value for `bot` | only an administrator or the operator | 403 |
| 53 | org `create_public` allowed, `share` refused. `ana` | create a public channel | rule 9: `create_public` allows, then `share` refuses (Q37) | 403, power `share`. No pin |
| 54 | org `create_private` refused, `change_visibility` allowed. `ana` | change `lounge` (hers) to `private` | rule 11: a change to `private` needs only `change_visibility` | allowed |
| 55 | `adm` on a key that `adm` minted for its own seat (self-minted) | `PUT /api/v1/tenant/policy` `set_allowed_kinds` allowed | rule 21 | 403 `policy_write_refused`. Nothing written |
| 56 | `adm` on the same key | `PUT` the org value `delete` refused | rule 21 covers three powers only | allowed |
| 57 | application `reports`, `act_as` `adm` (`admin: true`) | `PUT /api/v1/tenant/members/bot/policy` `self_join` allowed | rule 21: the token carries an actor | 403 `policy_write_refused` |
| 58 | `ana` (sponsor of `bot`, with `own`); `bot` owns the public namespace `lounge3`, mode `approval`; `ben` has a request on it | approve the request | rule 20: the sponsor is not the strict owner | 404 |
| 59 | `ana` owns `lounge2` (mode `approval`); `ben` has a pending request. `ana` sets the mode to `open` | `ana` approves the request | rule 11: the change keeps the request pending | 200 `joined: true`. The request was not approved by the change |
| 60 | `adm` wrote seat value `self_join` allowed for `bot`; `bot` asked to join `lounge2`; `adm` then deletes that value. `ana` | approve | rule 20: the policy is asked again from the stored facts; the agent gate refuses | 409 `join_blocked`. Request deleted |
| 61 | `ana` approves with a token that holds `read` only, and the request asks `write` | approve | rule 20: cap of the request access | 403 `this credential lacks the write capability it would grant`. The request stays |
| 62 | `ben`, no access | join `lounge` after an administrator trashed it | rule 15 step 2 | 404 "namespace not pinned" |
| 63 | `ben` holds a join row on `lounge`; `ana` set `lounge` `private` | leave `lounge` | rule 19: leave does not test `public` | 200 `{left: true}` |
| 64 | `ben` holds a token with `read` only; `lounge` has join access `write`; `ben` has no access | join `lounge` | rule 15 step 5 | 403 `this credential lacks the write capability it would take` |

### 6.4 State and concurrency

- A policy change and a request are two transactions. The resolver reads the rows at the time of the request. The next request sees the change.
- No ticket carries the policy. A policy change does not need a ticket to end. This is different from a grant change (RFC-0035 "a change can take some minutes", `PERMISSIONS.md:600`). The ticket route does not read `visibility`: a join writes a grant, and the ticket route reads grants as before (`namespaceNeedsGrant` reads the owner and the creator, `identity.go:3966`).
- A create that passed the check just before an administrator turns the value off still lands. The window is the time between the check and the claim, inside one request. This is the same window as for a revoked grant. An administrator who needs to be sure lists the namespaces that the seat made (`FindByName` with `owner=`, `postgres/scopes.go`; `NamespacesCreatedBy`, `postgres/identity.go:1507`).
- A delete that passed the check is a trash entry. It is reversible by an administrator for the retention window. Thus the race has no permanent effect.
- The resolver and the claim are not in one transaction. This is acceptable: the claim is idempotent and the name is the lock.
- **A join and a change away from `public`.** The join statement holds the pin `FOR SHARE` and tests `visibility = 'public'` (rule 17). A change away from `public` takes the pin `FOR UPDATE`. It waits for the join, or the join waits and then finds no `public` pin and writes nothing. Either way the join row is a plain grant after, and rule 19 applies.
- **An approval and a change away from `public`.** The approval writes its row by the same statement (rule 20), so it holds the same lock and the same test. A change to `private` deletes the pending requests in its own transaction, under the pin lock. An approval that wins the lock first writes a row, and the change then leaves it as a grant. An approval that loses finds no `public` pin and writes nothing.
- **Two decisions on one request.** An approve and a deny, or two approves, race on the request row. The decision deletes the row (`DELETE … RETURNING`) in its transaction. The second finds no row and answers 404. The grant write is `ON CONFLICT DO NOTHING`, so a second path cannot overwrite it.
- **A request and an owner's grant.** An owner or an administrator grants the seat directly while the request is pending. The approval re-checks (rule 20), finds a direct row, writes nothing and deletes the request.

### 6.5 Change list (normative)

Each path that must call the resolver or read the new column. A new route or function that creates, deletes, restores or changes a namespace, that writes a grant, or that decides a join request, and is not in this list is a defect (I-6, I-12). An oracle walks the route table (§9).

**Gates: call the resolver.**

| # | Path | Callers and route | Change |
|---|---|---|---|
| G1 | `handleNamespaceCreate` (`cluster/pkg/api/namespaces.go:446`), insert the display-name check and the resolver call before `router.Resolve` (`:506`), after `reuseExistingNamespace` (`:488`), the name wall (`:495`) and the chosen-ID wall | `POST /api/v1/cluster/namespaces` (route `server.go:313`): home console, CLI, parley, Python client | rule 9: display-name check; ask `create_private` or `create_public` by the request's `visibility` (and `share` after `create_public`, Q37); read `visibility`, `join_mode` and `join_access` into the request struct (`:452-461`); pass them into `stampOwnership` (`:342`) and `ClaimNamespace` (`postgres/identity.go:1409`); echo `visibility` in the answer. Operator and a caller with no seat: not asked |
| G2 | `mayDeleteNamespace` (`namespaces.go:1253`) over `bearerOwnsNamespace` (`:246`) | `handleNamespaceDelete` (`:1228`, route `server.go:317`) | `bearerOwnsNamespace` returns the basis; ask `delete` when the basis is `owner` or `sponsor`. The same function is called by G3 |
| G3 | `handleNamespaceRestore` (`cluster/pkg/api/trash.go:314`, gate `:325`) | `POST …/{ns}/restore` (route `server.go:320`) | covered by G2. No second call |
| G4 | `handleGrants` POST and DELETE, owner path (`cluster/pkg/api/identity.go:2686`; DELETE check `:2724`; POST check `:2774`; `ownsNamespace` `:2882`) | `POST/DELETE /api/v1/tenant/grants` (routes `server.go:297-299`) | ask `share` when `!admin`. Administrator and operator: not asked |
| G5 | `mayGrantKinds` (`cluster/pkg/api/allowedkinds.go:155-160`), call at `identity.go:2769` | `POST /api/v1/tenant/grants` with `kinds` | admit the owner when `set_grant_kinds` is allowed and the new check `ownsAsOwner` is true (rule 12). `ownsAsOwner` is NOT `ownsNamespace` (`identity.go:2882-2897`, which admits the sponsor at `:2894` and writes its own 404 and 403 texts): it writes nothing, and every false answer is `kindsAdminOnly` 403. The call stays first, and its order of answers does not change. The cluster-seated application stays refused |
| G6 | `kindRulesPlane` (`allowedkinds.go:97`) and `kindRulesAdmin` (`:114-119`) | `handleAllowedKindsPut` (`:33`), `handleAllowedKindsDelete` (`:55`); routes `server.go:323-324` | after the administrator test fails, admit the owner of the pin by `ownsAsOwner` (rule 12; not the sponsor) when `set_allowed_kinds` is allowed; a non-owner keeps `kindsAdminOnly` 403. Keep the tenant wall on the pin (`:122-132`) and `refuseIfTrashed` |
| G7 | new `handleNamespaceVisibility` | `POST …/{ns}/visibility` | rule 11: a change to `public` or of the join settings asks `change_visibility`, `create_public` and `share`; a change to `private` asks `change_visibility` only; `bearerOwnsNamespace`; when the basis is `owner` or `sponsor`, the token holds the capability of the `join_access` that it sets (rule 11, as `identity.go:2774`); `refuseIfTrashed`; `refuseIfTransferring`; one transaction with the pin `FOR UPDATE`; delete the pending requests on a change to `private`; every other pending request stays |

**Grant writers: mark the origin.** These land with the `origin` column (§10 step 5).

| # | Path | Change |
|---|---|---|
| W1 | `UpsertGrant` (`postgres/identity.go:1010-1030`) and the constant `grantPin` (`:1034-1044`) | on conflict set `origin = 'direct'` |
| W2 | `UpsertGrantKinds` (`postgres/allowedkinds.go:96-112`) | uses `grantPin`; on conflict set `origin = 'direct'` |

Grants are allowed on every namespace, so no grant writer gains a visibility guard. RFC-0039's team grant writers need no change for this RFC.

**Visibility readers: the new column changes who may see.** These only land with the `public` step (§10 step 5). Until then no namespace is `public`.

| # | Path | Callers | Change |
|---|---|---|---|
| V1 | `metaVisibleTo` (`namespaces.go:818`, called at `:798` by `handleNamespaceMeta` `:773`; the other reader is `namespaceReadableByBearer`, `indexmanage.go:191-198`) | `GET …/namespaces/{ns}` | show the record (name, scope, placement) to any live seat of the tenant when the pin is `public` and not trashed. `namespaceNeedsGrant` (`identity.go:3966`) and the ticket route do NOT change: a ticket still needs a grant |
| V2 | `FindByScope` SQL (`cluster/pkg/postgres/scopes.go:292-299`) | `handleNamespaceFind` (`namespaces.go:900`) | add `OR p.visibility = 'public'` next to the ownerless test, so a seat can find a public namespace |
| V3 | `tenantNamespaceBase` SQL (`cluster/pkg/postgres/nsclasses.go:127-141`) | `FindTenantNamespaces`, `NamespaceClassCounts`; `findByName`; `handleGraph` counts | the same clause; the graph counts a public namespace as visible, not as readable |
| V4 | `NamespacePin` struct and `pinColumnsP` (`postgres/scopes.go:161`), `NamespaceMeta` | all pin readers | add `Visibility`, `JoinMode` and `JoinAccess`; show them in the record and in the listing rows |

**Move and teardown.**

| # | Path | Change |
|---|---|---|
| M1 | tenant move execute and reversal (`cluster/pkg/postgres/namespacemove.go:717`, `:802`, `:1074`; audit table `schema.sql:631-648`) | execute: save `visibility_before`, `join_mode_before` and `join_access_before`; set `public` to `private` and the join settings to their defaults; delete the pending join requests of the namespace. Reversal: restore the saved values first, then re-insert the grants. `GrantRow`, `grantRowsFor` and `insertGrantRow` (`namespacemove.go:802`) carry `origin` into the audit JSON and back, so a join row returns as a join row; a row from an older audit has no `origin` and returns as `direct`; the forward move maps grants as `direct` |
| T1 | the teardown: `DeleteGrantsForNamespace` (`postgres/identity.go:1445`), the last step of purge now and of the sweep (`trash.go:386`, `:503`), and of the application delete (`appnamespaces.go:435`) | delete the join requests of the namespace in the same transaction as the grants (today one statement; it becomes two statements in one transaction). A name that is reused after a purge never inherits a request. Purge now and the sweep are not gated: the change is the delete only |

The move deletes the grants of the namespace (`namespacemove.go:717`), the join rows with them. If RFC-0039 (teams) lands first, its readers R1 to R7 overlap V1 to V3, and its resolver changes what "the seat already has access" means for the join (rules 16 and 18). Both RFCs change the same functions. The two changes MUST be merged in one order and each oracle re-run.

**Join (step 5).**

| # | Path | Change |
|---|---|---|
| J1 | new `handleNamespaceJoin`, route `POST /api/v1/cluster/namespaces/{ns}/join` next to `server.go:317-326` | rules 15 to 17, in the order of rule 15: the preamble of `handleTicket` (`identity.go:3979-4019`); the seat test; the pin test (exists, tenant, `public`, not trashed: 404); `refuseIfTransferring`; the reads of existing access (`GrantFor`, `postgres/identity.go:1123`; owner; administrator; `sponsorAccess`, which returns its error after step 0b; the team grant), each read error as 500, and the access table; the capability; `MayUse(self_join)`; then by join mode: one `INSERT … SELECT FROM grantPin WHERE visibility = 'public' ON CONFLICT DO NOTHING RETURNING` (`open`), or one join request upsert of the same form (`approval`); the 0-row answer of rule 17. The route is a seat route: it takes the tenant actor (`tenantActorCap`, `identity.go:337`). The route is not in `clusterSeatRoutes` (`identity.go:370`), so an application's own credential is refused |
| J2 | `handleGrants` GET and `ListGrants` (`identity.go:2705`, `postgres/identity.go:1092-1098`) | `ListGrants` does not return `created_by` today (verified: its `SELECT` has `g.membership_id, i.username, g.namespace, g.access, g.kinds, g.created_at`). Add `origin` to the `SELECT`, the `Grant` struct and the answer, so a self-join is visible and an administrator can remove it. The field is `origin`, never `source` (RFC-0039 owns `source`) |
| J3 | `handleGrants` DELETE (`identity.go:2724-2737`) | no change in code for this RFC: an owner (`share`) and an administrator remove a self-join as any grant. Once RFC-0039 lands, its rule 8 limits who deletes a direct row; a join row is not a direct row (rule 18 b and c) |
| J4 | once RFC-0039 lands: its resolver (`ResolveGrant`) | the join reads the effective grant, not only the direct row (rule 16), and the resolver treats an `origin = 'join'` row as a floor (rule 18) |
| J5 | new `handleNamespaceLeave`, route `DELETE …/{ns}/join` | rule 19: the same preamble, seat test and tenant wall as J1; no `public`, trash or policy test (a seat can always drop its own join row, also on a `private` namespace); delete the caller's own `origin = 'join'` grant and own pending request; `{left: true}` or `{left: false}` |
| J6 | new join-request handlers: list, approve, deny, routes under `/api/v1/tenant/join-requests` (near `server.go:297-299`) | rule 20: the owner by the strict check `ownsAsOwner` (rule 12), NOT by `bearerOwnsNamespace` (that passes the sponsor, `namespaces.go:316`, and a no-caps token on an ownerless pin, `namespaces.go:299-303`, and writes 403 texts); the policy asks `share` for the owner, and the owner's token holds the capability of the request access; an administrator and the operator are not asked; every other refusal is 404; approve re-checks from the stored facts (kind, `self_minted`) and asks `self_join` again, writes by the J1 statement, then deletes the request in one transaction; expired rows are ignored; events `join-request` |
| J7 | new expiry sweep: a loop in `cluster/cmd/statefs-node-cluster/main.go` in the shape of `trashPurgeLoop` (`main.go:380`), and a store method that runs `DELETE FROM statefs_join_request WHERE expires_at < now()` | Q33: only the sweeper-lock holder runs it (`lead`); it logs the count; a late sweep is harmless, because readers ignore expired rows |

**Resolver and storage.**

| # | Path | Change |
|---|---|---|
| S1 | new `policy` package, `MayUse` (pure Go) and a store interface | the resolver of §6.3 |
| S2 | `cluster/pkg/postgres` new file for the three tables; `schema.sql` | queries, upserts, the migration of §6.2 (columns, named constraints, trigger) |
| S3 | `bearerOwnsNamespace` (`namespaces.go:246`): new return value, the basis | callers that only need allow or refuse stay as they are: `handleNamespaceEnrich` (`:1194`), `handleNamespaceCordon` (`:1464`), `handleNamespaceDurability` (`:1518`), `handleNamespaceIndexes` (`indexes.go:158`), `changeIndexDeclaration` (`indexmanage.go:71`). They ignore the basis in v1. v2 powers would use it there. The pre-capability branch (`:299-303`) returns basis `owner` for a non-administrator (rule 3) |
| S4 | new policy routes (§6.3) in `server.go` near `:262-263` | handlers on the tenant plane; the operator names `?tenant=`; a write for a risky power refuses a self-minted key and an `act_as` token (rule 21); an unknown or later power is 400; a seat of another tenant is 404 |
| S5 | `RemoveMembership` (`postgres/identity.go:673`) | no code change: the foreign keys cascade the seat values and the join requests |
| S6 | the five retire paths: `LeaveAccountTenant` (`postgres/accounts.go:365`), `retireSponsoredSeats` (`postgres/sponsors.go:222`), the lapsed-invitation retire (`postgres/invitations.go:486`), the claim-mapping retire (`postgres/jwtclaims.go:238`) and `RetireMembership` (`postgres/applications.go:143`, called by `revokeApplication`, `api/identity.go:1639`) | no code change: the trigger of §6.2 covers all five and any later path. The oracle `TestRetirePathsAreKnown` fails on a statement that sets `retired_at` and is not in this list. The re-seat paths (`accounts.go:667`, `jwtclaims.go:205`) clear `retired_at` and find no seat value |
| S7 | the four mark paths of §6.2 (`self_minted`): (1) the own-seat mint `selfOrAdmin` → `AddAuthenticator` (`api/identity.go:2015`, `:2061`; interface `:77`; `postgres/identity.go:792`, one new parameter); (2) the sponsored door `credentialMintSponsor` (`api/sponsors.go:297`), `mintSponsoredCredential` (`:355`), `AddSponsoredAuthenticator` (`postgres/sponsors.go:376`); (3) the enrollment token for the own seat (`createEnrollmentToken`, `api/identity.go:2505-2512`) and its redemption (`:2658`); (4) the exchange that builds the acting token (`identity.go:3384`; the `act_as` token at `:3611` has no mark), and `auth.Identity` (`cluster/pkg/auth/identity.go:69-110`) | set `statefs_authenticator.self_minted` and `statefs_enrollment_token.self_minted` when a person mints a credential for its own seat; the exchange reads the mark from the authenticator row, never from an incoming token, and carries it as the token claim `SelfMinted`; the resolver reads it (rule 6) and rule 21 reads it. The claim is for the policy only: no other gate branches on it (D-A12) |

**Clients.**

| # | Path | Change |
|---|---|---|
| U1 | `user-ui/src/api.js:319-328` | `createNamespace` with `visibility`, `join_mode`, `join_access`; policy routes; `effective`; join, leave and join-request routes |
| U2 | `user-ui/src/org/dialogs/dialogs.jsx:80-110` and `Namespaces.jsx:16` | the create dialog shows each visibility, and for a refused one it shows the choice disabled with the reason and says that an administrator can change it. `public` appears only from step 5 |
| U3 | `user-ui/src/org/inspect/inspect.jsx:396`, `:443`, `:448-449` | show Delete disabled, with the reason, when the effective `delete` is refused (it is not hidden); show the code text of a refusal. Fix the stale text "cannot be undone" in the same change |
| U4 | `user-ui/src/org/inspect/allowedKinds.jsx:35`, `dialogs/GrantDialog.jsx` | show the kinds editor and the kinds field disabled, with the reason, when the effective power is refused; enabled when allowed |
| U5 | `user-ui/src/org/sections.js:6-19`, new `pages/Policy.jsx`, `pages/Members.jsx` | a new admin-only "Policy" section: organization values; a seat override on the member's page, which links to the Policy section for that seat; a list of seats with an override |
| U6 | `user-ui/src/org/pages/Namespaces.jsx`, `inspect/inspect.jsx` | a Join button on a `public` namespace the seat has no access to (it says "Ask to join" in mode `approval`), a Leave button, and a badge on a self-joined grant (by `origin`) |
| U7 | `user-ui/src/org/inspect/inspect.jsx`, `Namespaces.jsx` | a "Join requests" panel in the namespace view for the owner and administrators, with Approve and Deny; a count badge on the Namespaces page for administrators |
| C1 | `cli/internal/verbs/trash.go:33-66`, `:82-99`; `cli/internal/verbs/identity.go:48` | show `owner_power_refused` and `join_blocked` plainly; `--visibility`, `--join-mode`, `--join-access` on create |
| C2 | new CLI verbs `policy` (`get`, `set`, `unset`, with `--seat`) and `join`, `leave`, `join-requests` (`list`, `approve`, `deny`) | wraps the routes |
| C3 | `client/named.go:19-44`, `client/client.go:1178-1183`, `client/trash.go:79`, `:115` | `Visibility`, `JoinMode` and `JoinAccess` in `CreateNamespaceOpts`; the `visibility` of the answer; a typed error for `owner_power_refused` and `join_blocked`; join, leave and join-request calls |
| P1 | parley `pkg/plugin/shared.go:197`, `pkg/naming/naming.go:48-51`, `pkg/store/statefs/statefs.go:96-120` | a public channel passes `visibility: public` (and the join settings). Session and agent records need no change: they are `private` by default (§6.6). The adapter MUST compare the `visibility` in the answer with the one it asked for, and treat a missing or different value as "the directory predates visibility" |
| P2 | parley `pkg/plugin/delete.go:18-20`, `:47`; `pkg/plugin/cleanup.go:65`, `:75` | `IsRefusedText` reads the code, not the text "manage capability". Show the policy refusal as such. Both callers of `DeleteNamespace` change: the delete command (`delete.go:47`) and the conformance cleanup (`cleanup.go:65`, whose text "manage capability" at `:75` is wrong for a policy refusal). `delete.go:40` is the file-store return and does not change |
| P3 | parley `pkg/capture/push.go:334-337`, `pkg/store/statefs/statefs.go:96-120` | capture fails the push when the create fails (`push: open conversation: …`). So an organization that refuses `create_private` must set a seat value for each agent seat that runs parley capture (S10). With the default (`create_private` allowed) nothing changes |
| P4 | parley `pkg/plugin/shared.go:304-349` (`Join`), `pkg/store/statefs` | when `Head` is refused, ask the directory to join (J1) before the "ask a tenant admin" text; in mode `approval`, say that a request is pending; a joined agent is a seat that needs a seat value |
| D1 | `docs/cluster/PERMISSIONS.md` §5 table (`:125-150`) and §5.7 table (`:584-591`) | add the policy rows, the two visibility values, the join modes and the new default-refused powers, and the refusal of a self-minted key and of an `act_as` token on a policy write for a risky power (rule 21, Q35), with the parked case |

**No change (checked at `e5f6398`).**

- The member and the ticket format: the member reads only the ticket (`node/cmd/statefs-member/kinds.go:32`). The ticket route needs no policy call and does not read `visibility`: a self-join writes a grant, and the route reads grants as before.
- `handleResolve` (`server.go`, route `:312`, handler `:1040`) and `handleRepin` (route `:364`, handler `:984`): both call `authorizeCluster` (`server.go:1173-1190`), which accepts the cluster token, or a bearer seated in `_cluster` with `write` or `manage`. A seat of a tenant gets 401. Neither route checks a tenant. They are cluster-only and the policy does not apply: `handleResolve` pins an unpinned name with no owner, and `handleRepin` moves a pin and creates nothing. A pin that `handleResolve` makes has `visibility` `private` by the column default.
- Application routes: `handleApplicationNamespaceCreate` (`appnamespaces.go:120`), `handleApplicationNamespacePatch` (`:375`), `handleApplicationNamespaceDelete` (`:435`), `handleApplicationNamespaceRestore` (`trash.go:609`), `handleApplicationNamespaceList` (`:463`). An application is not a seat, and the policy does not apply to it in v1 (Q11). A namespace that an application makes is `private` by the column default.
- Purge now and the sweep: `mayPurgeNamespace` (`trash.go:368`) is already administrator or operator. The sweep (`trash.go:503`) is the directory itself.
- Move and transfer: `handleNamespaceMove` and its reversal, `handleTransferCreate` (`server.go:340-346`) are console-only and refuse a bearer. They keep the name and the owner. Only M1 changes.
- Tenant deletion and leaving: `handleTenantDelete` (`identity.go:1204`) is the operator. `handleAccountTenantLeave` (`accounts.go:562`) calls `LeaveAccountTenant`, which sets `retired_at` on the seat (`postgres/accounts.go:365`) and does not delete the namespaces of the seat (verified: the function has no namespace statement). The seat values and the join requests of the left seat go by the trigger (S6). The namespaces that it owned stay with the same owner id, and an administrator manages them (S11).
- The v2 powers (cordon, durability, indexes, scope edit): not gated in v1 (§6.2).
- `PATCH …/{ns}` scope edit: an owner can still change the `class` label to `shared` or `private`. That label is display only (parley `class.go:5-10`). It cannot change visibility, because visibility is a pin column (§5).

**Counts.** 7 gates (G1 to G7; G3 is covered by G2, so 6 call sites plus the new route). 2 grant-writer items (W1, W2). 4 visibility readers (V1 to V4). 2 move and teardown items (M1, T1). 7 join items (J1 to J7). 7 resolver and storage items (S1 to S7). 29 enforcement and change paths in the directory in all: G1 to G7, W1 and W2, V1 to V4, M1 and T1, J1 to J7, S1 to S7. 15 client rows (U1 to U7, C1 to C3, P1 to P4, D1). 8 "checked, no change" groups.

### 6.6 Parley's own namespaces

Parley makes session records and agent records with the class `private` (`pkg/naming/class.go:62-66`). The class is a display label (`class.go:5-10`). Namespaces are `private` by default, so parley needs no change for them: they stay as today. What it means:

- **Capture.** The agent seat is the owner. It writes through its own ticket and needs no grant. Capture does not change, as long as the policy allows `create_private` (the default).
- **Reading.** The sponsor of the agent reads the record by the sponsorship rule (`read` or `own`, `sponsorAccess`), not by a grant, so it still reads it. An administrator reads it. The operator reads it. No other seat reads it unless the owner or an administrator grants it.
- **Sharing.** `parley grant` on a session record works as today. A record that has grants is what parley shows as "shared". That is a display class of a `private` namespace, not a visibility. The only grant call in parley is the user command `parley grant` (`shared.go:1621`).
- **Existing records.** Nothing changes for them. No migration.
- **A public channel.** A parley channel that should be joinable by the organization passes `visibility: public` (P1). Parley's class labels stay display labels; deriving them from `visibility` is future work (§13).
- **Old directory.** A directory that predates visibility ignores the field and makes a `private` namespace. The adapter compares the answer with the request (P1), so parley does not tell the user that a channel is public when it is not.
- **An organization that refuses `create_private`.** Capture then fails for each agent seat without a seat value (S10, P3).

## 7. Invariants and failure modes

**Invariants**

- **I-1** The policy never limits the operator (every caller with no seat) or an administrator with `manage`.
- **I-2** An allowed value never removes the tenant wall, a capability check, the ownership test, or the trash and transfer checks. It removes only the role refusal of its power.
- **I-3** For one seat and one power, exactly one value decides, and its source is known: seat, organization, agent gate or default.
- **I-4** With no policy rows and the default `visibility` (`private`), every route answers as before this RFC, with the same status, the same text and in the same order.
- **I-5** A seat cannot set a value for itself, and a seat that is not a person, or a key that a person minted for its own seat, gets the two kinds powers and `self_join` only from an administrator's seat value. The two kinds powers apply on the basis `owner` only. A write of a value for one of these three powers is refused to a self-minted key and to an `act_as` token (rule 21).
- **I-6** Every path that creates, deletes, restores or changes the visibility of a namespace, or lets an owner set kinds, share, join or decide a join request, calls the resolver (§6.5). The oracle `TestPolicyCoversEveryRoute` fails when a route is missing.
- **I-7** The ticket format, the ticket route and the member do not change.
- **I-8** A read error of the policy, or of any access read in the join route or the approval route, refuses the action. It never allows it.
- **I-9** A namespace is never made `public`, and its join settings never widened, by a path that is cheaper than a create of a public namespace: `create_public` and `share` (rule 11, Q37). A change to `private` widens nothing and needs `change_visibility` only.
- **I-10** A self-join never lowers, replaces or changes access that a seat has. It writes at most one new grant row, with `origin = 'join'` and no kinds, and never beside a direct row. A direct `none` blocks it.
- **I-11** A namespace that is not `public` cannot be joined, and a refusal tells the caller nothing about it. A pin in another tenant answers 404.
- **I-12** A join request becomes access only by an approval by the owner, an administrator or the operator, and the approval writes the same row that an open join writes, by the same statement, after the same checks, with the policy asked again for the asking seat from the stored facts of the request. The sponsor of the owner does not approve. A request that has expired, or whose seat is blocked, writes nothing.
- **I-13** A seat value, a join request and a join row (`origin = 'join'`) do not outlive the seat: removal deletes them by the foreign keys (the grant table cascades from the seat too), and retire deletes them by the trigger.

**Scenarios**

- **S1 — Create yes, delete no.** The organization value `delete` is refused. `ana` creates `orders` (allowed), uses it, and tries to delete it. Example 3. I-1 and I-2 hold: the owner clause passed, then the policy refused.
- **S2 — An owner makes a private namespace public later.** The organization refuses `create_public` and allows `change_visibility`. `ana` creates `orders` `private`, then calls the visibility route with `public`. Rule 11 asks `create_public` and `share` too. Example 24. I-9 holds. The other way, a change to `private`, needs `change_visibility` only (example 54): an organization that refuses `create_private` can still let owners close a public namespace.
- **S3 — A seat value gives more.** `ben` has a seat value `delete` allowed. The organization value is refused. Example 10. I-3 holds. The seat value is not read for another seat.
- **S4 — A seat value gives less.** `ana` has a seat value `create_public` refused. The organization allows it. Example 11.
- **S5 — An agent removes the gate that an administrator set.** The organization sets `set_allowed_kinds` and `set_grant_kinds` allowed. An administrator put `post.decision` in `by_grant` on `notes`, which the agent seat `bot` owns. `bot` tries to `DELETE` the rules, or to `PUT` `{everyone: [post.decision]}`. Rule 6 refuses: example 14. I-5 holds. Without rule 6, the organization value alone would let `bot` end the limit and write `post.decision` with no grant. A namespace that `bot` made with no rules gives `bot` every kind today, with or without this RFC (`ticketKinds`).
- **S6 — An administrator turns the power on for one agent seat.** Example 15. The log names the administrator, the seat and the power. The damage is limited (§8 Security 4).
- **S7 — The policy cannot be read.** The database errors on the policy query. The route answers 500 and does not create or delete. I-8 holds. The same database error would stop the pin read as well.
- **S8 — The policy changes during a request.** An administrator sets `delete` refused while `ana`'s delete is between the check and `moveToTrash`. The delete lands as a trash entry. An administrator restores it. §6.4.
- **S9 — A namespace that existed before the policy.** `ana` owns `orders`, made before the policy. The organization now refuses `delete`. `ana` cannot delete it. The policy applies to every namespace, old and new. It is not retroactive on who owns what, but it is on what an owner may do.
- **S10 — An agent that creates on every session.** The organization refuses `create_private` for non-administrators. Each new session create (parley `capture/push.go:334`) answers 403, and the push fails (`push.go:334-337`). The agent loses its session record. The administrator sets a seat value `create_private` allowed on each agent seat. A resume of an existing record answers 409 before the policy (rule 9, example 48), so it still works.
- **S11 — A seat is removed or retired.** Its seat values and its join requests are deleted, and so are its join rows on retire: by cascade on removal, by the trigger on retire, on any of the five retire paths (I-13). A re-seat gets no old value back (example 50). The namespaces that it owns remain, with the same owner id. An administrator manages them (an owner whose seat is gone is no one, and the namespace is admin-managed by the existing rule). A direct grant of the retired seat stays, as today.
- **S12 — Rollback.** A directory without this RFC ignores the tables. All powers behave as built-in defaults of the old code: create and delete allowed, kinds powers refused. A refused `delete` becomes allowed again. A `public` namespace is `private` again, and the pending requests wait unseen. An operator who rolls back MUST know this (§8 Compatibility).
- **S13 — A sponsor acts as owner.** Examples 16 and 17. The sponsor's own values apply for `delete`. The sponsored seat's values do not make the sponsor more or less able. The two kinds powers are not open to the sponsor at all.
- **S14 — A public namespace and a trashed one.** A trashed namespace is visible only to the owner, sponsor and administrators (`trashVisibleTo`). `public` does not change that (V1 runs after the trash check). A trashed namespace cannot be joined (rule 15), and its requests cannot be approved.
- **S15 — A self-join and a team.** Example 30. `cy` has team `write` with kinds. A join with `join_access` read writes nothing. I-10 holds. Without rule 16 a new direct `read` row would replace the team grant, whole, and `cy` would lose `write` and its kinds.
- **S16 — Two joins race.** Two calls of join for one seat. `INSERT … ON CONFLICT DO NOTHING` writes one row. Both answer 200; one with `joined: true`, one with `joined: false`. In mode `approval`, the two calls leave one request row.
- **S17 — An owner grants while the seat joins.** The owner's `write` grant lands first: the join finds a direct grant and writes nothing. The join lands first: the owner's upsert then sets the row to the owner's access and `origin = 'direct'` (`handleGrants` replaces `access`). Neither lowers what the owner chose.
- **S18 — An agent self-joins to read what it should not.** An agent seat joins every public namespace, to read them. The agent gate refuses it (example 31). An administrator can allow one agent seat, by name.
- **S19 — The owner closes a public namespace.** `ana` sets `lounge` `private`. New joins end at once and the pending requests are deleted. The grants that joins wrote stay as grants. An administrator who wants them gone deletes them: the grants list shows which are self-joins (`origin = 'join'`, J2). Example 47.
- **S20 — A revoked seat joins again.** An administrator revokes `ben`'s self-join grant. `ben` joins again. The namespace stays open to it until it is set `private`, or `ben` gets a seat value `self_join` refused, or (once RFC-0039 lands) a direct `none` on that namespace, which blocks the join (rule 16, example 45).
- **S21 — A request outlives its truth.** `ben` asks to join `lounge2`. Before `ana` decides, `lounge2` is set `private`: the request is deleted with the change. Or an administrator sets a direct `none` for `ben`: the approval re-checks and answers 409 (example 41). Or seven days pass: the row is ignored and the sweep deletes it (example 40). Or the seat loses the seat value that let it ask: the approval asks the policy again from the stored facts and refuses (example 60). In each case no grant is written (I-12).
- **S22 — Parley re-opens a channel by display name while `create_private` is refused.** The display-name check answers 409 before the policy (rule 9). Parley finds the existing namespace (parley `statefs.go:107-120`). No pin is made.
- **S23 — A team grant after a self-join.** `ben` joined `lounge` with `read`. Later an administrator gives team `reviewers`, with `ben` in it, `write` with kinds. RFC-0039 rule 3 alone would let the join row win, and `ben` would keep `read`. Rule 18 makes the join row a floor: `ben` gets `write` with the kinds of the team. {unverified: RFC-0039 is a draft; its resolver must adopt rule 18.}
- **S24 — A two-name race on create.** Two creates with one display name pass the new check at once. The loser stops at `labelNamespace` with 409. After the fix of §10 step 0a it unpins, so no claimed, unnamed namespace remains. Before that fix it would remain, and an owner with `delete` refused could not remove it.
- **S25 — A person's own key does the risky act.** `ana` mints a key for her own seat and an agent runs on it. The organization allows `set_allowed_kinds`. The key carries the mark, so the agent gate refuses it (example 18). `ana` in her own session is allowed (example 13). A seat value for `ana` would admit both.
- **S26 — A self-minted key writes a risky value.** An administrator mints a key for its own seat, and an agent runs on it. The agent calls `PUT …/members/bot/policy` for `self_join`. Rule 21 refuses it (example 55). The same for an `act_as` token of an application (example 57). The other five powers are not covered (example 56). A console session passes, because it has no mark: the administrator who signs in is a person who answers for the act.
- **S27 — A password sign-in has no mark (Q36).** `ana` gives an agent her password. The agent signs in as `ana` and gets a session that is not marked, so the gate sees a `person`. The directory cannot tell. The limit is stated in §8 Security 25.

## 8. Cross-cutting considerations

- **Durability and recovery:** three small tables, one trigger and nine columns in the directory database. A restore of the database restores the policy and the pending requests. The member stores nothing about it. A seat value, a join request and a join row follow the seat by foreign key and by the retire trigger.
- **Replication and consistency:** no effect on the feed, fencing or forks. The directory decides at the request. One state of the directory answers each request. `visibility` and the join settings are on the pin, which the group already treats as directory state.
- **Compatibility:** the ticket, the member, the ticket route and the existing columns do not change. The grant list gets one more field (`origin`). New routes, three new optional fields on create (`visibility`, `join_mode`, `join_access`), an additive `code`, `power` and `source` in the refusal body, a new 409 `join_blocked` and a new 403 `policy_write_refused`. A refusal that exists today keeps its text and its order. A new directory works with an old member. An old client works with a new directory: it creates `private`, and a refusal reads as a plain 403 or 409. A new client against an old directory gets `private` whatever it asks, because the old directory ignores unknown fields (`namespaces.go:452-461`). The client MUST read `visibility` in the answer (P1). **A rollback to a directory without the policy makes every refused power allowed again.** For an operator this is a safety fact: a rollback removes the limit. Also, a `public` namespace becomes `private` after a rollback (less access), and a self-minted key is no longer marked. The console shows the Policy page only when the route exists.
- **Security and tenancy:** the new trust surface is who can set a value, what a value turns on, and the join.
  1. A seat sets a value for itself: refused (§6.3). A non-administrator has no route to set any value. An administrator cannot set a value on its own seat either: another administrator does.
  2. An owner changes visibility after create: rule 11.
  3. A seat that is not a person gets the kinds powers or the self-join through the organization value: refused by rule 6. The administrator must name the seat. A key that a person minted for its own seat counts the same way. The kinds powers need the strict owner basis (`ownsAsOwner`, rule 12): the sponsor is refused with the existing text.
  4. **What an administrator accepts when it turns on `set_allowed_kinds` for a seat.** An owner already writes any kind on a namespace with no rules (`ticketKinds`, `allowedkinds.go:192-202`), so the power adds nothing there. The risk is this: **an owner removes or widens rules that an administrator set.** The seat can `DELETE` the rules or `PUT` a wider set, for example `{everyone: [post.decision], by_grant: []}` (`allowedkinds.go:33-62`). With `set_grant_kinds` it can also grant a by-grant kind to any seat that it may grant to, itself included. This RFC has no rule against a grant of kinds to one's own seat: it would not close the risk, because the owner widens or removes the rules instead. If a step is approved by that kind, an agent with the power can approve its own steps in the namespaces that it owns. It cannot change the rules of a namespace that it does not own. The administrator therefore accepts: a gate that lives on a namespace owned by this seat is no gate. Gates that matter MUST live on namespaces that an administrator, or a person who does not hold the power, owns. The log names the administrator who wrote the value, and each change of the rules names the seat (`namespace-allowed-kinds`).
  5. A person with `set_grant_kinds` gives an agent the kind: allowed. This is a person delegating, with a name in the log.
  6. **The agent gate sees the kind of the seat and the mark of the key, not the program.** A program that runs on a key that an administrator minted for a `person` seat passes the gate as a person. A key that the person minted for its own seat is marked and does not pass. The kinds powers apply on the basis `owner` only: a sponsor with `own` of an agent cannot set kinds on a namespace that the agent owns, and cannot grant them through sponsorship (rule 6, example 17). A seat value for a person admits all that person's keys.
  7. Rename or move: a namespace does not change tenant by any seat route. The operator move turns `public` into `private` and deletes its pending requests (M1).
  8. Restore from trash: the same `delete` power (rule 10). An owner cannot restore a namespace that it cannot delete.
  9. `act_as`: the application is not asked and does not change the answer. An application acting as a non-administrator seat is limited as that seat is (example 21). An application acting as an administrator with `admin: true` holds `manage` and is that administrator (§6.3 Routes). An application on its own routes is not limited by this policy (Q11).
  10. The operator: never limited. The operator can also set any value. A break-glass bearer is the operator class (rule 1).
  11. The sponsor of an agent sets a seat value for the agent: refused (Q10, example 52). The sponsor is a seat of the same organization and is not an administrator. A sponsor who could open the kinds powers for its agent could approve through it.
  12. Creating a namespace with a chosen ID that already exists: the policy is not asked and nothing is created (rule 9, example 25). Creating with a display name that is taken: 409 before the policy (example 48).
  13. A seat narrowed to `own` that belongs to an administrator: a non-administrator for this RFC (§1), so the policy applies.
  14. A self-join as a way to reach a `private` namespace: the route answers 404 unless the pin is `public` (rule 15). The owner opens a namespace on purpose, and `create_public` or `change_visibility` governs that.
  15. A self-join as a way to learn that a name exists in another tenant: 404, not 403 (rule 15).
  16. A self-join as a way to get kinds: the grant has `kinds = []` (rule 17).
  17. A self-join as a way to lower access, or to override a direct `none`: rule 16.
  18. A self-join by an agent seat: refused unless an administrator writes a seat value (rule 6).
  19. A self-join as a way to write by a seat that has a direct `read`: the route never raises a direct grant (rule 16).
  20. A self-join by a retired sponsor's agent or a revoked credential: the preamble of `handleTicket` runs first (rule 15).
  21. A join request as a way around the owner: the request is only a row. Access comes only from an approval by the owner, an administrator or the operator, after the same checks (rule 20, I-12). A request makes no access and no notice beyond the console list in v1.
  22. A join request as a way to fill the table: one row per seat and namespace, a refresh replaces it, it expires in 7 days and a sweep deletes it, and only a live seat of the tenant that may `self_join` can make one. An agent seat without a seat value cannot.
  23. A seat value, a request or a join row that returns with a re-seated seat: deleted at retire (I-13).
  24. A person's own key used to run an agent that does a risky act: the mark makes the gate refuse it (rule 6, example 18).
  25. **Known limit (Q36): a password sign-in is not marked.** The self-minted mark covers a key that a person mints for its own seat (§6.2 four paths). A person who gives an agent its password, or the session of its sign-in, gives it a session with no mark. The gate sees a `person`, and the agent has what the person has: the kinds powers and `self_join` when the organization value allows them for people. The directory cannot tell a person from a program that holds the person's password. The same holds for an administrator's console session. The controls are outside the gate: do not share a password, use the identity provider sign-in, and read the event log (`namespace-allowed-kinds`, `tenant-policy`). A later RFC may bind a session to a device or to a second factor.
  26. **A self-minted key or an `act_as` token writes a risky policy value:** refused (rule 21). Without it, an administrator's own key, which an agent can hold, could turn on a risky power for an agent seat. The parked case is in §13.
  27. **An owner approves a join request:** needs `share` (Q31), the strict owner basis (Q32: not the sponsor), and a token that holds the access of the request. Administrators and the operator always can.
  28. **A public namespace as a way around a refused `share`:** `create_public` alone would let a seat make a namespace open to the whole organization when `share` is refused. A `public` create, and a change to `public`, ask `share` too (Q37).
- **Operability:** the event log records each change and each refusal that the policy makes (`RecordEvent`, as `namespace-allowed-kinds`), each change of visibility, and each join request, approval and denial. The console shows the effective value and its source. An operator answers "why was this refused" with the `source` field. Proposed metric: a counter of refusals by power and source. If the resolver fails, the route answers 500 and the existing internal-error log and counter apply.
- **Performance and resources:** one extra indexed query on create, delete, share, visibility change, join and the join-request routes, never on append, read or ticket mint. The ticket path does not read `visibility`. Create reads the display name once more, by the unique index (`uq_pin_tenant_display_name`). The policy query reads at most 8 organization rows and 8 seat rows (8 powers in v1) by primary key. The request list reads by `(tenant_id, expires_at)`, the sweep by `expires_at`, and the cascade from a seat by `membership_id`. Not measured. The test plan measures create latency before and after on the kind rig (isolated kubeconfig).

## 9. Test plan

- **Oracles (to be written):**
  - `TestMayUse` — the 64 examples of §6.3 and rules 1 to 8, as a table on the Go resolver (I-1, I-3, I-5). It includes a pre-capability token, a break-glass bearer and a self-minted key (rules 1, 3 and 6).
  - `TestMayUseReadErrorRefuses` — a store that fails makes the route answer 500 and change nothing (I-8, S7).
  - `TestDefaultsEqualToday` — a real PostgreSQL with no policy rows: create, delete, restore, share, kinds all answer as before this RFC, with the same status, text and order. It replays the existing tests of `cluster/pkg/api/permissions_matrix_test.go` with the policy store present and empty (I-4).
  - `TestKindsAnswerOrderUnchanged` — a non-administrator non-owner who sends `kinds` gets 403 `kindsAdminOnly`, with the org value off and on (rule 12, I-4).
  - `TestCreateRefusedLeavesNoPin` — a refused create leaves no pin and no claim (rule 9).
  - `TestCreateDisplayNameConflictBeforePolicy` — a taken display name answers 409 when every create power is refused, and no pin is made (rule 9, S22, example 48).
  - `TestCreateVisibilityValues` — no field gives `private`; an unknown value is 400; `public` before step 5 is 400; the join settings with `private` are 400; the answer echoes `visibility` (rule 9).
  - `TestOwnerCannotDeleteWhenRefused`, `TestAdminDeletesWhenRefused`, `TestRestoreFollowsDelete`, `TestPurgeNowUnchanged` (S1, rule 10).
  - `TestSeatValueWinsWhole` — more and less (S3, S4).
  - `TestSponsorUsesOwnValues`, `TestActAsUsesSubjectSeat`, `TestActAsAdminPassesPolicyRoutes` — (S13, example 21, §6.3 Routes).
  - `TestKindsPowerNeedsOwnership` — a grantee, a sponsor, a non-owner, a pin of another tenant, an ownerless pin and an application's own credential stay refused with `kindsAdminOnly`, 403, and never 404 and never the text of `ownsNamespace` (rule 12, example 17).
  - `TestOwnsAsOwnerIsStrict` — `ownsAsOwner` answers false for a sponsor with `own`, a token without `own`, a no-caps token on an ownerless pin; true for the owner with `own` and for a no-caps token of the owner (rule 12).
  - `TestAgentGateRefusesOrgValue`, `TestAgentSeatValueOpensKinds` (S5, S6).
  - `TestSelfMintedKeyCountsAsNonPerson`, `TestSelfMintedMarkOnEveryOwnSeatPath` — each of the four paths of §6.2 (own-seat mint through `selfOrAdmin`, sponsored door, enrollment token and its redemption, exchange) sets or carries the mark; an administrator's key for another seat does not; the token carries it; a token that is exchanged from a marked key stays marked; a password sign-in has no mark (rule 6, S25, S27). `TestEveryCredentialInsertSetsTheMark` — a grep over `cluster/pkg/postgres` for each insert into `statefs_authenticator` and `statefs_enrollment_token`; it fails on one that the list does not name.
  - `TestPolicyWriteRefusesSelfMintedAndActAs` — for each of `set_allowed_kinds`, `set_grant_kinds` and `self_join`, on the org route and the seat route, `PUT` and `DELETE`: a self-minted key and an `act_as` token get 403 `policy_write_refused` and nothing is written; a console session, a key that another administrator minted and the operator pass; the other five powers pass with a self-minted key (rule 21, examples 55 to 57, S26).
  - `TestVisibilityChangeNeedsCreateOfTarget` (rule 11, S2, I-9).
  - `TestChangeToPrivateKeepsGrantsDeletesRequests` (rule 11, example 47).
  - `TestVisibilityReadersAgree` — the meta route, `FindByScope`, `tenantNamespaceBase` and the graph count show a `public` namespace to a seat with no grant, and the ticket route still refuses it (V1 to V4).
  - `TestSelfJoinCaseTable` — every row of the rule 16 table, as a table test, in both join modes (I-10, examples 27 to 30, 45, 46).
  - `TestSelfJoinWritesSourceJoin`, `TestSelfJoinIsIdempotentUnderRace`, `TestSelfJoinHoldsPinLock` (a tenant move or a change away from `public` between the check and the write writes no row), `TestSelfJoinPrivateIs404`, `TestSelfJoinOtherTenantIs404`, `TestSelfJoinAgentGate`, `TestSelfJoinTrashedRefused`, `TestSelfJoinGivesNoKinds`, `TestSelfJoinReadErrorsAre500` (pin, owner, sponsor, grant), `TestSelfJoinRunsTicketPreamble` (inactive sponsor, ended credential, cluster seat) (I-8, I-10, I-11, S16 to S20).
  - `TestJoinApprovalFlow` — mode `approval` writes a request and no grant; approve writes the same row as an open join and deletes the request; deny deletes it and writes nothing (rules 17 and 20, examples 35 to 38, I-12).
  - `TestJoinApprovalWho` — the owner on the strict basis (with `share` allowed), an administrator and the operator decide; a non-owner, a sponsor with `own`, a grantee, a no-caps token on an ownerless pin, a request of another tenant and an application's own credential get 404; an owner with `share` refused gets 403; an owner whose token lacks the request access gets 403 (rule 20, examples 39, 42, 58 and 61).
  - `TestJoinRequestExpirySweep` — the sweep deletes expired rows and only those; it runs on the sweeper-lock holder only (J7, Q33).
  - `TestPendingRequestsSurviveSwitchToOpen` — a change of `join_mode` to `open` leaves the pending requests and approves none (rule 11, example 59).
  - `TestJoinRequestExpires` — an expired row is not listed and cannot be approved; a new ask replaces it (rule 20, example 40).
  - `TestApprovalRechecks` — a pin that is no longer `public`, a seat that is retired, a new direct `none` (after RFC-0039) and a new higher access each write nothing and delete the request; a request with `self_minted` true, a seat that is not a person, and a seat value `self_join` that was removed since the ask each end in 409 `join_blocked` and a deleted request, and a seat value that was added since the ask lets an agent request through (rule 20, examples 41 and 60).
  - `TestApprovalRaces` — two decisions on one request, and an approval against a change to `private`, give one outcome (§6.4).
  - `TestLeaveDeletesOnlyJoinRow` — the leave route deletes the own `origin = 'join'` row and request, and never a direct row or another seat's row (rule 19, examples 43 and 44).
  - `TestJoinRowIsAFloor` — once RFC-0039 lands: a team grant added after a join wins when it gives more (rule 18, S23).
  - `TestMoveResetsPublic`, `TestMoveDeletesRequests`, `TestReverseMoveRestoresSettings` — the reversal restores `origin = 'join'` of a join row, and an old audit row without `origin` comes back as `direct` (M1). `TestTeardownDeletesJoinRequests` — purge now and the sweep delete the requests of the namespace, and a reused name inherits none (T1).
  - `TestListGrantsShowsOrigin` (J2).
  - `TestPolicyCoversEveryRoute` — walks the route table of `server.go` and fails when a route that creates, deletes, restores, changes visibility, shares (`/api/v1/tenant/grants`), sets kinds (`…/allowed-kinds`, a grant with `kinds`), joins, leaves or decides a join request is not in the list of gated routes (I-6).
  - `TestPolicyRoutesPermissions` — a matrix in the style of `permissions_matrix_test.go`: operator, break-glass bearer, administrator with and without `manage`, `act_as` with and without `admin`, owner, sponsor, grantee, application's own credential, agent, a seat setting its own value, and an administrator setting a value on its own seat.
  - `TestSeatRemovalDeletesSeatValues`, `TestSeatRetireDeletesSeatValues` — each of the five retire paths (`LeaveAccountTenant`, `retireSponsoredSeats`, the lapsed invitation, the claim mapping, `RetireMembership`), then a re-seat that finds no value, no request and no join row; a direct grant of the seat stays (S11, I-13, example 50). `TestRetirePathsAreKnown` — a grep over `cluster/pkg/postgres` for each statement that sets `retired_at` to a value fails on one that the list of §6.2 does not name. `TestRetireTriggerStep1BodyRunsWithoutJoinTables` — on a schema of step 1 (no join table, no `origin` column) a retire succeeds.
  - **`TestGatedRoutesMatrix`** — one table test on the real router with a real PostgreSQL, in the style of `permissions_matrix_test.go`. Each row is actor × namespace × power → status and text (and `code`, `power`, `source` when the body has them). Organization values are set per row. At least these rows:

    | Actor and setup | Route and act | Expected |
    |---|---|---|
    | service seat, org `set_allowed_kinds` allowed, no seat value, owns the namespace | `PUT …/allowed-kinds` | 403 `kindsAdminOnly`, `source` `agent-gate` |
    | sponsor with `own`, org `set_allowed_kinds` allowed, agent owns the namespace | `PUT …/allowed-kinds`; `POST /tenant/grants` with `kinds` | 403 `kindsAdminOnly` both |
    | sponsor with `own`, org `share` refused | `POST /tenant/grants` on the agent's namespace | 403 `share` text |
    | owner, org `share` refused | `DELETE /tenant/grants` (revoke) | 403 `share` text |
    | owner, org `set_grant_kinds` allowed and `share` refused | `POST /tenant/grants` with `kinds` | the kinds check passes first, then 403 `share` text |
    | no-caps token on an ownerless pin, org `delete` refused | `DELETE …/{ns}` | 403 `delete` text (basis `owner`, rule 3) |
    | the same token | `POST …/join-requests/{id}/approve` on that pin | 404 |
    | administrator whose token is narrowed to `own`, org `delete` refused | delete a namespace it owns; delete one it does not own | 403 `delete` text; 403 `namespace is owned by another member` (policy not asked) |
    | person with a self-minted key and a seat value `set_allowed_kinds` allowed | `PUT …/allowed-kinds` | allowed (a seat value admits all keys) |
    | person seat, org allowed, seat value refused | `PUT …/allowed-kinds` | 403 `kindsAdminOnly`, `source` `seat` |
    | grantee; sponsor with `own`; owner; administrator; operator | `POST …/visibility` to `public` with the three powers allowed or refused in turn | grantee 403 `namespace is owned by another member`; the rest follow rule 11 |
    | owner, namespace trashed; namespace in a transfer | `POST …/visibility` | 409 `namespace_deleted`; 409 `transfer_running` |
    | owner, org `create_private` refused | `POST …/visibility` to `private` | allowed |
    | owner, `create_public` allowed and `share` refused | create `public`; change to `public` | 403 `share` both |
    | token with `read` only | join where `join_access` is `write`; where it is `read` | 403 capability text; allowed |
    | application's own credential; the operator; a retired seat | join; leave | refused (closed route list; 403 `this route needs a seat`; 401 or the existing retired-seat answer) |
    | seat with no row | leave | 200 `{left: false}` |
    | any seat | join a `private` namespace, another tenant's namespace, a trashed one, a missing one | 404 `namespace not pinned`, the same body for all four |
    | administrator in tenant A | approve a request of tenant B; approve with the wrong `?tenant=` | 404 |
    | operator | `PUT …/members/{name}/policy` for a seat of another tenant; with an unknown power; with a power of a later version | 404; 400; 400 |
    | administrator on a self-minted key; on an `act_as` token | `PUT` a risky power; `PUT` a non-risky power | 403 `policy_write_refused`; allowed |

    The matrix is the access-change evidence for steps 2 and 5.
  - No member test: the member code does not change.
- **Console tests:** the Policy section, the create dialog with a refused choice shown disabled with its reason, the Delete button disabled with its reason, the kinds editor disabled with its reason, the Join button and the Join requests panel, and the refusal text (`user-ui/src/org/*.test.jsx` style). Verified in the built console by screenshot.
- **Drills:** a kind-rig run (isolated kubeconfig, explicit `--context`; the ambient context is production) with a refused `delete`, a refused `create_private` and an agent seat that needs its seat value. It confirms S10 with real parley capture. It also runs one public channel in each join mode with a person and an agent. No production drill.
- **Gate:** none. This is not a phase exit.

## 10. Delivery

Proposed build order. Each step is usable alone, except where it says otherwise. Steps 0a and 0b are separate fix PRs that land before the build of this RFC.

0a. **Separate fix PR: a create that loses the display-name race unpins.** At `labelNamespace` (`namespaces.go:551-554`) a create that answers 409 for a taken display name unpins and unclaims, as `unpinAfterFailedCreate` does for a failed claim (`appnamespaces.go:273`). It has its own PR and its own test. It closes the leftover that rule 9 and S24 describe.
0b. **Separate fix PR: `sponsorAccess` returns its read error.** `sponsorAccess` (`invitations.go:672-679`) returns the error of `SponsorOf`, and every caller answers 500. It has its own PR and its own test. The join route (J1) depends on it.
1. **Tables and resolver, with no routes and no gate.** Not usable alone: nothing writes a value. It lands the migration of the membership unique constraint, the two policy tables with their constraints and indexes, and the retire trigger with its first function body (it deletes the seat values only; the join request table and the `origin` column do not exist yet, so the function names neither), `policy.MayUse` and `bearerOwnsNamespace` returning the basis (S1 to S3, S6). Not the pin and grant columns. With no rows each answer is as today (I-4). Oracles: `TestMayUse`, `TestDefaultsEqualToday`, `TestSeatRetireDeletesSeatValues`, `TestRetirePathsAreKnown`, `TestRetireTriggerStep1BodyRunsWithoutJoinTables`.
2. **Policy routes, the gates for create (`private`), delete, restore, share and the kinds powers, the self-minted mark, and the CLI.** Usable with an API client and the CLI. "Non-administrators create but do not delete" works here: `create_private` is allowed, `delete` is refused. It lands G1 (without `public`; the answer echoes `private`), G2 to G6, S4, S7 and C2. `public` answers 400 `visibility_unavailable`. The agent gate, the mark (`self_minted` on the authenticator and on the enrollment token) and the refusal of rule 21 land here, with `ownsAsOwner` (rule 12). It changes who may set kinds, so it MUST be reviewed as an access change. Oracles: all of §9 except the `public`, join, visibility-route and console oracles.
3. **The Policy section and the changed dialogs in the home console** (U1 to U5, `GET …/policy/effective`). Usable by a person with no API client. Includes the stale-text fix in U3.
4. **Clients: the CLI refusal texts, the statefs client typed errors and parley's refusal handling** (C1, C3, P2, P3). Parley is another repository; it needs its own change and release. The directory works without it: a refusal reads as a 403 or a 409.
5. **`public`, self-join and the approval flow.** The pin columns (Q34), the move audit columns, `grant.origin`, `statefs_join_request` and its indexes, the second body of the retire function (`CREATE OR REPLACE`: it also deletes the join requests and the join rows of the retired seat), `create_public`, `change_visibility`, `self_join`, the visibility route (G7), M1 and T1, W1 and W2, the join route and the leave route (J1, J5), the approval routes (J6), the expiry sweep (J7), the grant list field (J2, J3), V1 to V4, U6, U7, and the client fields (P1, P4). The direct `none` of Q19 waits for RFC-0039: until it lands, the join table has no `none` row, and an administrator keeps one seat out by a seat value `self_join` refused. It changes who can see a namespace and who can get a grant without an administrator, so it MUST be reviewed as an access change and merged in order with RFC-0039 if that lands (J4, rule 18). The ticket route does not change. Usable after it: an organization makes public channels, and seats join them at once or by approval. Without parley's change (P4) a person joins through the console or the CLI.
6. **Registration and documents:** `PERMISSIONS.md` (D1), the glossary, the ROADMAP row. {unverified: the ROADMAP and the glossary are not in this branch at this commit, so this draft registers nothing.}
7. **v2 powers** (cordon, durability, indexes, scope edit): each is one gate, one default and a new list in the named constraint. Only if an organization asks.

## 11. Consequences

- An administrator can say "everyone creates, only administrators delete" with two settings or one CLI call. It works for every client, because the directory enforces it.
- Owner powers become data, not code. The next owner power is a name, a default and a gate call.
- An owner who is refused cannot clean up. An administrator must delete for it. Thus a seat that makes many namespaces (an agent) leaves many namespaces behind. This is the intended cost of "agents cannot delete", and it grows the trash and the namespace count.
- A refused `create_private` stops agent capture unless a seat value exists (S10). An organization that refuses it MUST set seat values first.
- A rollback of the directory removes the limits (§8).
- The words "private" and "public" get one meaning each in statefs. `private` is today's rule: the owner, administrators, the operator and whoever holds a grant. `public` is a namespace that any seat of the organization can find and join. Parley's "shared" stays a display class of a `private` namespace that has grants.
- The first trigger enters `schema.sql`. Later retire paths need no extra code.
- Join requests are a small approval flow in the directory. It is the base for a later general request flow (§13).
- RFC-0039's resolver must treat an `origin = 'join'` row as a floor (rule 18).
- RFC-0039 Q12 ("can owners set allowed kinds") is answered here by policy, not by a fixed rule: the default stays no, an administrator can say yes for the organization or for one seat, and the agent gate makes the dangerous case explicit.
- No deny rules, no team value, no purge by owners.

## 12. Open questions

All questions are ruled. Each entry has the problem and the decision.

- **Q1. Ruled 2026-12-17.**
  - *Problem:* does "cannot delete" also block trash and restore?
  - *Decision:* yes. The `delete` power covers delete, trash and restore. When it is refused, only an administrator or the operator deletes, trashes or restores. Purge now already needs an administrator.
- **Q2. Ruled 2026-12-17.**
  - *Problem:* is a change of visibility after create governed by the same policy?
  - *Decision:* yes, by its own power `change_visibility`. A change to value X also needs `create_X` (rule 11). Otherwise each create power is a formality.
- **Q3. Ruled 2026-12-17.**
  - *Problem:* does the policy apply to agents the same as to people, and does a `service` seat count as an agent?
  - *Decision:* agents and people follow the same organization values for create, delete, visibility and share. The two kinds powers and `self_join` need a per-seat value for a seat that is not a person. An organization value never applies to them. Any kind but `person` counts, services too.
- **Q4. Ruled 2026-12-17.**
  - *Problem:* does the creator keep the other owner powers when `delete` is refused, and does the policy apply to namespaces that exist before it?
  - *Decision:* yes to both. Ownership stays, and share, cordon, durability, indexes and scope edit work as today (v1 gates only the listed powers). The policy applies to every namespace, old and new (S9).
- **Q5. Ruled 2026-12-17.**
  - *Problem:* is the policy per organization only, or overridable per team (RFC-0039)?
  - *Decision:* organization and seat values now. A team value comes later, in the order seat, team, organization (§13).
- **Q6. Ruled 2026-12-17.** This ruling revises the visibility model.
  - *Problem:* what does "public" mean for access, and is there a third visibility?
  - *Decision:* two values only: `private` and `public`. "Shared" is not a visibility. `private` is the default and today's behavior: the owner, the tenant administrators and the operator reach it, and so does any seat or team that holds a grant. Grants are allowed on `private`. A `private` namespace that has grants is what parley shows as "shared", a display class. `public` is `private`, and any live seat of the organization can join it by itself. Each public namespace has a join mode, `open` (join at once) or `approval` (the join is a request that the owner or an administrator approves), and a join access, `read` or `write`. The default join access is `write`, because the channel is public. Consequences: a third visibility and its create power are dropped; no rule that makes grant writers refuse `private`; existing namespaces are `private`; parley records stay private with no change (§6.6); the approval flow is in the design (rule 20) and the change list (J5, J6).
- **Q7. Ruled 2026-12-17.**
  - *Problem:* should the built-in default of `create_public` be refused?
  - *Decision:* yes. It is refused until an administrator allows it, which is today's behavior. A new organization may be seeded with another value at creation (§6.2).
- **Q8. Ruled 2026-12-17.**
  - *Problem:* is `share` a power in v1?
  - *Decision:* yes. The default is allowed, as today. An administrator can refuse it for the organization or for one seat. Without it, a refused `create_public` is bypassed by granting every seat one by one.
- **Q9. Ruled 2026-12-17. Answered by Q3.** The two kinds powers and `self_join` need a per-seat value for a seat that is not a person. There is no organization-wide "on" for agents.
- **Q10. Ruled 2026-12-17.**
  - *Problem:* can the sponsor of an agent set the agent's seat value?
  - *Decision:* no. Only an administrator with `manage`, or the operator, sets a seat value. A sponsor could otherwise open the kinds powers for its agent and approve through it.
- **Q11. Ruled 2026-12-17.**
  - *Problem:* does the policy apply to applications on their own routes, and to the namespaces that they create?
  - *Decision:* not in v1. An application stays limited by its scopes. When it acts as a seat (`act_as`), the policy of that seat applies. A namespace that an application creates is `private` by default.
- **Q12. Ruled 2026-12-17.**
  - *Problem:* should a rule stop a grant of kinds to one's own seat?
  - *Decision:* no extra rule. It would not close the risk: an owner with `set_allowed_kinds` widens or removes the rules instead. The control is who holds the power (Q3, rule 6), and the event log records each change.
- **Q13. Ruled 2026-12-17.**
  - *Problem:* is prior art needed before a ruling (§3)?
  - *Decision:* no. The shape (per-power value, per-seat override, administrator exempt) is small.
- **Q14. Ruled 2026-12-17.**
  - *Problem:* may an administrator set a value on its own seat?
  - *Decision:* no. Another administrator does it. A value that outlives a demotion is a hidden grant.
- **Q15. Ruled 2026-12-17.**
  - *Problem:* which console section holds the policy?
  - *Decision:* a new admin-only "Policy" section in the home console. The member page links to the values of that seat.
- **Q16. Ruled 2026-12-17.**
  - *Problem:* does the console hide a refused action, or show it?
  - *Decision:* show it disabled, with the reason and the note that an administrator can change it. A hidden action gives a user no way to learn this.
- **Q17. Ruled 2026-12-17.**
  - *Problem:* is a "request" flow needed, where a refused owner asks an administrator to delete or to make public?
  - *Decision:* later. There is no general request flow in v1. The disabled action says to ask an administrator. A later request flow reuses the join-approval flow (rule 20, §13).
- **Q18. Ruled 2026-12-17.**
  - *Problem:* does a seat leave a `public` namespace by itself?
  - *Decision:* yes, in v1. A leave route deletes only the caller's own grant with `origin = 'join'` (rule 19). It also works on a namespace that became `private`.
- **Q19. Ruled 2026-12-17.**
  - *Problem:* can an owner or an administrator keep one seat out of a `public` namespace?
  - *Decision:* a direct grant with access `none` (RFC-0039 Q8) on that namespace blocks that seat's join (rule 16). There is no separate deny list. This needs RFC-0039: `handleGrants` refuses a `none` today (`identity.go:2764`), and the readers would pass a `none` row (`identity.go:4146-4163`). Before RFC-0039 lands, an administrator keeps one seat out with a seat value `self_join` refused.
- **Q20. Ruled 2026-12-17.**
  - *Problem:* may an organization set a default join mode or join access for new `public` namespaces?
  - *Decision:* no organization default in v1. Each public namespace starts with join mode `open` and join access `write`. The owner or an administrator changes it per namespace.
- **Q21. Ruled 2026-12-17. Answered by Q3.** An agent (a seat that is not a person) self-joins only with a per-seat value. There is no organization switch for agents.
- **Q22. Ruled 2026-12-17. Answered by RFC-0039 Q3.** The join is to one namespace only. A seat never adds itself to a team, and there is no team join in this RFC.
- **Q23. Moot after Q6.** Grants are allowed on a private namespace, so no change to `private` removes grants or is refused for them.
- **Q24. Moot after Q6.** There is no third visibility. A create with no visibility makes a `private` namespace, which is today's behavior.
- **Q25. Ruled 2026-12-17.**
  - *Problem:* how does a self-join row live beside a team grant (RFC-0039)?
  - *Decision:* the join is a floor. A grant with `origin = 'join'` never blocks team grants: the seat gets the higher of its join grant and its team result. Only a direct grant that the owner or an administrator set wins whole (RFC-0039 rule 3). RFC-0039's resolver must treat `origin = 'join'` as a floor (rule 18). The ruling wrote `source = 'join'`. The column and the Grant JSON field are `origin`, because RFC-0039 uses `source` on the Grant JSON for `direct` or a team name.
- **Q26. Ruled 2026-12-18.**
  - *Problem:* the agent gate tests the kind of the seat. A person can run an agent on a key of its own seat, and a sponsor with `own` could set kinds on its agent's namespace.
  - *Decision:* both are closed. The two kinds powers apply on the basis `owner` only, never through sponsorship. A key that a person mints for its own seat carries a mark that the gate reads. Such a key counts as a seat that is not a person for the risky powers: the two kinds powers and `self_join` (rule 6, S25).
- **Q27. Ruled 2026-12-18.**
  - *Problem:* a create that loses the display-name race at `labelNamespace` leaves a claimed, unnamed namespace.
  - *Decision:* yes, fix it, as a separate PR before this RFC's build: that path unpins, as `unpinAfterFailedCreate` does (§10 step 0a).
- **Q28. Ruled 2026-12-18.**
  - *Problem:* how are seat values removed when a seat is retired?
  - *Decision:* a database trigger deletes the seat values when `retired_at` is set. From step 5 it also deletes the pending join requests and the join rows (`origin = 'join'`) of the seat. It covers every retire path (five today), including later ones. It is the first trigger in `schema.sql` (§6.2).
- **Q29. Ruled 2026-12-18.**
  - *Problem:* `sponsorAccess` turns a read error into "no access", which is unsafe for the join route.
  - *Decision:* yes, fix it, as a separate PR before this RFC's build: it returns its read error, and every caller answers 500 (§10 step 0b).
- **Q30. Moot after Q6.** Parley records stay private as today. There is no migration.
- **Q31. Ruled 2026-12-18.**
  - *Problem:* may an owner approve a join request when the organization refuses it `share`?
  - *Decision:* no. An owner approves a join request only when `share` is allowed for it. Administrators and the operator always can (rule 20).
- **Q32. Ruled 2026-12-18.**
  - *Problem:* may the sponsor of the owner approve a join request?
  - *Decision:* no. Only the owner on the strict owner basis (`ownsAsOwner`), an administrator with `manage` and the operator decide. Every refusal is 404 (rule 20, J6).
- **Q33. Ruled 2026-12-18.**
  - *Problem:* how long does a pending join request live?
  - *Decision:* 7 days after it is made or refreshed. A sweep deletes the expired rows, on the sweeper-lock holder (rule 20, J7). Readers also ignore an expired row.
- **Q34. Ruled 2026-12-18.**
  - *Problem:* when do the pin columns land?
  - *Decision:* `visibility`, `join_mode` and `join_access` land with step 5 (§10), with the join request table and the `origin` column.
- **Q35. Ruled 2026-12-18.**
  - *Problem:* an administrator's self-minted key, or an `act_as` token of an application, passes the administrator test and could write a seat value that turns on a risky power.
  - *Decision:* for now the policy routes refuse a token that is self-minted, or that carries an actor, when it writes (`PUT` or `DELETE`) a value for `set_allowed_kinds`, `set_grant_kinds` or `self_join` (rule 21). It is documented in `PERMISSIONS.md` and the CLI text. Parked, for a later RFC (§13): an application that controls many tenants and acts as their administrators when the calling OAuth client is bound to that application.
- **Q36. Ruled 2026-12-18.**
  - *Problem:* a person can give an agent its password.
  - *Decision:* the self-minted mark does not cover a password sign-in. This is a stated limit, in §8 Security 25.
- **Q37. Ruled 2026-12-18.**
  - *Problem:* a refused `share` is bypassed by a `public` namespace with open join.
  - *Decision:* making a namespace `public`, at create or by a change to `public`, needs `create_public` and `share` for the caller (rules 9 and 11). A change to `private` needs only `change_visibility`.

## 13. Future work

- A team value, with the order seat, team, organization — tracked in RFC-0039; revisit when an organization needs one value for a group of seats and teams exist.
- The v2 powers (cordon, durability, indexes, scope edit) — revisit when an organization asks for one.
- A general "request" flow for a refused action (delete, make public), which sends a note to an administrator — it reuses the join-approval flow (rule 20); revisit with the plugin and approval work.
- A notice to the owner and to administrators when a join request is made (a mail, a Slack message, a console badge that pushes). In v1 the requests show in the console list only.
- The join-request lifetime: 7 days in v1, a constant (Q33). Revisit if owners miss requests: a per-namespace or per-organization value, and a cooldown after a denial (v1 has none).
- A per-organization default join mode and join access for new public namespaces (Q20) — revisit if administrators repeat the same change often.
- Approval of a join request by the sponsor of the owner — refused in v1 (Q32).
- A per-organization default for new seats (a value written at seat creation) — revisit if administrators repeat the same seat value often.
- **Parked: an application that controls many tenants and acts as their administrators (`act_as`).** Today rule 21 refuses every `act_as` token, and every self-minted key, when it writes a value for `set_allowed_kinds`, `set_grant_kinds` or `self_join`. This is the safe default, and it is a limit. The case that it blocks: an organization-management application (a platform that runs many tenancies) uses RFC-0019 `act_as` to act as the administrator of each tenant, and wants to set the risky values itself. A later RFC should decide when this is safe. The input that it needs: the calling OAuth client is bound to the application, and the binding is a fact that the directory can read (so the token proves which client called). The questions for that RFC: which tenants the application controls; whether the application may set the three risky powers or only a named subset; whether a human administrator of the tenant must confirm; and how the event log names the application and the client. Until then, a human administrator signs in to the console, or uses a key that another administrator minted for it.
- A quota on the number of namespaces a seat may own — separate RFC; the policy gives no count limit.
- A policy list in the operator console as a read-only view — revisit with operator-plane work.
- Parley deriving its `shared` and `private` display class from `visibility` and the grants — a parley change, after step 5.
