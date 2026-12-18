# RFC-0040 — Organization policy for owner powers

- **Decision:** Proposal 2026-12-17. Nothing is ruled. Every section is a recommendation. One direction is applied from 2026-12-17: `private` means a namespace with no seat grants and no team grants.
- **Build:** ⬜ not started
- **Series:** cluster
- **Parent:** [RFC-0011](RFC-0011-identity-model.md) (identities, seats, ownership, capabilities)
- **Depends on:** [RFC-0035](RFC-0035-allowed-kinds.md) (allowed kinds; its rule "an owner cannot set them" becomes the built-in default of two powers here)
- **Related:** [PERMISSIONS.md](../../cluster/PERMISSIONS.md), [RFC-0019](RFC-0019-applications-and-application-keys.md) (applications, `act_as`), [RFC-0034](RFC-0034-sponsored-credentials-for-identity-provider-sessions.md) (sponsored credentials). RFC-0039 (teams) is a sibling draft on another branch, so it has no link here. This RFC does not depend on it. It answers Q12 of RFC-0039 by policy (§5, §12 Q5). RFC-0031 (accounts, sign-up and tenancy) defines the organization. Its text is not in this repository at this commit.
- **Verified against `main` at `e5f6398`.** The parley citations are against parley `origin/main` at `c6bf5e4`, read only.

## Summary

**Problem.** An organization cannot say what a non-administrator seat may do with the namespaces that the seat owns. Today every seat with the `write` capability can create a namespace, and its owner can delete it. An organization may want "everyone can start a channel, only administrators can delete one". It may also want to refuse some seats the right to make a channel visible to the whole organization, or the right to share one at all. The only way to say this today is to give nobody `write`.

**Proposal.** An organization policy is a small closed set of *owner powers*. Each power is *allowed* or *refused* for the non-administrator seats of the organization. An administrator with `manage` sets the value of each power for the organization. The same administrator can set a value for one power on one seat. That seat value replaces the organization value for that power, whole. It can give more or less. One resolver answers "may seat S use power P": operator and administrator first (always yes), then the seat value, then the organization value, then the built-in default. The built-in default of each power is what the code does today. A directory with no policy rows behaves exactly as now.

**Safety.** Two powers are refused for every owner today: set the allowed kinds of a namespace, and set the kinds of a grant. The reason is on record: an agent owns every namespace it makes. If an owner could set the rules, an agent could put a gated kind (for example `post.decision`) on its own namespace and grant it to itself. It could then approve its own steps. This RFC keeps both powers refused by default. It recommends that these two powers can never be turned on for agent seats by the organization value alone. An administrator must set a per-seat value for each agent seat. §6.3 rule 6 and §8 state what the administrator accepts.

**Findings that change the request.** Statefs has no "channel" and no "public" or "private" channel (§1). A parley channel is one namespace. Parley's `private` and `shared` are display labels, "never an access rule". Every namespace today needs a grant for a seat that does not own it, and every owner can write grants: so every namespace is, in the access sense, `shared`. The smallest honest design adds two pin columns: `visibility` and `join_access`. `visibility` has three values:

- `private` — no seat grants and no team grants. Only the owner, the sponsor of the owner (by today's sponsorship rule), the tenant administrators and the operator reach it. Every path that writes a grant refuses it.
- `shared` — grants and team grants are allowed. This is today's behavior. It is the default of every existing namespace and of a new one.
- `public` — `shared`, and also every live seat of the organization can see it and can give itself access by one new route, the self-join. The route writes an ordinary grant.

The policy gates who may create each value, who may change it, who may share, and which seats may join.

**Self-join.** A namespace can be `public`. A seat of the organization can then give itself access to that one namespace, `read` by default, without an administrator. This is a grant on one namespace. It is not team membership. It never lowers access that the seat has and never writes over a direct grant (§6.3 rules 16 to 19). Agent seats cannot self-join without a seat value.

**Cost.** Two new tables, one trigger, five new columns (two on the pin, one on the grant, two on the move audit row). One resolver. 24 enforcement and change paths in the directory (§6.5), among them the join route, 2 grant writers that refuse a `private` namespace, and 4 readers of the new column. New routes and one console page. A policy change applies at the next request, not at the next ticket, because no ticket carries it.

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
- Parley creates by display name. It sends no namespace ID, so the directory makes the ID. A duplicate name is not found at the reuse check (`reuseExistingNamespace` answers only for a chosen ID, `namespaces.go:618-623`). It shows at `labelNamespace` (`namespaces.go:411`, called at `:551`), after the pin and the claim exist. The refusal there answers 409 and returns with no unpin (`namespaces.go:551-554`). The namespace stays: claimed, scoped, usable and unnamed. Parley then reads the 409 as "the name is taken" and finds the existing one (parley `statefs.go:102-120`). This leftover exists today. It matters here, because an owner whose `delete` is refused cannot remove it (§6.3 rule 9).
- Parley makes other namespaces the same way. An agent session record is `kind: conversation, mode: agent`, class `[private, session]` (parley `pkg/naming/class.go:62-66`, `pkg/capture/push.go:334`). An agent record is class `[private, agent]`. These are namespaces that agent seats create on every session. Capture fails the push when the create fails: `push: open conversation: …` (parley `push.go:334-337`). The class is a display label. Today these records have no extra protection: the owner can grant on them. The only grant call in parley is the user command `parley grant` (parley `shared.go:1621`).
- Parley deletes a channel with `DeleteConversation`, which calls `DeleteNamespace` (parley `pkg/plugin/delete.go:26-47`; statefs client `client/client.go:1236`, `client/trash.go:79`). That is `DELETE /api/v1/cluster/namespaces/{ns}`. Parley reads a 403 as "this identity does not own it with the own capability" (parley `delete.go:18-20`, the call at `:47`). A second caller is the conformance cleanup (parley `pkg/plugin/cleanup.go:65`). Its refusal text says "manage capability" (`cleanup.go:75`).

*What public and private mean today*

- No public or private concept exists in statefs. Access to a namespace is by owner, grant, sponsorship or administrator. `namespaceNeedsGrant` is the rule (`cluster/pkg/api/identity.go:3966`): a seat needs a grant unless it owns the namespace, or the namespace has no owner and no creator (an operator-made pin). That pin is "tenant-wide" (`docs/cluster/PERMISSIONS.md:96`, `:439`). The listings use the same test in SQL (`cluster/pkg/postgres/nsclasses.go:127-141`, `cluster/pkg/postgres/scopes.go:292-299`).
- Parley's `private` and `shared` are classes in the scope. The code says "A class is a DISPLAY group, never an access rule: grants alone decide who reads a namespace" (parley `pkg/naming/class.go:5-10`).
- Thus every namespace that a seat makes today is `shared` in the sense of this RFC: the owner can grant on it, and nobody else reaches it without a grant. A "public channel" does not exist, and a namespace that refuses all grants does not exist. A non-administrator cannot make a tenant-wide namespace. Only a caller with no seat can: the operator, or a break-glass bearer that names `?tenant=` (`stampOwnership`, `namespaces.go:347-383`, `IdentityFromClaims` answers "no identity" for it, `cluster/pkg/auth/identity.go:203-227`). Both leave a pin with no owner and no creator.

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
- `person`, `service` and `agent` are the kind of the seat. A person can mint a key for its own seat (`cluster/pkg/api/sponsors.go:38-41`), and the token carries the kind of the seat (`identity.go:3384`). A program that runs on a key of a `person` seat is a `person` for every kind test. The directory cannot tell it apart.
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
- **visibility** — a property of a namespace, one of three values. `private`: no seat grants and no team grants; only the owner, the sponsor of the owner, administrators and the operator reach it. `shared`: grants and team grants are allowed; today's behavior; the default. `public`: `shared`, and every live seat of the organization may see it and give itself access by a self-join. It is new. `public` alone gives no read and no write.
- **self-join** — the act of a seat that gives itself a grant on one `public` namespace. The grant has the access in the namespace's `join_access`. The row is marked `source = 'join'`. It is not team membership.
- **join access** — `read` or `write`: the access that a self-join gives on one `public` namespace. Default `read`.
- **basis** — why a caller passed the lifecycle gate: `operator`, `admin`, `owner` or `sponsor`. It is new in the code (§6.3).

## 2. Goals and non-goals

**Goals**

- An administrator with `manage` can set, for the organization, a value for each owner power in the v1 list (§6.2).
- The same administrator can set a value for one power on one seat. It wins whole over the organization value, for that power only.
- "Non-administrators create, but do not delete" is one setting, and it works on the first delivery step (§10 step 2).
- The organization can refuse the creation of each visibility (`private`, `shared`, `public`) on its own.
- A `private` namespace takes no grant by any path.
- The built-in default of every power equals today's behavior. A directory with no policy rows behaves as now.
- One resolver answers every "may this seat use this power". Each route that needs it calls it (§6.5). A route that does not is a defect (I-6).
- The two kinds powers cannot be turned on for agent seats by accident.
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

### Option C — A per-organization policy in the directory, enforced at the routes (recommended)

Two tables: the organization values and the seat values. One resolver. Each route that creates, deletes or lets the owner use a power calls it, after the existing checks.

- **For:** one rule for every client. Defaults equal today's behavior. A seat value gives the per-seat exception that the requirement asks for. The resolver is small and testable. The code already has the right seam: one lifecycle gate (`bearerOwnsNamespace`) and one delete rule (`mayDeleteNamespace`).
- **Against:** every route must call it. A missed route is a bypass. §6.5 lists every path, and an oracle walks the route table.
- **Cost:** two tables, one trigger, five new columns, one resolver, 24 enforcement paths, new routes and a console page.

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
| Route changes | none | none | 24 paths | many | 24 paths |

### Prior art

Not researched in this draft. {unverified: how other chat and storage systems separate "create", "delete" and "make public" at organization level, and how they rank a per-user value against an organization value.} Q13 asks if it is needed before a ruling.

## 4. Decision

**Recommendation.** Option C. An organization policy of owner powers, with a seat value per power. One resolver in the directory: operator and administrator first, then the seat value, then the organization value, then the built-in default. The built-in default of each power is today's behavior. The two kinds powers are refused for agent seats unless a seat value exists. A new `visibility` column gives "private" and "public" a meaning: `private` takes no grant, `shared` is today, `public` is `shared` plus a self-join by every live seat of the organization. Not ruled. See §12.

## 5. Rationale

The requirement has two halves that look different and are one mechanism.

- *Limit what owners do today:* create, delete, share. The default is "allowed". The policy subtracts.
- *Open what owners cannot do today:* make a namespace public, change visibility, set kinds. The default is "refused". The policy adds.

Both are "an owner power with a default and an override". One table shape and one resolver serve both. The route code already has one place where owner, sponsor and administrator are told apart (`bearerOwnsNamespace`). The only new fact is the *basis* of the pass. If the basis is `owner` or `sponsor`, the policy applies. If it is `admin` or `operator`, it does not. This keeps rule 1 simple: administrators are never limited, so an administrator cannot lock itself out.

**Why the seat value wins whole.** The shape is the same as the grant precedence ruled for teams: the most specific setting wins, for its own power. A power has one boolean value, so "whole" and "per field" are the same. An override for `delete` says nothing about `create_private`. That is why overrides are per power and not per policy.

**Why the kinds powers need more than a value.** The risk is in the file header of `allowedkinds.go:1-9`: an agent owns what it makes, so an owner who could set the rules could give itself each kind. The code shows what that means. A new namespace has no rules, and a namespace with no rules gives a ticket no limit (`ticketKinds`, `allowedkinds.go:192-202`). So an owner already writes any kind on a namespace that has no rules. The owner gains nothing by setting rules on it. The real risk is on a namespace where an administrator set rules: for example `post.decision` in `by_grant`, so that only a granted seat writes it. An owner who may set the rules can then widen them (`PUT` with `everyone: [post.decision]`) or remove them (`DELETE`, `allowedkinds.go:33-62`). Either act ends the limit that the administrator set. If a person must approve a gated step by a `post.decision` row, an agent that owns the namespace could then write that row itself. The damage is limited to namespaces that the agent owns and namespaces where it may grant. It cannot touch the rules of a namespace that it does not own. Thus a gate that matters must live on a namespace that an administrator or a person owns. But an organization that turns the power on for "all seats" would turn it on for agents, and nobody would notice. The recommendation closes this: an organization value cannot turn on the two kinds powers for a seat whose kind is not `person`. The administrator must write a seat value for that agent seat. This is a deliberate act with a name on it, in the log. The gate tests the kind of the seat. It cannot see what runs on a key (§6.3 rule 6, §8 Security 4).

**Why a new `visibility` column and not the scope.** The scope is a blob that the owner writes (`PATCH …/{ns}` accepts any key, `namespaces.go:1178`). The directory must not read access from it. The code says the pin column is the wall, not the scope (`namespaces.go:279-285`). A pin column that only the directory writes is safe. It also gives "private" and "public" one definition in code, which today does not exist.

**Why `private` is a rule on grants and not a rule on the ticket route.** `private` says what may be written: no grant. It does not need a new check at the ticket route. Today a seat that is neither owner, sponsor nor administrator reaches a namespace only through a grant (`namespaceNeedsGrant`, `identity.go:3966`). If no grant can exist, no such seat can reach it. One exception is a namespace that has no owner and no creator: it is tenant-wide and needs no grant. `private` would not narrow it, so it is refused there (§6.3 rule 11). The guard sits in the SQL of the grant writers (`grantPin`, `postgres/identity.go:1034-1044`), which already takes a share lock of the pin. A change to `private` takes the pin `FOR UPDATE`, so a grant and a change to `private` cannot race (§6.4).

**Why `public` gives no access by itself, and a join writes a grant.** The first idea was to reuse the operator-made pin, which every seat can read and write because `namespaceNeedsGrant` answers "no" for it (`identity.go:3966-3985`). Rejected: it would change the ticket route and every reader of access for every namespace, and a seat could not leave. With a self-join that writes an ordinary grant, the ticket route, the member and the grant readers do not change. The ticket route does not read `visibility`. The access is visible in the grants list, with its `source`. An administrator can revoke it. It is the same access that parley already needs: a seat reads a channel only after it holds a grant (parley `pkg/plugin/shared.go:347-349`). `public` changes only who may *see* the namespace and who may *ask* for the grant. Whether the join gives `write` is a per-namespace value (`join_access`, §12 Q6).

**Assumptions that change the answer.**

- If "public" in the requirement means only a label in the console list, with no access change, the join route and the readers of `public` (§6.5 V1 to V4, J1) are not needed. The policy then gates a scope label that has no security value, and the powers `create_public` and `self_join` drop out. `private` still needs its grant guard. Q6.
- If an organization needs one value for a group of seats, a team value is needed (§13).
- If a refused owner needs a "request deletion" flow, that is a separate feature (§13).

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** A seat asks to do something with a namespace that it owns, or to make a new one. The directory first checks the old rules. Then it asks the policy: administrators always pass; for other seats the seat value, then the organization value, then the built-in default decide. A namespace also has a visibility. `private` takes no grant at all.

```mermaid
flowchart LR
  who["a seat asks:<br/>create, delete,<br/>make public, set kinds..."] --> old{"the old checks:<br/>wall, capability,<br/>owner or sponsor"}
  old --> pol{"the policy:<br/>administrator passes;<br/>else seat value,<br/>else organization value,<br/>else today's default"}
  pol -->|allowed| do["the route does its work<br/>(a grant writer also asks:<br/>is the namespace private?)"]
  pol -->|refused| no["403 with a code<br/>and the power's name"]
```

Not shown: the operator, who is never asked, and the ticket path, which the policy does not touch.

**C1 — context.** The actors around the directory.

```mermaid
flowchart TB
  admin["organization administrator<br/>(admin seat with manage)"] -->|"sets values for the organization<br/>and for one seat"| home["home console"]
  owner["non-administrator seat<br/>(person or agent)"] -->|"creates, deletes, shares"| home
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
  ui["home console<br/>[new] Policy page, seat override<br/>[changed] create dialog, Delete button,<br/>kinds editor, grant dialog"] --> api["directory API<br/>[new] /api/v1/tenant/policy routes<br/>[new] namespaces/{ns}/visibility<br/>[new] join route<br/>[changed] gates and grant writers (6.5)"]
  cli["CLI and parley<br/>[changed] refusal texts, visibility on create"] --> api
  api --> res["[new] policy resolver<br/>MayUse(seat, power)"]
  res --> db[("directory database<br/>[new] statefs_tenant_policy<br/>[new] statefs_seat_policy<br/>[new] pin.visibility, pin.join_access<br/>[new] grant.source")]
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
  join["POST .../join<br/>J1 [new]: self_join, then<br/>one grant row, never lowers"] --> R
  R["policy.MayUse<br/>(pure Go, table-tested)"] --- S["store: one query<br/>tenant rows + seat rows"]
  S --- DB[("statefs_tenant_policy<br/>statefs_seat_policy")]
  w["grant writers: UpsertGrant,<br/>UpsertGrantKinds, join insert,<br/>move re-insert<br/>[changed] refuse a private pin"] --- DB2[("pin.visibility")]
  rd["metaVisibleTo, FindByScope,<br/>tenantNamespaceBase<br/>[changed] show a public pin"] --- DB2
```

Not shown: the policy routes themselves (§6.3) and the v2 powers (§6.2), which would add gates on the same resolver. The ticket route does not appear: it reads grants as before and does not read `visibility`.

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
  H->>P: MayUse(seat, create_public)
  P->>S: tenant rows and seat rows (one query)
  S-->>P: org: create_public=refused - seat: none
  Note over P: not operator, not admin - no seat value -<br/>org value refused
  P-->>H: refused, source org
  H-->>C: 403 {error, code owner_power_refused, power create_public}
  Note over H: router.Resolve was not called: no pin, nothing to unpin
```

Same path when the value is allowed: `MayUse` answers allowed, and the handler goes on to `router.Resolve`, `stampOwnership` and the scope write. The claim stamps `visibility` in the same statement as the owner (§6.2). If the display name is taken, the handler answers 409 before it asks the policy, so a refused power never hides a name conflict (§6.3 rule 9).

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

**C4 — code: a grant on a private namespace.**

```mermaid
sequenceDiagram
  participant C as caller (owner)
  participant H as handleGrants
  participant P as policy.MayUse
  participant S as store (grantPin)
  C->>H: POST /api/v1/tenant/grants {username, namespace: notes, access: read}
  H->>H: kinds check, ownsNamespace, capability check
  H->>P: MayUse(seat, share)
  P-->>H: allowed
  H->>S: UpsertGrant (INSERT ... SELECT FROM grantPin, pin FOR SHARE)
  Note over S: pin is private: the SELECT returns no row
  S-->>H: ErrNamespacePrivate (read once to tell it from "not pinned")
  H-->>C: 409 {error, code namespace_private}
```

The same guard stops the join insert, the move re-insert and each team grant writer. A caller that does not own the namespace never reaches it: the ownership check answers first.

### 6.2 Data and formats

**The closed list of powers.** The list is a Go constant, not a table. A value in the tables that is not in the list is refused by a named CHECK.

| Power | Meaning | Built-in default (today) | In v1 |
|---|---|---|---|
| `create_private` | create a namespace with visibility `private` (no grants ever, unless an administrator changes it) | allowed. It only narrows: no new reach. Without it parley's session records (§6.6) would fail on a default directory | yes |
| `create_shared` | create a namespace with visibility `shared` (all creation today) | allowed | yes |
| `create_public` | create a namespace with visibility `public` | refused (a non-administrator cannot make a tenant-wide namespace today) | yes (from step 5) |
| `delete` | move an owned namespace to the trash, and restore it | allowed | yes |
| `change_visibility` | change the visibility or the `join_access` of an owned namespace | refused (the property does not exist today) | yes |
| `set_allowed_kinds` | set or remove the allowed kinds of an owned namespace | refused (RFC-0035) | yes |
| `set_grant_kinds` | set `kinds` on a grant on an owned namespace | refused (RFC-0035) | yes |
| `share` | grant and revoke access on an owned namespace that is not `private` | allowed | yes (recommended; Q8) |
| `self_join` | the seat gives itself access to a `public` namespace (§6.3 rules 16 to 19). It is a power of the *joining* seat, not of the owner | allowed for a `person` seat; refused for any other kind unless a seat value exists. No namespace is `public` today, so this changes nothing today | yes (from step 5) |
| `cordon` | freeze and thaw writes | allowed | v2 |
| `durability` | set the durability floor | allowed | v2 |
| `indexes` | declare, add, drop, rebuild indexes | allowed | v2 |
| `scope_edit` | change the labels of the scope | allowed | v2 |

Why these are in v1: they are the powers in the requirement, plus `share`. Without `share` an owner can give every seat in the organization a grant, one by one. That makes a namespace as open as a public one while `create_public` is refused. The v2 powers change cost and availability, not who sees the data. They use the same gate (`bearerOwnsNamespace`) and can be added without a format change: a new name in the closed list, a gate call, a default, and a new list in the named constraint. Not in the list at all: purge now (already administrator-only), move between groups and between tenants (operator console only, `server.go:340-346`), and the member management routes (administrator only).

**Tables (sketch, not run).**

```sql
-- sketch, not run
-- A pin has a visibility. Every existing pin is shared: the value of today's access rule.
ALTER TABLE statefs_cluster_namespace_pin
    ADD COLUMN IF NOT EXISTS visibility TEXT NOT NULL DEFAULT 'shared';
ALTER TABLE statefs_cluster_namespace_pin
    ADD COLUMN IF NOT EXISTS join_access TEXT NOT NULL DEFAULT 'read';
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
            CHECK (visibility IN ('private', 'shared', 'public'));
    END IF;
END $$;
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_pin_join_access_values'
           AND conrelid = 'statefs_cluster_namespace_pin'::regclass
    ) THEN
        ALTER TABLE statefs_cluster_namespace_pin ADD CONSTRAINT statefs_pin_join_access_values
            CHECK (join_access IN ('read', 'write') AND (visibility = 'public' OR join_access = 'read'));
    END IF;
