# RFC-0012 — The identity graph console

- **Status:** ADOPTED 2026-09-06.
  Builds on [RFC-0011](RFC-0011-identity-model.md) (the model) and the
  studio shell shipped in v0.5.3.

## 1. Thesis

The identity model IS a graph — a DAG, since one identity may be seated
in several tenants — so the console should show it as one and let the
user navigate it: tenant → members (person | service) → credentials
(with capabilities) and live sessions → grants → namespaces. Lists and
panels flatten relationships the user has to reconstruct in their head;
the graph carries the structure, the inspector carries the detail, and
tables carry only volume.

## 2. The graph

```mermaid
flowchart LR
    T["TENANT<br/>demo"]
    T --> P["MEMBER · person<br/>alice · admin"]
    T --> S["MEMBER · service<br/>etl"]
    P --> PW["password"]
    P --> K1["api key · notebooks<br/>read · write"]
    K1 --> SE["session<br/>until 14:32"]
    S --> PK["public key · host-1<br/>read · write (enrolled)"]
    S --> G["grant · read"]
    G --> N["NAMESPACE<br/>Trades 2026"]
    P -. "owns" .-> N
```

Layered left→right — tenant · members · credentials/grants · namespaces
— the way the operator console's `ClusterGraph` layers cluster · group ·
member. Roots: the **operator console** roots at every tenant (search
prunes); the **tenant console** roots at the acting tenant. A person in
two tenants appears once with two seat edges (operator view).

## 3. Interactions (navigation, not just display)

| Gesture | Meaning |
|---|---|
| click node | select → the right-hand INSPECTOR shows properties + actions (kept from v0.5.3; node bodies stay small) |
| expand / collapse | children lazy-render; a node with many children collapses to a "N namespaces" summary node that opens a filtered list |
| `+` on a tenant node | seat a member (dialog) |
| `+` on a member node | issue an api key · register a public key · mint an enrollment token |
| **drag member → namespace** | create a GRANT (verb picker on drop) — the gesture panels cannot express |
| click a grant edge | inspect / revoke |
| session node | shows the credential that minted it and its expiry; ages out live |
| focus / breadcrumb | zoom to a subtree; climb back |

The SQL workspace stays a workspace (Query tab); the graph replaces the
list panels and the overview, not the editor.

## 4. Backend

1. **Aggregate read** — one call per root so the canvas is not 4×N
   requests: `GET /api/v1/tenant/graph` (acting token; admins see every
   member, credential, grant, session; a non-admin sees their own seat,
   credentials, sessions, and the namespaces visible to them) and the
   operator form `?tenant=<slug>`. Payload: `{tenant, members[],
   authenticators[], grants[], namespaces[], sessions[]}` — the existing
   store reads, joined server-side.
2. **Sessions are the one thing v2 does not store.** Acting tokens are
   stateless JWTs; to show "a token was issued for this credential until
   14:32" — and to have a revocation list later — the exchange now writes
   a `statefs_token_issue` row (`jti`, identity, membership,
   authenticator, kind, issued_at, expires_at) and stamps `jti` on the
   token. Live sessions = rows with `expires_at > now()`. Revocation by
   jti is the recorded follow-up (a small deny-list check at bearer
   validation).

## 5. Boundaries (2026-09-06)

The canvas is `@quantumwake/kgraph`; the chrome is `terminal-ux-*`.
The **entity nodes are statefs code** — domain components shared by
`ui/` and `user-ui/` — NOT library components: generic capability goes
up to the libraries, domain shapes stay in the product. If building
this exposes a genuinely generic gap (a collapsible summary node, an
edge-label kit) that goes up; tenant/member/credential nodes do not.

## 6. Delivery

1. ✅ Backend (v0.5.5): `statefs_token_issue` + `jti` on every acting
   token; `GET /api/v1/tenant/graph` (admin: everything; non-admin: own
   seat, credentials, sessions, grants + the tenant's namespaces).
2. ✅ Tenant console (v0.5.5): the graph replaces the left panels + the
   overview; inspector and Query stay. `user-ui/src/graph/IdentityGraph.jsx`
   — nodes, edges, layered layout, gestures; App.jsx holds the dialogs the
   gestures open and one inspector view per node kind.
3. Operator console: tenants tab → the multi-tenant graph on the same
   components (lift `graph/` to a shared statefs web package then).
4. Later: revocation by jti; drag-to-grant analogues for enrollment.

### 6.1 As built — layout and gesture notes

- Columns: tenant · members · credentials · sessions; the **namespace
  column sits beneath the credentials**, so grant/ownership edges dive
  through the member→credential gutter instead of crossing the credential
  and session nodes (first cut had them in a fifth column — unreadable).
- kgraph resolves edge ends from the handle id suffix (`-2` left, `-3`
  right); a connection starts on a mousedown on the 8-px source dot and
  lands via `closest('[data-handleid]')` — so the namespace node's frame
  carries the target handle's `data-*` attributes and a drop **anywhere
  on the node** is a grant. Nothing library-side had to change.
- Members expand by default while the tenant has ≤ 24 credentials;
  beyond that only the viewer's seat opens. Namespaces beyond 14 collapse
  to a summary node that opens the filterable list in the inspector;
  namespaces with a grant or owner edge always draw.
- The canvas re-reads `/graph` every 30 s so session nodes age out.

## 7. Revision — counts on the canvas, lists behind a click (2026-09-07)

**Problem.** The canvas fills up fast: it cannot draw every namespace
and session, and there may be millions. **Decision.** Namespaces and
sessions show as a list when their node is clicked.

- **On the canvas**: tenant → members → credentials as nodes (bounded by
  seats and keys); **one `sessions` node per member** carrying its live
  count; **one `namespaces` node per tenant** carrying the count. A
  member's relation to namespaces is one labelled edge into that node —
  `owns 3 · read 2 · write 1` — and clicking it lists that member's grants.
- **Behind a click**: `GET /api/v1/cluster/namespaces?q=&limit=&offset=`
  (name or id search; empty q lists all) and `GET /api/v1/tenant/sessions?
  membership=&limit=&offset=`, both **capped at 1,000 per page**
  (`postgres.PageCap`, echoed as `page_cap`); the inspector pages with
  "more" and stops at the cap with "refine the search".
- `/graph` no longer ships lists of namespaces or sessions: it carries
  `namespace_count`, `owned_counts` and `session_counts` per membership.
  A namespace's record is fetched when selected; the SQL workspace's
  namespace select is a server search.
- **Drag-to-grant** targets the namespaces node; the dialog then asks
  which namespace (search) and which verb.
- Shipped v0.5.13.