END $$;

-- A grant says where it came from. 'direct' is every grant that exists today, and every
-- grant that an owner or an administrator writes. 'join' is a self-join row.
ALTER TABLE statefs_grant ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT 'direct';
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'statefs_grant_source_values'
           AND conrelid = 'statefs_grant'::regclass
    ) THEN
        ALTER TABLE statefs_grant ADD CONSTRAINT statefs_grant_source_values
            CHECK (source IN ('direct', 'join'));
    END IF;
END $$;

-- The tenant move audit row keeps the visibility, so a reversal can restore it
-- (statefs_namespace_move, schema.sql:631-648, has no such column today).
-- NULL = a row written before this RFC: a reversal restores shared and read.
ALTER TABLE statefs_namespace_move ADD COLUMN IF NOT EXISTS visibility_before  TEXT;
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

-- The value of one power for one seat. No row = no override.
-- The pair (id, tenant_id) on statefs_membership must be unique so the pair can be a
-- foreign key (a DO $$ block that checks pg_constraint first, as schema.sql:384-395).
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
            CHECK (power IN ('create_private', 'create_shared', 'create_public', 'delete',
                             'change_visibility', 'set_allowed_kinds', 'set_grant_kinds',
                             'share', 'self_join'));
    END IF;
END $$;
-- (the same block for statefs_seat_policy, name statefs_seat_policy_power_values)

-- A seat that is retired loses its seat values. Retire is an UPDATE of retired_at,
-- not a delete, so the foreign key never fires.
CREATE OR REPLACE FUNCTION statefs_seat_policy_on_retire() RETURNS trigger AS $$
BEGIN
    DELETE FROM statefs_seat_policy WHERE membership_id = NEW.id;
    RETURN NEW;
END $$ LANGUAGE plpgsql;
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

- **Defaults.** No row means the built-in default. A directory with the schema changes and no rows behaves as now (I-4). `visibility` has default `shared` and `join_access` has default `read`, so each pin that exists is `shared` and nobody can self-join it.
- **Storing the same value as the default.** An administrator can store `delete = allowed`. The row stays if a later version changes the default. This is intended: an explicit value is a decision.
- **Tenant wall in the database.** The composite foreign key keeps a seat value inside the tenant of the seat. The route takes the tenant from the token (or from `?tenant=` for the operator).
- **Cascade and retire.** Removing a seat deletes its seat values (`RemoveMembership`, `cluster/pkg/postgres/identity.go:673`, by the foreign key). Removing a tenant deletes both tables' rows. Retiring a seat does not delete the membership row, so the foreign key does not fire. The seat keeps `retired_at` and a later re-seat clears `retired_at` on the same row (`postgres/accounts.go:667`, `postgres/jwtclaims.go:205`). Without a rule, the old values would come back with the seat, and nobody would know. The trigger above deletes the seat values at the moment of retire, whichever path retires. The paths that exist now are: leave (`postgres/accounts.go:365`), retire of the seats of a sponsor (`postgres/sponsors.go:222`), retire of the seats of a lapsed invitation (`postgres/invitations.go:486`) and loss of a claim mapping (`postgres/jwtclaims.go:238`). A trigger covers the bulk `UPDATE` of three of them and every path that a later change adds. It is the first trigger in `schema.sql`. Q28 asks for the other choice: one explicit `DELETE` in each of the four paths.
- **`visibility` and `join_access` written by the claim.** `ClaimNamespace` (`postgres/identity.go:1409`) takes `visibility` and `join_access` and writes them with tenant, owner and creator in the one statement. The claim is the only writer at birth. A later change goes through the new route (§6.3). `visibility` is never written through the scope. A pin that an operator makes with no owner is `shared`.
- **`source` of a grant.** `UpsertGrant` (`postgres/identity.go:1010-1030`) and `UpsertGrantKinds` (`postgres/allowedkinds.go:96-112`) set `source = 'direct'` on conflict. A deliberate grant by an owner or an administrator on a self-join row turns it into a direct grant: it then replaces team grants as any direct grant does (§6.3 rule 19). Only the join insert writes `'join'`. `created_by` is not used to find a self-join. `UpsertGrant` keeps `created_by` on conflict (`postgres/identity.go:1021-1025`). An administrator can grant to its own seat, so `created_by` equal to the seat does not prove a join. The tenant move re-insert does not write it (`namespacemove.go:802`), and `ListGrants` does not return it (`postgres/identity.go:1092-1098`).
- **Moving a namespace to another tenant.** `public` means "joinable by the organization that owns it". After a move it would mean another organization's seats. Thus the move sets `public` to `shared` and `join_access` to `read` in the same transaction, next to the grant deletion (`cluster/pkg/postgres/namespacemove.go:717`). A `private` pin stays `private`. The audit row keeps `visibility_before` and `join_access_before`, and the reversal restores them (`namespacemove.go:1074`) before it re-inserts the grants of `grants_before`. The re-insert (`namespacemove.go:802`) carries the guard of rule 15: it writes no grant on a `private` pin. A batch that would do so fails whole: a batch is all or nothing (`namespacemove.go:704-712`). A move between node groups keeps the visibility (RFC-0036; same tenant).
- **Migration.** `ADD COLUMN IF NOT EXISTS`, `CREATE TABLE IF NOT EXISTS` and `DO $$` blocks for each named constraint and the trigger, as the retention column does (`schema.sql:938-946`). No data change.
- **Rollback.** A directory without this RFC ignores the tables, the trigger and the columns. Creation and delete then work as today: all allowed. A `private` namespace then takes grants again, because the old code does not read `visibility`: the owner can grant on it. A `public` namespace is treated as `shared`: it is no longer listed to seats without a grant, and nobody can self-join. Grants that a self-join wrote stay, as ordinary grants. A refused power becomes allowed after a rollback, because the old code does not read the policy. §8 states this as an operational fact.

### 6.3 Ports and contracts (normative)

**The resolver.** `MayUse(ctx, seat, power) (allowed bool, source string, err error)`. Input: the acting seat (`MembershipID`, `TenantID`, `IsAdmin`, `Caps`, `Kind`) and a power. Output: the answer and its source (`operator`, `admin`, `seat`, `organization`, `agent-gate`, `default`). It reads the tenant rows and the seat rows in one query.

1. **Operator and administrator pass.** The operator MUST be allowed, for every power. The operator is every caller with no seat: no claims, the cluster credential, and a break-glass bearer (`IdentityFromClaims` answers `ok=false`). An administrator MUST be allowed too: an admin seat whose token holds `manage`, or an admin seat with a token that has no caps list. The resolver MUST NOT read the tables for them. The policy never limits them. A break-glass bearer that names `?tenant=` makes a tenant-wide pin (`stampOwnership`). This is the same as the operator, so the sentence "only the operator can" in §1 means "only a caller with no seat".
2. **The caller asks only after the old checks.** The route MUST pass the existing wall, capability and ownership checks first. A policy value of `allowed` removes only the role refusal of that power. It never removes the tenant wall, the capability (`write`, `own`, `read`), the ownership test, the trash checks, or the check that a grant is at most what the credential holds.
3. **The subject is the acting seat.** For a sponsor acting as the owner of its sponsored seat, the subject is the sponsor. The sponsor's seat values and the organization value apply. The values of the sponsored seat do not. For `act_as`, the subject is the seat that the token names. The application is not asked and does not change the answer (D-A12). A seat narrowed to a token without `manage` is a non-administrator. A token with no caps list (a pre-capability token) has the subject `MembershipID`. It is an administrator if `IsAdmin`. Otherwise it is a non-administrator, and the basis is `owner`: this holds both when the seat is the owner and when the pin has no owner (`namespaces.go:299-303`), so the policy applies there too.
4. **A seat value wins whole.** If a seat value exists for the power, it is the answer, whether it gives more or less than the organization value. The organization value is not read.
5. **Else the organization value.** If an organization row exists for the power, it is the answer.
6. **The agent gate (recommended; Q9).** For `set_allowed_kinds`, `set_grant_kinds` and `self_join`, if the seat kind is not `person` and no seat value exists, the answer is *refused*, whatever the organization value is. The source is `agent-gate`. Thus the organization value for these three powers applies to person seats only. For an agent or a service seat, an administrator MUST write a seat value to turn the power on. **The limit of this gate:** it tests the `kind` of the seat. It does not test what runs. A person can mint a key for its own seat (`sponsors.go:38-41`), the token carries the kind `person` (`identity.go:3384`), and an agent that runs on that key is a `person` for the gate. The sponsor of an agent is a person seat. A sponsor with `own` can set kinds on a namespace that its agent owns, and can grant them to the agent: the subject is the person (rule 3), the gate passes, and the log names the person. This RFC accepts that: it is a person who decides, with a name in the log. Q26 asks whether the kinds powers should apply on the basis `owner` only, not `sponsor`.
7. **Else the built-in default** of §6.2.
8. **A read error refuses.** If the query fails, the resolver returns an error. The route MUST answer 500 and MUST NOT proceed. The existing pattern is `ticketKinds` ("a ticket with no list allows everything", `allowedkinds.go:191`).
9. **Create asks before placement.** `handleNamespaceCreate` MUST run these steps in this order: the reuse check (`reuseExistingNamespace`), the name wall, the chosen-ID wall, a **display-name check**, the policy, then `router.Resolve`. The display-name check is a new read: is the display name taken in the tenant (`uq_pin_tenant_display_name`, `schema.sql:364`)? If so, the route answers the same 409 that `labelNamespace` gives today, and the policy is not asked. Reason: parley creates by display name and sends no ID, so `reuseExistingNamespace` never answers for it (`namespaces.go:618-623`). Today a duplicate name is found only at `labelNamespace` (`namespaces.go:551`), after the pin and the claim. With `create_private` or `create_shared` refused, parley would get 403 and not 409. `Open` returns that error (parley `statefs.go:103`) and does not look for the existing namespace. Then a re-open or a resume fails (parley `push.go:334-337`). The power is `create_<visibility>` for the visibility of the request. If the request has no `visibility`, the visibility is `shared` when the seat may use `create_shared`, else `private` when the seat may use `create_private`, else the route answers 403 with power `create_shared` (Q24). A `visibility` that is not one of the three values is 400. `visibility: public` before delivery step 5 is 400, code `visibility_unavailable`: the directory never makes a namespace of another visibility than the one asked. The answer carries the `visibility` that the directory set. A create that answers "existing" by a chosen ID never asks: it makes no namespace. **The leftover that exists today:** a race on the display name (two creates with one name at once) passes the new check. The loser still stops at `labelNamespace` with a 409 and leaves a claimed, scoped, unnamed namespace. The 409 path returns with no unpin (`namespaces.go:551-554`). An owner whose `delete` is refused cannot remove it. The new check closes the common case. The race stays open in v1, and an administrator can delete the leftover. Q27 asks to unpin on that path (`unpinAfterFailedCreate`, `appnamespaces.go:273`), as the claim failure does.
10. **Delete and restore share one power.** `mayDeleteNamespace` MUST ask for `delete` when the basis is `owner` or `sponsor`. It MUST NOT ask when the basis is `operator` or `admin`. The same call covers restore (`trash.go:325`). Purge now and the sweep MUST NOT ask.
11. **Visibility change.** The route sets one of the three values. A change to value X needs `change_visibility` and also `create_X`. A route that sets a value MUST NOT be cheaper than a create of that value. Without this, the owner makes a `shared` namespace and then makes it `public`. Two more refusals apply to a change to `private`, whoever asks (an administrator too): 409 `grants_exist` while any seat grant or team grant exists on the namespace (Q23), and 409 `no_owner` on a pin with no owner, because a tenant-wide pin needs no grant (`namespaceNeedsGrant`) and `private` would not narrow it. The check and the update MUST run in one transaction that holds the pin `FOR UPDATE` (§6.4). A change to `public` before step 5 is 400 `visibility_unavailable`. A change away from `public` ends new joins at once. The self-join rows stay as grants (rule 20).
12. **Kinds powers on an owned namespace.** `kindRulesPlane` and `mayGrantKinds` MUST first run the existing administrator check. If it passes, they proceed as today. If it fails, they MUST ask the resolver for `set_allowed_kinds` or `set_grant_kinds` and MUST also check that the caller is the owner or the sponsor of the owner of the namespace, with `own`, in the tenant of the pin (the `ownsNamespace` test, `identity.go:2882`). The order of answers MUST stay as today (I-4). In `handleGrants` the kinds check stays first (`identity.go:2769`), and a non-administrator who sends `kinds` and does not own the namespace gets the 403 `kindsAdminOnly`, as now. The ownership check inside the kinds check answers `kindsAdminOnly` for a non-owner and for a namespace that is not found. It never answers 404 or the text of `ownsNamespace`. In `kindRulesPlane` a non-administrator who is not an owner gets `kindsAdminOnly` 403, and the 404 of `kindRulesAdmin` stays for administrators. A grantee, an application and a non-owner stay refused with the existing text. **No rule limits what an owner with `set_allowed_kinds` puts in the rules.** The owner can `PUT` `{everyone: [post.decision], by_grant: []}` or `DELETE` the rules, and then `ticketKinds` gives no limit (`allowedkinds.go:192-202`). §5 and §8 Security 4 state the risk: an owner removes or widens rules that an administrator set. A rule that stops a grant of kinds to the own seat would not close it, so this RFC has none (Q12).
13. **Share.** `handleGrants` POST and DELETE, on the owner path (`!admin`), MUST ask for `share`. The grant of `kinds` is a second, separate question (rule 12). An administrator path does not ask.
14. **Who sets `public`.** A namespace becomes `public` only through a create with `visibility: public` (power `create_public`) or through the visibility route (rule 11). The route that sets it MAY also set `join_access`. A `join_access` of `write` counts as a change of visibility: it needs `change_visibility` (and `create_public` when the namespace turns `public`). The owner, the sponsor of the owner, an administrator with `manage` and the operator can set it, as rule 11 says. A grantee cannot.
15. **A private namespace takes no grant.** Every path that writes a grant on a namespace MUST refuse when the pin is `private`: `UpsertGrant`, `UpsertGrantKinds` (both through `handleGrants`), the join insert, the tenant move re-insert, and each team grant writer of RFC-0039 once it lands. The guard MUST be in the SQL: `grantPin` gains `AND p.visibility <> 'private'`, so the pin share lock and the test are one statement (`postgres/identity.go:1034-1044`). A writer that gets no row reads the pin once, and answers `ErrNamespacePrivate` when the pin is live and `private`, else `ErrNamespaceNotPinned`. The API answers 409 `namespace_private`, text "namespace is private: it takes no grant; make it shared first". An administrator gets the same 409: the administrator changes the visibility first, which it can do with no policy limit. The 409 is told only after the ownership checks, so a caller that may not grant learns nothing. A grant can be deleted on a `private` namespace (`DeleteGrant`). There is none after the rule 11 check, but a namespace that was moved or restored by an operator may still hold some.
16. **The join route.** `POST /api/v1/cluster/namespaces/{ns}/join` MUST run the same preamble as `handleTicket` (`identity.go:3979-4019`): an acting token (401 if none); the sponsor check of a sponsored agent (`refuseInactiveSponsor`, `:3993`); the sponsored credential checks (`refuseSponsoredCredential` `:3999`, `refuseEndedCredential` `:4005`); and `refuseClusterSeatAsNamespaceTenant` (`:4019`). Then it MUST refuse unless all hold: the caller is a live seat of the tenant of the pin; the pin is `public`; the namespace is not trashed, not cordoned for the join and not in a transfer (`refuseIfTrashed`, `refuseIfTransferring`); the token holds the capability of the join access (`read` for `read`, `write` for `write`); the resolver allows `self_join` (rules 1, 4, 5, 6, 7). **A pin in another tenant answers 404 "namespace not pinned", not the 403 that `handleTicket` gives ("namespace not in your tenant", `identity.go:4104`).** A 403 tells a caller that the name exists in another tenant. The join route must not do that. Any other case that is not `public` answers the same 404, so a seat learns nothing about a `private` or `shared` namespace. Every read that the route makes MUST turn a read error into 500: the pin, the owner, the sponsor, the grant and the team grant. `sponsorAccess` (`invitations.go:672-679`) swallows its read error and answers "no access". So the join MUST NOT use it. It calls `SponsorOf` and checks the error itself (open question Q29 asks to fix `sponsorAccess` for every caller).
17. **A join never lowers access and never writes over a direct grant.** The route reads the access that the seat already has, in the order owner, administrator, sponsor of the owner, ownerless pin, direct grant, team grant. Then it acts by this table. "Row" means one row in `statefs_grant` with `source = 'join'` and `kinds = []`. "No row" means the route writes nothing and answers 200 with `joined: false` and the access that exists.

    | Access that the seat has before the join | `join_access` read | `join_access` write |
    |---|---|---|
    | owner | no row; access `own` | no row; access `own` |
    | administrator with `manage` (or `IsAdmin` on a token with no caps) | no row; access of the administrator | no row; the same |
    | ownerless pin (operator-made: tenant-wide read and write) | no row; read and write | no row; read and write |
    | sponsor of the owner with `own` | no row; access `own` | no row; access `own` |
    | sponsor of the owner with `read` | no row; access `read` | row `write`; access `write`. The sponsor access stays as it is: it is not a grant |
    | direct grant `write` | no row; `write` | no row; `write` |
    | direct grant `read` | no row; `read` | no row; `read`. The route does not raise a direct grant. An owner or an administrator raises it, as today |
    | direct grant `none` (RFC-0039) | refused: 403 `join_blocked`, no row | refused: 403 `join_blocked`, no row |
    | team grant `write` (RFC-0039), no direct row | no row; the team access | no row; the team access |
    | team grant `read`, no direct row | no row; `read` | row `write`; access `write`. A team `read` has no kinds, so nothing is lost |
    | no access | row `read`; `joined: true`; access `read` | row `write`; `joined: true`; access `write` |

    The seat that has a direct `none` is told 403 `join_blocked`: the namespace is `public`, so the seat may already see it, and a silent "no row" would leave the caller with no reason. The rule behind the table: a join writes at most one new row; it writes it only when the seat has no direct row and the new access is higher than every access that it has; it never changes a row that exists. The answer is always `{namespace, access, joined}`.
18. **What a join writes.** One row in `statefs_grant`: `membership_id` = the caller's seat, `namespace`, `access` = the join access, `kinds` = `[]`, `created_by` = the caller's own identity, `source` = `'join'`. The write MUST be one statement: `INSERT … SELECT … FROM grantPin … WHERE p.visibility = 'public' ON CONFLICT DO NOTHING`. It is not the plain `INSERT` of a first draft: the plain insert drops the pin share lock of `grantPin`, so a tenant move or a change of visibility could run between the check and the write (`postgres/identity.go:1034-1044`). The `grantPin` share lock and the `public` test then hold in the statement. `ON CONFLICT DO NOTHING`, not the upsert of `handleGrants`, so that two joins, or a join and an owner's grant that race, never overwrite each other. A self-join is a row with `source = 'join'`. `created_by` is not the mark (§6.2). The grants list shows `source`. The owner and an administrator can delete it with the existing `DELETE /api/v1/tenant/grants` (the `share` power for an owner). A join gives no `kinds`, so it never gives a by-grant kind.
19. **Teams (RFC-0039): a join row is a floor.** RFC-0039 §6.3 rule 3 says a direct grant replaces the grants of a seat's teams, whole. A join row is a direct row. Take a seat that joined `public` with `read`, and later a team that gives it `write` with kinds. The direct row would win, and the seat would get less than its team gives. This RFC closes it by a rule that RFC-0039's resolver MUST adopt when it lands: *a row with `source = 'join'` is a floor, not a replacement*. The effective grant of a seat is: the direct row with `source = 'direct'`, if one exists (whole, as RFC-0039 says); else the team result `T`, if the seat has teams, raised to the join row `J` only when `J` gives more than `T` (then `J`, with no kinds); else `J`; else none. The rule leaves a direct `none` as it is: it blocks the join (rule 17), so no join row exists beside it. A deliberate grant by an owner or an administrator sets `source = 'direct'` (§6.2). Then it replaces the teams as in RFC-0039. This RFC adds no code to RFC-0039, and RFC-0039 is a draft that may change. The alternative is that the join is not a direct row. One way is a separate table. The cost: the grant readers and the ticket route would have to read it too. Q25 asks. {unverified: RFC-0039 is a draft; its resolver may change.}
20. **Leaving.** A seat can delete its own self-join grant only through an owner or an administrator, in v1. Q18 asks for a leave route. The directory does not ban a seat from a `public` namespace: after an administrator revokes a grant, the seat can join again. To end it, the owner or an administrator sets the namespace `shared` (new joins end; the rows stay) or `private` (refused while any grant exists, so the administrator deletes the join rows first). Q19.

**Routes.** All on the tenant plane. The directory takes the tenant from the token. The operator names `?tenant=<slug>`. An application's own credential (a key seated in `_cluster`) is refused on the policy routes, as for `kinds` (`PERMISSIONS.md:408`; `mayGrantKinds` tests `clusterSeated`, `allowedkinds.go:155-160`). A token from `act_as` is not an application credential: it is the named seat. With `admin: true` on an admin seat it holds `manage` (`identity.go:3581-3604`), and it passes the administrator check as that seat. This holds today for the kinds routes, and rule 3 and D-A12 say the same: the subject decides, the actor does not.

| Route | Who | Purpose |
|---|---|---|
| `GET /api/v1/tenant/policy` | administrator with `manage`; the operator | the organization values, the seat values, the built-in defaults, each with who set it and when |
| `PUT /api/v1/tenant/policy` `{power, allowed}` | administrator with `manage`; the operator | set the organization value of one power |
| `DELETE /api/v1/tenant/policy?power=` | the same | remove the row: the power returns to its built-in default |
| `PUT /api/v1/tenant/members/{name}/policy` `{power, allowed}` | administrator with `manage`; the operator. Never the seat itself. Never the sponsor of the seat (Q10) | set the value of one power for one seat |
| `DELETE /api/v1/tenant/members/{name}/policy?power=` | the same | remove the seat value: the seat follows the organization again |
| `GET /api/v1/tenant/policy/effective` | each seat, for itself | the answer for each power and its source. For the console only: it hides buttons. It is never the guard |
| `POST /api/v1/cluster/namespaces/{ns}/join` | each live seat of the tenant, for itself, when the policy allows `self_join` (rule 16). Never an application's own credential | give the caller a grant on a `public` namespace (rules 16 to 18). Answer: `{namespace, access, joined}` |
| `POST /api/v1/cluster/namespaces/{ns}/visibility` `{visibility, join_access?}` | the owner or sponsor (rule 11), an administrator with `manage`, the operator | change the visibility of one namespace. Refused on a trashed namespace and during a transfer (`refuseIfTrashed`, `refuseIfTransferring`) |

- `POST /api/v1/cluster/namespaces` also takes `visibility` (`shared` by default, see rule 9; `private`, `public`) and `join_access` (`read` by default, `write`). A value that is not one of these is 400. `join_access` with a `visibility` other than `public` is 400. The directory does not read unknown fields on create (`namespaces.go:452-461`). So a client that sends `visibility` to a directory that predates it gets a `shared` namespace and no error. The client MUST compare the `visibility` in the answer with the one it asked for (§8 Compatibility).
- A seat MUST NOT set a value on its own seat (the route answers 403, "ask another administrator"). An administrator is not limited by the policy, but an administrator who is later demoted would keep a value that it wrote for itself.
- The directory MUST log each change of a value, with the caller, the target seat, the power and the old and new value. The existing pattern is `RecordEvent("warn", "", "namespace-allowed-kinds", …)` (`allowedkinds.go:89`). The new event name is `tenant-policy`. The log MUST name the application when the token came from `act_as` (`callerName`, `allowedkinds.go:130`).
- A refusal MUST be HTTP 403 with the body `{"error": <text>, "code": "owner_power_refused", "power": <power>}` (`writeErrorCode` has no `power` field today; the body is built with `writeJSON`). A state refusal (rules 11 and 15) is 409 with its own code: `namespace_private`, `grants_exist`, `no_owner`. For `set_allowed_kinds` and `set_grant_kinds` refused by default, the `error` text stays the existing `kindsAdminOnly` text, so a client that matches it still works. For the others the texts are:
  - `create_public`: "your organization does not allow this seat to create a public namespace"
  - `create_shared`: "your organization does not allow this seat to create a shared namespace"
  - `create_private`: "your organization does not allow this seat to create a private namespace"
  - `delete`: "your organization does not allow this seat to delete a namespace"
  - `change_visibility`: "your organization does not allow this seat to change the visibility of a namespace"
  - `share`: "your organization does not allow this seat to share a namespace"
  - `self_join`: "your organization does not allow this seat to join a namespace by itself"
- A refusal by the policy is told only after ownership is established (rule 2). A caller that does not own the namespace gets the existing refusal. Thus the policy tells a non-owner nothing.

**Worked examples.** Organization values: `create_private` allowed, `create_shared` allowed, `create_public` allowed, `delete` refused. Other powers at their built-in defaults. `ana` and `ben` are person seats. `bot` is an agent seat sponsored by `ana` with `sponsor_access: own`. `adm` is an administrator with `manage`. Namespace `orders` is `shared` and owned by `ana`. Namespace `notes` is owned by `bot`.

| # | Caller | Action | Policy step | Result |
|---|---|---|---|---|
| 1 | `ana` | create a public channel | no seat value; org `create_public` allowed | allowed. Pin: owner `ana`, visibility `public` |
| 2 | `ana` | create a private channel | org `create_private` allowed | allowed. Pin: visibility `private`. It takes no grant |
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
| 13 | `adm` sets org `set_allowed_kinds` allowed. `ana` | set the allowed kinds of `orders` | person seat; org allowed | allowed (log names `ana`) |
| 14 | the same org value. `bot` | set the allowed kinds of `notes` | agent kind, no seat value: agent gate | 403, source `agent-gate` |
| 15 | `adm` writes seat value `set_allowed_kinds` allowed for `bot`. `bot` | set the allowed kinds of `notes` | seat value | allowed. The administrator accepted the risk of §8 |
| 16 | `ana` (sponsor, `own`) | delete `notes` (owned by `bot`) | basis sponsor; subject `ana`; org `delete` refused | 403. The values of `bot` are not read |
| 17 | `ana`, org `set_allowed_kinds` allowed | remove the rules that `adm` set on `orders` (`DELETE`), or `PUT` `{everyone: [post.decision]}` | rule 12: owner, `own`, person, org allowed | allowed. The limit of the administrator ends. This is the accepted risk of §8 Security 4. Rule 12 has no check on it |
| 18 | `ana`, org `set_grant_kinds` allowed | grant `write` with kinds to `ben` on `orders` | owner, `own`, rule 12 | allowed |
| 19 | application `reports`, `act_as` `ana` | delete `orders` | token names `ana`; actor ignored | 403, as 3 |
| 20 | application `reports`, own route `DELETE /api/v1/tenant/namespaces/{ns}` | delete a namespace it made | not a seat; route not gated | allowed, as today (Q11) |
| 21 | `ana` | change `orders` from `shared` to `public` | needs `change_visibility` (default refused) | 403 |
| 22 | `ana`, org `change_visibility` allowed, `create_public` refused | change `orders` to `public` | rule 11: also `create_public` | 403 |
| 23 | `ana` | create a namespace with the chosen ID `orders` again | `reuseExistingNamespace` answers existing | 200, existing. Policy not asked |
| 24 | `ben` | open a channel that `ana` made (`shared`) and `ben` has no grant on | no policy step | as today: needs a grant |
| 25 | `ben` | join `lounge`: `public`, `join_access` read, `ben` has no access | org `self_join` default allowed (person) | 200 `joined: true`, access `read`. Row: `ben`, `read`, `source` `join` |
| 26 | `ben`, already has a direct `write` grant on `lounge` | join `lounge` | rule 17 | 200 `joined: false`, access `write`. No write, no lowering |
| 27 | `cy` is in team `reviewers`, which has `write` with kinds on `lounge`; `join_access` read | join `lounge` | rule 17: access already above the join access | 200 `joined: false`. No direct row, so the team grant is not replaced |
| 28 | `bot` (agent seat), no seat value | join `lounge` | agent gate (rule 6) | 403, power `self_join`, source `agent-gate` |
| 29 | `adm` writes seat value `self_join` allowed for `bot`. `bot` | join `lounge` | seat value | 200 `joined: true`, access `read` |
| 30 | `ben` | join `orders` (`shared`) | rule 16 | 404 "namespace not pinned" |
| 31 | `ben`, seat value `self_join` refused | join `lounge` | seat value refused | 403 |
| 32 | `ana` creates `lounge` with `visibility: public`, `join_access: write` | create | `create_public` allowed; `join_access` write sets with the create | allowed. Anyone who joins gets `write` |
| 33 | `ana`, org `create_shared` refused, `create_private` allowed | create with no `visibility` | rule 9: no `shared`, so `private` | 200, answer `visibility: private` |
| 34 | `ana`, org `create_private` refused. `ana`'s agent re-opens a session record by its display name, which exists | create | rule 9: the display-name check answers first | 409, as today. The client finds the existing namespace. The policy is not asked |
| 35 | `ana` | grant `read` on a `private` namespace `vault` that she owns, to `ben` | `share` allowed; rule 15 | 409 `namespace_private`. No row is written |
| 36 | `ana`, owner of `orders` (`shared`) with one grant | change `orders` to `private` (org `change_visibility` and `create_private` allowed) | rule 11 | 409 `grants_exist`. She removes the grant first (needs `share`) |
| 37 | `ben`, direct grant `none` on `lounge` (RFC-0039) | join `lounge` | rule 17 | 403 `join_blocked`. No row |
| 38 | `ana` (sponsor of `bot` with `read`), `join_access` write on `lounge`; the seat is `ana` | join `lounge` | rule 17 | 200 `joined: true`, access `write`. Row `write`, `source` `join`. Sponsor access does not change |
| 39 | break-glass bearer with `?tenant=acme` | create a namespace | no seat: operator class (rule 1) | allowed. A tenant-wide pin: no owner, no creator, `shared` |
| 40 | `bot` retired by its sponsor, then seated again. `adm` had written a seat value `set_allowed_kinds` allowed for `bot` before | `bot` sets the allowed kinds of `notes` | the trigger deleted the value at retire; the agent gate applies | 403, source `agent-gate` |

### 6.4 State and concurrency

- A policy change and a request are two transactions. The resolver reads the rows at the time of the request. The next request sees the change.
- No ticket carries the policy. A policy change does not need a ticket to end. This is different from a grant change (RFC-0035 "a change can take some minutes", `PERMISSIONS.md:600`). The ticket route does not read `visibility`: a join writes a grant, and the ticket route reads grants as before (`namespaceNeedsGrant` reads the owner and the creator, `identity.go:3966`).
- A create that passed the check just before an administrator turns the value off still lands. The window is the time between the check and the claim, inside one request. This is the same window as for a revoked grant. An administrator who needs to be sure lists the namespaces that the seat made (`FindByName` with `owner=`, `postgres/scopes.go`; `NamespacesCreatedBy`, `postgres/identity.go:1507`).
- A delete that passed the check is a trash entry. It is reversible by an administrator for the retention window. Thus the race has no permanent effect.
- The resolver and the claim are not in one transaction. This is acceptable: the claim is idempotent and the name is the lock.
- **A grant and a change to `private` cannot race.** The visibility route takes the pin `FOR UPDATE`, counts the grants of the namespace and writes the value in one transaction. Each grant writer takes the pin `FOR SHARE` in the statement that writes (`grantPin`) and tests `visibility <> 'private'`. A grant that wins the lock first is counted, and the change answers 409 `grants_exist`. A change that wins first makes the grant answer 409 `namespace_private`. This is the lock pattern that the tenant move already uses.
- **A join and a change away from `public`.** The join statement holds the pin `FOR SHARE` and tests `visibility = 'public'` (rule 18). A change away from `public` waits for it, or the join waits and then finds no `public` pin and writes nothing. Either way the join row is a plain grant after, and rule 20 applies.

### 6.5 Change list (normative)

Each path that must call the resolver or read the new column. A new route or function that creates, deletes, restores or changes a namespace, or that writes a grant, and is not in this list is a defect (I-6, I-12). An oracle walks the route table (§9).

**Gates: call the resolver.**

| # | Path | Callers and route | Change |
|---|---|---|---|
| G1 | `handleNamespaceCreate` (`cluster/pkg/api/namespaces.go:446`), insert the display-name check and the resolver call before `router.Resolve` (`:506`), after `reuseExistingNamespace` (`:488`), the name wall (`:495`) and the chosen-ID wall | `POST /api/v1/cluster/namespaces` (route `server.go:313`): home console, CLI, parley, Python client | rule 9: display-name check; ask `create_private`, `create_shared` or `create_public` by the request's `visibility`; read `visibility` and `join_access` into the request struct (`:452-461`); pass them into `stampOwnership` (`:342`) and `ClaimNamespace` (`postgres/identity.go:1409`); echo `visibility` in the answer. Operator and a caller with no seat: not asked |
| G2 | `mayDeleteNamespace` (`namespaces.go:1253`) over `bearerOwnsNamespace` (`:246`) | `handleNamespaceDelete` (`:1228`, route `server.go:317`) | `bearerOwnsNamespace` returns the basis; ask `delete` when the basis is `owner` or `sponsor`. The same function is called by G3 |
| G3 | `handleNamespaceRestore` (`cluster/pkg/api/trash.go:314`, gate `:325`) | `POST …/{ns}/restore` (route `server.go:320`) | covered by G2. No second call |
| G4 | `handleGrants` POST and DELETE, owner path (`cluster/pkg/api/identity.go:2686`; DELETE check `:2724`; POST check `:2774`; `ownsNamespace` `:2882`) | `POST/DELETE /api/v1/tenant/grants` (route `server.go:296-298`) | ask `share` when `!admin`. Administrator and operator: not asked. Map `ErrNamespacePrivate` to 409 (rule 15) |
| G5 | `mayGrantKinds` (`cluster/pkg/api/allowedkinds.go:155-160`), call at `identity.go:2769` | `POST /api/v1/tenant/grants` with `kinds` | admit the owner or sponsor when `set_grant_kinds` is allowed (rule 12). The call stays first, and its order of answers does not change. The cluster-seated application stays refused |
| G6 | `kindRulesPlane` (`allowedkinds.go:97`) and `kindRulesAdmin` (`:114-119`) | `handleAllowedKindsPut` (`:33`), `handleAllowedKindsDelete` (`:55`); routes `server.go:323-324` | after the administrator test fails, admit the owner or sponsor of the pin's owner when `set_allowed_kinds` is allowed; a non-owner keeps `kindsAdminOnly` 403. Keep the tenant wall on the pin (`:122-132`) and `refuseIfTrashed` |
| G7 | new `handleNamespaceVisibility` | `POST …/{ns}/visibility` | rule 11; `bearerOwnsNamespace`; `refuseIfTrashed`; `refuseIfTransferring`; one transaction with the pin `FOR UPDATE` |

**Grant writers: refuse a private pin.** These land with the `visibility` column (§10 step 2).

| # | Path | Change |
|---|---|---|
| W1 | `UpsertGrant` (`postgres/identity.go:1010-1030`) and the constant `grantPin` (`:1034-1044`) | `AND p.visibility <> 'private'` in `grantPin`; on conflict set `source = 'direct'`; a writer that gets no row reads the pin once to answer `ErrNamespacePrivate` or `ErrNamespaceNotPinned` (`grantStored`) |
| W2 | `UpsertGrantKinds` (`postgres/allowedkinds.go:96-112`) | uses `grantPin` (the same guard); on conflict set `source = 'direct'` |
| W3 | each team grant writer of RFC-0039 | the same guard, once RFC-0039 lands. {unverified: RFC-0039 is a draft and is not in this tree; its writer names are not known.} |

**Visibility readers: the new column changes who may see.** These only land with the `public` step (§10 step 5). Until then no namespace is `public`.

| # | Path | Callers | Change |
|---|---|---|---|
| V1 | `metaVisibleTo` (`namespaces.go:818`, called at `:798` by `handleNamespaceMeta` `:773`; the other reader is `namespaceReadableByBearer`, `indexmanage.go:191-198`) | `GET …/namespaces/{ns}` | show the record (name, scope, placement) to any live seat of the tenant when the pin is `public` and not trashed. `namespaceNeedsGrant` (`identity.go:3966`) and the ticket route do NOT change: a ticket still needs a grant |
| V2 | `FindByScope` SQL (`cluster/pkg/postgres/scopes.go:292-299`) | `handleNamespaceFind` (`namespaces.go:900`) | add `OR p.visibility = 'public'` next to the ownerless test, so a seat can find a public namespace |
| V3 | `tenantNamespaceBase` SQL (`cluster/pkg/postgres/nsclasses.go:127-141`) | `FindTenantNamespaces`, `NamespaceClassCounts`; `findByName`; `handleGraph` counts | the same clause; the graph counts a public namespace as visible, not as readable |
| V4 | `NamespacePin` struct and `pinColumnsP` (`postgres/scopes.go:161`), `NamespaceMeta` | all pin readers | add `Visibility` and `JoinAccess`; show them in the record and in the listing rows |

**Move.**

| # | Path | Change |
|---|---|---|
| M1 | tenant move execute and reversal (`cluster/pkg/postgres/namespacemove.go:717`, `:802`, `:1074`; audit table `schema.sql:631-648`) | execute: save `visibility_before` and `join_access_before`; set `public` to `shared`, `join_access` to `read`; the re-insert of grants carries the rule 15 guard. Reversal: restore the saved values first, then re-insert the grants |

If RFC-0039 (teams) lands first, its readers R1 to R7 overlap V1 to V3, and its resolver changes what "the seat already has access" means for the join (rules 17 and 19). Both RFCs change the same functions. The two changes MUST be merged in one order and each oracle re-run.

**Join (step 5).**

| # | Path | Change |
|---|---|---|
| J1 | new `handleNamespaceJoin`, route `POST /api/v1/cluster/namespaces/{ns}/join` next to `server.go:317-326` | rules 16 to 18: the preamble of `handleTicket` (`identity.go:3979-4019`), the tenant wall as 404, the `public` test, `refuseIfTrashed`, `refuseIfTransferring`, `MayUse(self_join)`, the reads of existing access (`GrantFor`, `postgres/identity.go:1123`; owner; administrator; `SponsorOf` with its own error check, not `sponsorAccess`; the team grant), each read error as 500, then one `INSERT … SELECT FROM grantPin WHERE visibility = 'public' ON CONFLICT DO NOTHING`. The route is a seat route: it takes the tenant actor (`tenantActorCap`) and refuses an application's own credential |
| J2 | `handleGrants` GET and `ListGrants` (`identity.go:2705`, `postgres/identity.go:1092-1098`) | `ListGrants` does not return `created_by` today (verified: its `SELECT` has `g.membership_id, i.username, g.namespace, g.access, g.kinds, g.created_at`). Add `source` to the `SELECT`, the `Grant` struct and the answer, so a self-join is visible and an administrator can remove it |
| J3 | `handleGrants` DELETE (`identity.go:2724-2737`) | no change: an owner (`share`) and an administrator remove a self-join as any grant |
| J4 | once RFC-0039 lands: its resolver (`ResolveGrant`) | the join reads the effective grant, not only the direct row (rule 17), and the resolver treats a `source = 'join'` row as a floor (rule 19) |

**Resolver and storage.**

| # | Path | Change |
|---|---|---|
| S1 | new `policy` package, `MayUse` (pure Go) and a store interface | the resolver of §6.3 |
| S2 | `cluster/pkg/postgres` new file for the two tables; `schema.sql` | queries, upserts, the migration of §6.2 (columns, named constraints, trigger) |
| S3 | `bearerOwnsNamespace` (`namespaces.go:246`): new return value, the basis | callers that only need allow or refuse stay as they are: `handleNamespaceEnrich` (`:1194`), `handleNamespaceCordon` (`:1464`), `handleNamespaceDurability` (`:1518`), `handleNamespaceIndexes` (`indexes.go:158`), `changeIndexDeclaration` (`indexmanage.go:71`). They ignore the basis in v1. v2 powers would use it there. The pre-capability branch (`:299-303`) returns basis `owner` for a non-administrator (rule 3) |
| S4 | new policy routes (§6.3) in `server.go` near `:262-263` | handlers on the tenant plane; the operator names `?tenant=` |
| S5 | `RemoveMembership` (`postgres/identity.go:673`) | no code change: the foreign key cascades the seat values |
| S6 | the retire paths: `LeaveAccountTenant` (`postgres/accounts.go:365`), `retireSponsoredSeats` (`postgres/sponsors.go:222`), the lapsed-invitation retire (`postgres/invitations.go:486`), the claim-mapping retire (`postgres/jwtclaims.go:238`) | no code change if the trigger of §6.2 is used: it covers all four and any later path. The re-seat paths (`accounts.go:667`, `jwtclaims.go:205`) clear `retired_at` and find no seat value |

**Clients.**

| # | Path | Change |
|---|---|---|
| U1 | `user-ui/src/api.js:319-328` | `createNamespace` with `visibility`; policy routes; `effective` |
| U2 | `user-ui/src/org/dialogs/dialogs.jsx:80-110` and `Namespaces.jsx:16` | the create dialog offers `private` and `shared` by the effective values, and says why a choice is off. It offers `public` only from step 5 |
| U3 | `user-ui/src/org/inspect/inspect.jsx:396`, `:443`, `:448-449` | hide Delete when the effective `delete` is refused; show the code text of a refusal. Fix the stale text "cannot be undone" in the same change |
| U4 | `user-ui/src/org/inspect/allowedKinds.jsx:35`, `dialogs/GrantDialog.jsx` | show the kinds editor and the kinds field to an owner when allowed; hide the grant dialog on a `private` namespace and say why |
| U5 | `user-ui/src/org/sections.js:6-19`, new `pages/Policy.jsx`, `pages/Members.jsx` | a Policy page (admin only): organization values; a seat override on the member's page; an "agent seats with an override" list |
| C1 | `cli/internal/verbs/trash.go:33-66`, `:82-99`; `cli/internal/verbs/identity.go:48` | show `owner_power_refused` and `namespace_private` plainly; `--visibility` on create |
| C2 | new CLI verb `policy` (`get`, `set`, `unset`, with `--seat`) | wraps the routes |
| C3 | `client/named.go:19-44`, `client/client.go:1178-1183`, `client/trash.go:79`, `:115` | `Visibility` and `JoinAccess` in `CreateNamespaceOpts`; the `visibility` of the answer; a typed error for `owner_power_refused` and `namespace_private` |
| P1 | parley `pkg/plugin/shared.go:197`, `pkg/naming/naming.go:48-51`, `pkg/capture/push.go:334`, `pkg/store/statefs/statefs.go:96-120` | a public channel passes `visibility: public` (and `join_access`). Session and agent records pass `visibility: private` (§6.6). The adapter MUST compare the `visibility` in the answer with the one it asked for, and treat a missing or different value as "the directory predates visibility": it reports this and does not claim privacy |
| P4 | parley `pkg/plugin/shared.go:304-349` (`Join`), `pkg/store/statefs` | when `Head` is refused, ask the directory to join (J1) before the "ask a tenant admin" text; a joined agent is a seat that needs a seat value |
| U6 | `user-ui/src/org/pages/Namespaces.jsx`, `inspect/inspect.jsx` | a Join button on a `public` namespace the seat has no access to; a badge on a self-joined grant (by `source`) |
| P2 | parley `pkg/plugin/delete.go:18-20`, `:47`; `pkg/plugin/cleanup.go:65`, `:75` | `IsRefusedText` reads the code, not the text "manage capability". Show the policy refusal as such. Both callers of `DeleteNamespace` change: the delete command (`delete.go:47`) and the conformance cleanup (`cleanup.go:65`, whose text "manage capability" at `:75` is wrong for a policy refusal). `delete.go:40` is the file-store return and does not change |
| P3 | parley `pkg/capture/push.go:334-337`, `pkg/store/statefs/statefs.go:96-120` | capture fails the push when the create fails (`push: open conversation: …`). So an organization that refuses `create_private` must set a seat value for each agent seat that runs parley capture (S10). With the default (`create_private` allowed) nothing changes |
| D1 | `docs/cluster/PERMISSIONS.md` §5 table (`:125-150`) and §5.7 table (`:584-591`) | add the policy rows, the three visibility values and the new default-refused powers |

**No change (checked at `e5f6398`).**

- The member and the ticket format: the member reads only the ticket (`node/cmd/statefs-member/kinds.go:32`). The ticket route needs no policy call and does not read `visibility`: a self-join writes a grant, and the route reads grants as before.
- `handleResolve` (`server.go`, route `:312`, handler `:1040`) and `handleRepin` (route `:364`, handler `:984`): both call `authorizeCluster` (`server.go:1173-1190`), which accepts the cluster token, or a bearer seated in `_cluster` with `write` or `manage`. A seat of a tenant gets 401. Neither route checks a tenant. They are cluster-only and the policy does not apply: `handleResolve` pins an unpinned name with no owner, and `handleRepin` moves a pin and creates nothing. A pin that `handleResolve` makes has `visibility` `shared` by the column default.
- Application routes: `handleApplicationNamespaceCreate` (`appnamespaces.go:120`), `handleApplicationNamespacePatch` (`:375`), `handleApplicationNamespaceDelete` (`:435`), `handleApplicationNamespaceRestore` (`trash.go:609`), `handleApplicationNamespaceList` (`:463`). An application is not a seat (Q11). A namespace that an application makes is `shared` by the column default.
- Purge now and the sweep: `mayPurgeNamespace` (`trash.go:368`) is already administrator or operator. The sweep (`trash.go:503`) is the directory itself.
- Move and transfer: `handleNamespaceMove` and its reversal, `handleTransferCreate` (`server.go:340-346`) are console-only and refuse a bearer. They keep the name and the owner. Only M1 changes.
- Tenant deletion and leaving: `handleTenantDelete` (`identity.go:1204`) is the operator. `handleAccountTenantLeave` (`accounts.go:562`) calls `LeaveAccountTenant`, which sets `retired_at` on the seat (`postgres/accounts.go:365`) and does not delete the namespaces of the seat (verified: the function has no namespace statement). The seat values of the left seat go by the trigger (S6). The namespaces that it owned stay with the same owner id, and an administrator manages them (S11).
- The v2 powers (cordon, durability, indexes, scope edit): not gated in v1 (§6.2).
- `PATCH …/{ns}` scope edit: an owner can still change the `class` label to `shared` or `private`. That label is display only (parley `class.go:5-10`). It cannot change visibility, because visibility is a pin column (§5).

**Counts.** 7 gates (G1 to G7; G3 is covered by G2, so 6 call sites plus the new route). 3 grant-writer items (W1 to W3; W3 waits for RFC-0039). 4 visibility readers (V1 to V4). 1 move item (M1). 4 join items (J1 to J4). 6 resolver and storage items (S1 to S6). 25 enforcement and change paths in the directory in all, counting W3: G1 to G7, W1 to W3, V1 to V4, M1, J1 to J4, S1 to S6. Without W3, which is outside this tree, 24. 17 client rows (U1 to U6, C1 to C3, P1 to P4, D1). 8 "checked, no change" groups.

### 6.6 Parley's own namespaces

Parley makes session records and agent records with the class `private` (`pkg/naming/class.go:62-66`). The class is a display label (`class.go:5-10`). This RFC recommends that parley passes `visibility: private` for them. That matches the intent of the label: one agent's own record, read by nobody else without a deliberate step. What it means:

- **Capture.** The agent seat is the owner. It writes through its own ticket and needs no grant. Capture does not change, as long as the policy allows `create_private` (the default).
- **Reading.** The sponsor of the agent reads the record by the sponsorship rule (`read` or `own`, `sponsorAccess`), not by a grant, so it still reads it. An administrator reads it. The operator reads it. No other seat reads it.
- **Sharing.** `parley grant` on a session record answers 409 `namespace_private`. It is the only grant call in parley (`shared.go:1621`), and no automatic flow calls it. To share a record, the owner or an administrator changes the visibility to `shared` first. A non-administrator owner needs `change_visibility` and `create_shared`, and `change_visibility` is refused by default, so in practice an administrator does it.
- **Existing records.** Records that exist before this RFC are `shared` (the column default). Nothing changes for them. A later parley change can set them `private` (Q30).
- **Old directory.** A directory that predates visibility ignores the field and makes a `shared` record. The adapter compares the answer with the request (P1), so parley does not tell the user that a record is private when it is not.
- **An organization that refuses `create_private`.** Capture then fails for each agent seat without a seat value (S10, P3).

## 7. Invariants and failure modes

**Invariants**

- **I-1** The policy never limits the operator (every caller with no seat) or an administrator with `manage`.
- **I-2** An allowed value never removes the tenant wall, a capability check, the ownership test, or the trash and transfer checks. It removes only the role refusal of its power.
- **I-3** For one seat and one power, exactly one value decides, and its source is known: seat, organization, agent gate or default.
- **I-4** With no policy rows and the default `visibility` (`shared`), every route answers as before this RFC, with the same status, the same text and in the same order.
- **I-5** A seat cannot set a value for itself, and an agent seat gets the two kinds powers and `self_join` only from an administrator's seat value.
- **I-6** Every path that creates, deletes, restores or changes the visibility of a namespace, or lets an owner set kinds, share or join, calls the resolver (§6.5). The oracle `TestPolicyCoversEveryRoute` fails when a route is missing.
- **I-7** The ticket format, the ticket route and the member do not change.
- **I-8** A read error of the policy, or of any access read in the join route, refuses the action. It never allows it.
- **I-9** A namespace is never given a visibility by a path that is cheaper than a create of that visibility (rule 11).
- **I-10** A self-join never lowers, replaces or changes access that a seat has. It writes at most one new grant row, with `source = 'join'` and no kinds, and never beside a direct row. A direct `none` blocks it.
- **I-11** A namespace that is not `public` cannot be joined, and a refusal tells the caller nothing about it. A pin in another tenant answers 404.
- **I-12** No grant row is written on a `private` namespace by any path. The guard is in the same SQL statement as the pin share lock.
- **I-13** A seat value does not outlive the seat: removal deletes it by the foreign key, and retire deletes it by the trigger.

**Scenarios**

- **S1 — Create yes, delete no.** The organization value `delete` is refused. `ana` creates `orders` (allowed), uses it, and tries to delete it. Example 3. I-1 and I-2 hold: the owner clause passed, then the policy refused.
- **S2 — An owner makes a shared namespace public later.** The organization refuses `create_public` and allows `change_visibility`. `ana` creates `orders` `shared`, then calls the visibility route with `public`. Rule 11 asks `create_public` too. Example 22. I-9 holds.
- **S3 — A seat value gives more.** `ben` has a seat value `delete` allowed. The organization value is refused. Example 10. I-3 holds. The seat value is not read for another seat.
- **S4 — A seat value gives less.** `ana` has a seat value `create_public` refused. The organization allows it. Example 11.
- **S5 — An agent removes the gate that an administrator set.** The organization sets `set_allowed_kinds` and `set_grant_kinds` allowed. An administrator put `post.decision` in `by_grant` on `notes`, which the agent seat `bot` owns. `bot` tries to `DELETE` the rules, or to `PUT` `{everyone: [post.decision]}`. Rule 6 refuses: example 14. I-5 holds. Without rule 6, the organization value alone would let `bot` end the limit and write `post.decision` with no grant. A namespace that `bot` made with no rules gives `bot` every kind today, with or without this RFC (`ticketKinds`).
- **S6 — An administrator turns the power on for one agent seat.** Example 15. The log names the administrator, the seat and the power. The damage is limited (§8 Security 4).
- **S7 — The policy cannot be read.** The database errors on the policy query. The route answers 500 and does not create or delete. I-8 holds. The same database error would stop the pin read as well.
- **S8 — The policy changes during a request.** An administrator sets `delete` refused while `ana`'s delete is between the check and `moveToTrash`. The delete lands as a trash entry. An administrator restores it. §6.4.
- **S9 — A namespace that existed before the policy.** `ana` owns `orders`, made before the policy. The organization now refuses `delete`. `ana` cannot delete it. The policy is not retroactive on who owns what, but it is on what an owner may do. Q4 asks if this is intended.
- **S10 — An agent that creates on every session.** The organization refuses `create_private` for non-administrators. Parley asks for `private` session records (§6.6). Each new session create (parley `capture/push.go:334`) answers 403, and the push fails (`push.go:334-337`). The agent loses its session record. The administrator sets a seat value `create_private` allowed on each agent seat. A resume of an existing record answers 409 before the policy (rule 9, example 34), so it still works.
- **S11 — A seat is removed or retired.** Its seat values are deleted: by cascade on removal, by the trigger on retire (I-13). A re-seat gets no old value back (example 40). The namespaces that it owns remain, with the same owner id. An administrator manages them (an owner whose seat is gone is no one, and the namespace is admin-managed by the existing rule).
- **S12 — Rollback.** A directory without this RFC ignores the tables. All powers behave as built-in defaults of the old code: create and delete allowed, kinds powers refused. A refused `delete` becomes allowed again. A `private` namespace takes grants again. An operator who rolls back MUST know this (§8 Compatibility).
- **S13 — A sponsor acts as owner.** Example 16. The sponsor's own values apply. The sponsored seat's values do not make the sponsor more or less able.
- **S14 — A public namespace and a trashed one.** `public` and trash: a trashed namespace is visible only to the owner, sponsor and administrators (`trashVisibleTo`). `public` does not change that (V1 runs after the trash check). A trashed namespace cannot be joined (rule 16).
- **S15 — A self-join and a team.** Example 27. `cy` has team `write` with kinds. A join with `join_access` read writes nothing. I-10 holds. Without rule 17 a new direct `read` row would replace the team grant, whole, and `cy` would lose `write` and its kinds.
- **S16 — Two joins race.** Two calls of join for one seat. `INSERT … ON CONFLICT DO NOTHING` writes one row. Both answer 200; one with `joined: true`, one with `joined: false`.
- **S17 — An owner grants while the seat joins.** The owner's `write` grant lands first: the join finds a direct grant and writes nothing. The join lands first: the owner's upsert then sets the row to the owner's access and `source = 'direct'` (`handleGrants` replaces `access`). Neither lowers what the owner chose.
- **S18 — An agent self-joins to read what it should not.** An agent seat joins every public namespace, to read them. The agent gate refuses it (example 28). An administrator can allow one agent seat, by name.
- **S19 — The owner closes a public namespace.** `ana` sets `lounge` `shared`. New joins end at once. The grants that joins wrote stay. An administrator who wants them gone deletes them: the grants list shows which are self-joins (`source = 'join'`, J2). To set `lounge` `private`, the grants must go first (rule 11).
- **S20 — A revoked seat joins again.** An administrator revokes `ben`'s self-join grant. `ben` joins again. The namespace stays open to it until it is set `shared` or `private`, or `ben` gets a seat value `self_join` refused, or (once RFC-0039 lands) a direct `none`. Q19.
- **S21 — A grant races a change to private.** `ana` grants `ben` on `orders` while an administrator sets `orders` `private`. The pin lock orders them (§6.4). Either the grant lands and the change answers 409 `grants_exist`, or the change lands and the grant answers 409 `namespace_private`. I-12 holds.
- **S22 — Parley re-opens a channel by display name while `create_shared` is refused.** The display-name check answers 409 before the policy (rule 9). Parley finds the existing namespace (parley `statefs.go:107-120`). No pin is made.
- **S23 — A team grant after a self-join.** `ben` joined `lounge` with `read`. Later an administrator gives team `reviewers`, with `ben` in it, `write` with kinds. RFC-0039 rule 3 alone would let the join row win, and `ben` would keep `read`. Rule 19 makes the join row a floor: `ben` gets `write` with the kinds of the team. {unverified: RFC-0039 is a draft; its resolver must adopt rule 19.}
- **S24 — A two-name race on create.** Two creates with one display name pass the new check at once. The loser stops at `labelNamespace` with 409 and leaves a claimed, unnamed namespace (today's behavior). If its owner's `delete` is refused, only an administrator can remove it. Q27.

## 8. Cross-cutting considerations

- **Durability and recovery:** two small tables, one trigger and five columns in the directory database. A restore of the database restores the policy. The member stores nothing about it. A seat value follows the seat by foreign key and by the retire trigger.
- **Replication and consistency:** no effect on the feed, fencing or forks. The directory decides at the request. One state of the directory answers each request. `visibility` is on the pin, which the group already treats as directory state.
- **Compatibility:** the ticket, the member, the ticket route and the existing columns do not change. The grant list gets one more field (`source`). New routes, two new optional fields on create (`visibility`, `join_access`), an additive `code` and `power` in the refusal body, and a new 409 `namespace_private` on the grant route. A refusal that exists today keeps its text and its order. A new directory works with an old member. An old client works with a new directory: it creates `shared`, and a refusal reads as a plain 403 or 409. A new client against an old directory gets `shared` whatever it asks, because the old directory ignores unknown fields (`namespaces.go:452-461`). The client MUST read `visibility` in the answer (P1). **A rollback to a directory without the policy makes every refused power allowed again, and lets a `private` namespace take grants.** For an operator this is a safety fact: a rollback removes the limit. Also, a `public` namespace becomes `shared` after a rollback (less access). The console shows the Policy page only when the route exists.
- **Security and tenancy:** the new trust surface is who can set a value, what a value turns on, and the guard of `private`.
  1. A seat sets a value for itself: refused (§6.3). A non-administrator has no route to set any value.
  2. An owner changes visibility after create: rule 11.
  3. An agent gets the kinds powers through the organization value: refused by rule 6. The administrator must name the seat.
  4. **What an administrator accepts when it turns on `set_allowed_kinds` for a seat.** An owner already writes any kind on a namespace with no rules (`ticketKinds`, `allowedkinds.go:192-202`), so the power adds nothing there. The risk is this: **an owner removes or widens rules that an administrator set.** The seat can `DELETE` the rules or `PUT` a wider set, for example `{everyone: [post.decision], by_grant: []}` (`allowedkinds.go:33-62`). With `set_grant_kinds` it can also grant a by-grant kind to any seat that it may grant to, itself included. If a step is approved by that kind, an agent with the power can approve its own steps in the namespaces that it owns. It cannot change the rules of a namespace that it does not own. The administrator therefore accepts: a gate that lives on a namespace owned by this seat is no gate. Gates that matter MUST live on namespaces that an administrator, or a person who does not hold the power, owns. The log names the administrator who wrote the value, and each change of the rules names the seat (`namespace-allowed-kinds`).
  5. A person with `set_grant_kinds` gives an agent the kind: allowed. This is a person delegating, with a name in the log.
  6. **The agent gate sees the kind of the seat, not the program.** A person can mint a key for its own seat (`sponsors.go:38-41`). The token carries `person` (`identity.go:3384`). An agent on that key passes the gate as a person. A sponsor with `own` of an agent can set kinds on a namespace that the agent owns and grant them to the agent: the subject is the sponsor, a person. Both are a person's act, logged under the person's name. This RFC does not close them. Q26.
  7. Rename or move: a namespace does not change tenant by any seat route. The operator move turns `public` into `shared` (M1). A `private` namespace stays `private`, and the move writes no grant on it.
  8. Restore from trash: the same `delete` power (rule 10). An owner cannot restore a namespace that it cannot delete.
  9. `act_as`: the application is not asked and does not change the answer. An application acting as a non-administrator seat is limited as that seat is (example 19). An application acting as an administrator with `admin: true` holds `manage` and is that administrator (§6.3 Routes). An application on its own routes is not limited by this policy (Q11).
  10. The operator: never limited. The operator can also set any value. A break-glass bearer is the operator class (rule 1).
  11. The sponsor of an agent sets a seat value for the agent: refused (Q10). The sponsor is a seat of the same organization and is not an administrator. A sponsor who could open the kinds powers for its agent could approve through it.
  12. Creating a namespace with a chosen ID that already exists: the policy is not asked and nothing is created (rule 9, example 23). Creating with a display name that is taken: 409 before the policy (example 34).
  13. A seat narrowed to `own` that belongs to an administrator: a non-administrator for this RFC (§1), so the policy applies.
  14. A self-join as a way to reach a `private` or `shared` namespace: the route answers 404 unless the pin is `public` (rule 16). The owner opens a namespace on purpose, and `create_public` or `change_visibility` governs that.
  15. A self-join as a way to learn that a name exists in another tenant: 404, not 403 (rule 16).
  16. A self-join as a way to get kinds: the grant has `kinds = []` (rule 18).
  17. A self-join as a way to lower access, or to override a direct `none`: rule 17.
  18. A self-join by an agent seat: refused unless an administrator writes a seat value (rule 6).
  19. A self-join as a way to write by a seat that has a direct `read`: the route never raises a direct grant (rule 17).
  20. A self-join by a retired sponsor's agent or a revoked credential: the preamble of `handleTicket` runs first (rule 16).
  21. A grant on a `private` namespace by any writer: refused in the SQL (rule 15, I-12). An administrator must change the visibility first, and that change is logged.
  22. A seat value that returns with a re-seated seat: deleted at retire (I-13).
- **Operability:** the event log records each change and each refusal that the policy makes (`RecordEvent`, as `namespace-allowed-kinds`), and each change of visibility. The console shows the effective value and its source. An operator answers "why was this refused" with the `source` field. Proposed metric: a counter of refusals by power and source. If the resolver fails, the route answers 500 and the existing internal-error log and counter apply.
- **Performance and resources:** one extra indexed query on create, delete, share, visibility change and join, never on append, read or ticket mint. The ticket path does not read `visibility`. The grant writers test one more column of the pin row that `grantPin` already reads. Create reads the display name once more, by the unique index (`uq_pin_tenant_display_name`). The policy query reads at most 9 organization rows and 9 seat rows (9 powers in v1) by primary key. Not measured. The test plan measures create latency before and after on the kind rig (isolated kubeconfig).

## 9. Test plan

- **Oracles (to be written):**
  - `TestMayUse` — the 40 examples of §6.3 and rules 1 to 8, as a table on the Go resolver (I-1, I-3, I-5). It includes a pre-capability token and a break-glass bearer (rules 1 and 3).
  - `TestMayUseReadErrorRefuses` — a store that fails makes the route answer 500 and change nothing (I-8, S7).
  - `TestDefaultsEqualToday` — a real PostgreSQL with no policy rows: create, delete, restore, share, kinds all answer as before this RFC, with the same status, text and order. It replays the existing tests of `cluster/pkg/api/permissions_matrix_test.go` with the policy store present and empty (I-4).
  - `TestKindsAnswerOrderUnchanged` — a non-administrator non-owner who sends `kinds` gets 403 `kindsAdminOnly`, with the org value off and on (rule 12, I-4).
  - `TestCreateRefusedLeavesNoPin` — a refused create leaves no pin and no claim (rule 9).
  - `TestCreateDisplayNameConflictBeforePolicy` — a taken display name answers 409 when every create power is refused, and no pin is made (rule 9, S22, example 34).
  - `TestCreateVisibilityValues` — no field gives `shared`, or `private` when `create_shared` is refused; an unknown value is 400; `public` before step 5 is 400; the answer echoes `visibility` (rule 9).
  - `TestOwnerCannotDeleteWhenRefused`, `TestAdminDeletesWhenRefused`, `TestRestoreFollowsDelete`, `TestPurgeNowUnchanged` (S1, rule 10).
  - `TestSeatValueWinsWhole` — more and less (S3, S4).
  - `TestSponsorUsesOwnValues`, `TestActAsUsesSubjectSeat`, `TestActAsAdminPassesPolicyRoutes` — (S13, example 19, §6.3 Routes).
  - `TestKindsPowerNeedsOwnership` — a grantee, a non-owner and an application's own credential stay refused with `kindsAdminOnly` (rule 12).
  - `TestAgentGateRefusesOrgValue`, `TestAgentSeatValueOpensKinds` (S5, S6).
  - `TestVisibilityChangeNeedsCreateOfTarget` (rule 11, S2, I-9).
  - `TestPrivateRefusesEveryGrantWriter` — `UpsertGrant`, `UpsertGrantKinds`, the join insert and the move re-insert write no row on a `private` pin; the API answers 409 `namespace_private` to an owner and an administrator (rule 15, I-12, examples 35).
  - `TestChangeToPrivateRefusedWithGrants`, `TestChangeToPrivateRefusedOnOwnerlessPin` (rule 11, example 36).
  - `TestPrivateGrantRace` — a grant and a change to `private` in two transactions: exactly one wins (S21, §6.4).
  - `TestVisibilityOrgReadersAgree` (name kept; it covers `public`) — the meta route, `FindByScope`, `tenantNamespaceBase` and the graph count show a `public` namespace to a seat with no grant, and the ticket route still refuses it (V1 to V4).
  - `TestSelfJoinCaseTable` — every row of the rule 17 table, as a table test (I-10, examples 25 to 27, 37, 38).
  - `TestSelfJoinWritesSourceJoin`, `TestSelfJoinIsIdempotentUnderRace`, `TestSelfJoinHoldsPinLock` (a tenant move or a change away from `public` between the check and the write writes no row), `TestSelfJoinPrivateIs404`, `TestSelfJoinOtherTenantIs404`, `TestSelfJoinAgentGate`, `TestSelfJoinTrashedRefused`, `TestSelfJoinGivesNoKinds`, `TestSelfJoinReadErrorsAre500` (pin, owner, sponsor, grant), `TestSelfJoinRunsTicketPreamble` (inactive sponsor, ended credential, cluster seat) (I-8, I-10, I-11, S16 to S20).
  - `TestJoinRowIsAFloor` — once RFC-0039 lands: a team grant added after a join wins when it gives more (rule 19, S23).
  - `TestMoveResetsPublic`, `TestMoveKeepsPrivate`, `TestReverseMoveRestoresVisibility` (M1).
  - `TestListGrantsShowsSource` (J2).
  - `TestPolicyCoversEveryRoute` — walks the route table of `server.go` and fails when a route that creates, deletes, restores, changes visibility, shares (`/api/v1/tenant/grants`), sets kinds (`…/allowed-kinds`, a grant with `kinds`) or joins is not in the list of gated routes (I-6).
  - `TestGrantWritersGuardPrivate` — a source test that fails when a statement that inserts into `statefs_grant` does not use `grantPin` or a listed exception (I-12).
  - `TestPolicyRoutesPermissions` — a matrix in the style of `permissions_matrix_test.go`: operator, break-glass bearer, administrator with and without `manage`, `act_as` with and without `admin`, owner, sponsor, grantee, application's own credential, agent, and a seat setting its own value.
  - `TestSeatRemovalDeletesSeatValues`, `TestSeatRetireDeletesSeatValues` — each of the four retire paths, then a re-seat that finds no value (S11, I-13, example 40).
  - No member test: the member code does not change.
- **Console tests:** the Policy page, the create dialog with a refused choice, the Delete button hidden by the effective value, the grant dialog on a `private` namespace, and the refusal text (`user-ui/src/org/*.test.jsx` style). Verified in the built console by screenshot.
- **Drills:** a kind-rig run (isolated kubeconfig, explicit `--context`; the ambient context is production) with a refused `delete`, a refused `create_private` and an agent seat that needs its seat value. It confirms S10 with real parley capture, and that a parley `private` session record refuses `parley grant`. No production drill.
- **Gate:** none. This is not a phase exit.

## 10. Delivery

Proposed, if Option C is ruled. Each step is usable alone, except where it says otherwise.

1. **Tables and resolver, with no routes and no gate.** Not usable alone: nothing writes a value. It lands the migration of the two tables and the retire trigger (not the columns), `policy.MayUse` and `bearerOwnsNamespace` returning the basis (S1 to S3, S6). With no rows each answer is as today (I-4). Oracles: `TestMayUse`, `TestDefaultsEqualToday`, `TestSeatRetireDeletesSeatValues`.
2. **Policy routes, `private` and `shared`, the gates for create, delete, restore, share, visibility and the kinds powers, and the CLI.** Usable with an API client and the CLI. "Non-administrators create but do not delete" works here: `create_shared` is allowed, `delete` is refused. It lands the pin columns and the move audit columns, the grant-writer guard (W1, W2), the visibility route (G7) for `private` and `shared`, M1, G1 (without `public`), G2 to G6, S4 and C2. `public` answers 400 `visibility_unavailable`. The agent gate lands here. It changes who may grant on a `private` namespace, so it MUST be reviewed as an access change. Oracles: all of §9 except the `public`, join and console oracles.
3. **The Policy page and the changed dialogs in the home console** (U1 to U5, `GET …/policy/effective`). Usable by a person with no API client. Includes the stale-text fix in U3.
4. **Clients: the CLI refusal texts, the statefs client typed errors, parley's refusal handling and `private` session records** (C1, C3, P1 without `public`, P2, P3, §6.6). Parley is another repository; it needs its own change and release. The directory works without it: a refusal reads as a 403 or a 409.
5. **`public` and self-join.** `grant.source`, `create_public`, `self_join`, the join route J1 to J3, V1 to V4, U6, and the client fields (P1 for `public`, P4). It changes who can see a namespace and who can get a grant without an administrator, so it MUST be reviewed as an access change and merged in order with RFC-0039 if that lands (W3, J4, rule 19). The ticket route does not change. Usable after it: an organization makes public channels, and seats join them. Without parley's change (P4) a person joins through the console or the CLI.
6. **Registration and documents:** `PERMISSIONS.md` (D1), the glossary, the ROADMAP row. {unverified: the ROADMAP and the glossary are not in this branch at this commit, so this draft registers nothing.}
7. **v2 powers** (cordon, durability, indexes, scope edit): each is one gate, one default and a new list in the named constraint. Only if an organization asks.

## 11. Consequences

Proposed, if adopted.

- An administrator can say "everyone creates, only administrators delete" with two settings or one CLI call. It works for every client, because the directory enforces it.
- Owner powers become data, not code. The next owner power is a name, a default and a gate call.
- An owner who is refused cannot clean up. An administrator must delete for it. Thus a seat that makes many namespaces (an agent) leaves many namespaces behind. This is the intended cost of "agents cannot delete", and it grows the trash and the namespace count.
- A refused `create_private` stops agent capture unless a seat value exists (S10). An organization that refuses it MUST set seat values first.
- A rollback of the directory removes the limits, and a `private` namespace takes grants again (§8).
- The words "private", "shared" and "public" get one meaning each in statefs. `private` takes no grant. `shared` is today. `public` is a namespace that any seat can find and join. Parley's classes stay display labels and no longer need to pretend to be access.
- Parley's session records become `private` once parley passes it (§6.6). Sharing one then needs an administrator.
- RFC-0039 Q12 ("can owners set allowed kinds") is answered here by policy, not by a fixed rule: the default stays no, an administrator can say yes for the organization or for one seat, and the agent gate makes the dangerous case explicit.
- RFC-0039 must adopt two rules of this RFC: its grant writers refuse a `private` pin (rule 15), and its resolver treats a join row as a floor (rule 19).
- No deny rules, no team value, no purge by owners.

## 12. Open questions

- **Q1.** Does "cannot delete" also block trash? Recommended: yes. Delete is the trash (`namespaces.go:1228-1241`). The `delete` power covers delete, trash and restore. Purge now already needs an administrator. A reading in which an owner can trash but not purge adds nothing: trash is the only delete an owner has.
- **Q2.** Is a change of visibility after create governed by the same policy? Recommended: yes, by its own power `change_visibility`, and a change to value X also needs `create_X` (rule 11). Otherwise each create power is a formality.
- **Q3.** Does the policy apply to agents the same as to people? Recommended: yes for create, delete, visibility and share. No for the two kinds powers and `self_join`: they need a seat value for a non-person seat (Q9). Does a `service` seat count as an agent? Recommended: yes, any kind but `person`.
- **Q4.** Does the creator keep the other owner powers when `delete` is refused? Recommended: yes, ownership stays. Share, cordon, durability, indexes and scope edit work as today (v1 gates only the listed powers). Should the policy also apply to a namespace that exists before the policy (S9)? Recommended: yes. A policy that spares old namespaces cannot be explained.
- **Q5.** Is the policy per organization only, or overridable per team later (RFC-0039)? Recommended: organization and seat now. A team value later, with the order seat, team, organization (§13). RFC-0039 Q12 is answered by this policy.
- **Q6.** What does "public" mean for access? Recommended: `public` = `shared`, and every live seat can see the namespace and can give itself the access in `join_access`. The default is `read`. The owner or an administrator can set `write` (a chat channel needs it), under `change_visibility`. Options not taken: every seat reads and writes with no grant (the operator-made pin model; it changes the ticket route and every reader, and a seat cannot leave); listed only, with no self-join. Is a namespace made by an application ever `public`? Recommended: no, since an application-created namespace is never tenant-wide (`PERMISSIONS.md:439`).
- **Q7.** Should the built-in default of `create_public` be refused? Recommended: yes. Today a non-administrator cannot make a tenant-wide namespace. If an organization wants it allowed by default for new organizations, the default of new tenants can be written at tenant creation, not the built-in default.
- **Q8.** Is `share` in v1? Recommended: yes. Without it, `create_public` refused is bypassed by granting every seat one by one.
- **Q9.** Must the two kinds powers and `self_join` need a seat value for agent seats, with no organization-wide "on" for agents? Recommended: yes (rule 6). The alternative is a plain organization value, with the risk of S5 for every agent in the organization. A middle path: a second organization value "also for agents", off by default. It is one more switch that is easy to turn on by mistake.
- **Q10.** Can the sponsor of an agent set the agent's seat value? Recommended: no. A sponsor is not an administrator. The sponsor could open the kinds powers for its agent and approve through it. Only an administrator with `manage` and the operator.
- **Q11.** Does the policy apply to applications on their own routes (`/api/v1/tenant/namespaces`) and to the namespaces that they create? Recommended: no in v1. An application's reach is its scopes, set by the operator (RFC-0019). It is limited when it acts as a seat (`act_as`). Should an application be able to create a `private` namespace on its own route? Recommended: not in v1; its namespaces are `shared` by default.
- **Q12.** Should there be a rule against a grant of kinds to one's own seat? A first draft had one. Recommended: no. It does not close the risk: an owner with `set_allowed_kinds` widens or removes the rules instead (rule 12, S5), and on a namespace with no rules the owner writes every kind today. The control is rule 6 and the choice of who owns a gate namespace (§8 Security 4).
- **Q13.** Is prior art needed before a ruling (§3)? Recommended: no. The shape (per-power value, per-seat override, administrator exempt) is small.
- **Q14.** Should an administrator be able to set a value on its own seat? Recommended: no (§6.3). An administrator is never limited, and a value that outlives a demotion is a hidden grant.
- **Q15.** Which console section holds the policy? Recommended: a new admin-only "Policy" section, with a link from the member page for the seat value.
- **Q16.** Should the home console hide a refused button, or show it with the reason? Recommended: show it disabled with the reason. A hidden button gives a user no way to learn that an administrator can change it.
- **Q17.** Is there a need for a "request" flow, where a refused owner asks an administrator to delete or to make public? Recommended: later (§13).
- **Q18.** Does a seat leave a `public` namespace by itself? Recommended: yes, later, as a route that deletes only the caller's own grant with `source = 'join'`. In v1 the owner or an administrator removes it (rule 20).
- **Q19.** Can an owner or an administrator keep one seat out of a `public` namespace? In v1: set the namespace `shared`; a seat value `self_join` refused for that seat (it blocks all joins); once RFC-0039 lands, a direct `none`, which blocks the join (rule 17). A per-namespace deny list: more code, not recommended.
- **Q20.** Does a self-join give `read` by default, and may an organization set a different default for all new `public` namespaces? Recommended: `read`, and no organization default in v1.
- **Q21.** Should agent seats self-join? Recommended: no, unless a seat value says so (rule 6). An agent that reads every public channel can read what the organization put there. Should the organization have a switch "agents may join" for all agents? Recommended: no, for the same reason as Q9.
- **Q22.** Is the join in v1 only on `public` namespaces, or also on a team basis later (a team joins a namespace)? Recommended: this RFC does not touch teams (RFC-0039 §6.3: only an administrator adds seats to a team). A seat never adds itself to a team by any route here.
- **Q23.** What happens to existing grants when a namespace changes to `private`? Options: (a) the change is refused while any seat grant or team grant exists (409 `grants_exist`); (b) the change removes them in the same transaction. Recommended: (a). A change of visibility then never removes access as a side effect. The caller sees the list and removes each grant on purpose, and each removal is a logged `DELETE` that an owner needs `share` for. (b) is one click, but it removes access that an administrator gave, through an owner who may not hold `share`. If (b) is chosen, it MUST need `share` as well, and MUST log each removed grant.
- **Q24.** With no `visibility` in the request, what does create make when `create_shared` is refused? Recommended: `private` if `create_private` is allowed, else 403 (rule 9). The answer carries the visibility, so the client knows. The other choice is a 403 that asks the client to name `private`. That breaks every old client in such an organization.
- **Q25.** How does a self-join row live beside a team grant (RFC-0039)? Recommended: the row is marked `source = 'join'`, and RFC-0039's resolver treats it as a floor under the team result (rule 19). Other choices: a separate join table that the ticket route and the grant readers also read (more readers change); or the join is refused for a seat that is in any team with a grant on the namespace (simple, but a later team grant still meets an earlier join row). RFC-0039's authors must agree.
- **Q26.** The agent gate tests the kind of the seat. A person can run an agent on a key of its own seat, and a person sponsor with `own` can set kinds on its agent's namespace and grant them to the agent (§8 Security 6). Should the kinds powers apply on the basis `owner` only, not `sponsor`? Should a key that a person mints for its own seat carry a mark that the gate can read? Recommended: basis `owner` only for the two kinds powers, in v1; the key mark is a separate RFC (sponsored credentials, RFC-0034).
- **Q27.** Should a create that loses the display-name race at `labelNamespace` unpin, as a failed claim does (`unpinAfterFailedCreate`, `appnamespaces.go:273`)? Today it leaves a claimed, unnamed namespace (`namespaces.go:551-554`, S24). Recommended: yes, as a separate fix. It is a defect today, not part of this RFC, but this RFC makes it costlier, because an owner with `delete` refused cannot clean it up.
- **Q28.** Seat values at retire: a database trigger (§6.2), or one explicit `DELETE` in each of the four retire paths? Recommended: the trigger. It covers the bulk updates and every later path. It is the first trigger in `schema.sql`. The explicit form needs an oracle that finds every `UPDATE … SET retired_at`.
- **Q29.** `sponsorAccess` (`invitations.go:672-679`) turns a read error into "no access". For a read path that refuses, this is safe. For the join route it is not, because "no access" leads to a write. The join route does its own read (rule 16). Should `sponsorAccess` return the error for every caller? Recommended: yes, as a separate fix.
- **Q30.** Should parley set its existing session and agent records to `private`? Recommended: no automatic change. New records are `private` (§6.6). An administrator can change old ones one by one. A bulk change removes no access only when no grants exist, which rule 11 already checks.

## 13. Future work

- A team value, with the order seat, team, organization — tracked in RFC-0039; revisit when an organization needs one value for a group of seats and teams exist.
- The v2 powers (cordon, durability, indexes, scope edit) — revisit when an organization asks for one.
- A "request" flow for a refused action, which sends a note to an administrator — revisit with the plugin and approval work.
- A leave route and a per-namespace deny list (Q18, Q19) — revisit when an owner needs to remove one seat from a public channel.
- A per-organization default for new seats (a value written at seat creation) — revisit if administrators repeat the same seat value often.
- A quota on the number of namespaces a seat may own — separate RFC; the policy gives no count limit.
- A policy list in the operator console as a read-only view — revisit with operator-plane work.
- Parley deriving its `shared` and `private` class from `visibility` — a parley change, after step 5.
- A mark on a key that a person mints for its own seat, so the agent gate can see an agent on a person key (Q26).
