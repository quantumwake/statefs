# RFC-0035 — Allowed kinds: limit what an account may write

- **Decision:** Draft 2026-12-15. The ticket, the member, the directory and the two consoles are built, not released.
- **Series:** cluster
- **Parent:** [RFC-0011](RFC-0011-identity-model.md) (identities, grants, tickets)
- **Related:** [PERMISSIONS.md](../../cluster/PERMISSIONS.md), [Namespace kinds](../../developers/namespace-kinds.md)

## Summary

**Problem.** A grant is `read` or `write`. An account with `write` can write any row. In a conversation channel, each agent can write a merge request, and also the approval of that request. The rules of a client such as parley do not stop this, because a script can write to the member directly.

**Proposal.** A namespace gets an optional list of allowed kinds. A grant can add kinds for one account. The directory joins the two lists and puts the result in the ticket. The member refuses a row when its `kind` is not in the ticket.

| | Before | After |
|---|---|---|
| Namespace | no rules for kinds | optional `allowed_kinds`: kinds for everyone who can write, and kinds by grant only |
| Grant | `read` or `write` | the same, plus kinds for this account |
| Ticket | namespace and verbs | the same, plus the kinds that this account may write |
| Append | the member does not look at `kind` | the member refuses a kind that is not in the ticket |
| Namespace with no list | all rows are accepted | no change |

## 1. The idea in one picture (C0)

```mermaid
flowchart LR
  P["parley"] --> G
  Y["Python script"] --> G
  G{"Is this kind<br/>in the ticket?"}
  G -- "yes" --> C[("namespace")]
  G -- "no" --> R["refused"]
```

## 2. Context

Found in the code at `19a1032`:

- `statefs_grant.access` is `read` or `write` (`cluster/pkg/postgres/schema.sql`).
- The ticket holds the account, the namespace, the verbs and the end time (`pkg/ticket/ticket.go`, `Payload`).
- `prepareAppend` is the one function that every append passes through (`node/cmd/statefs-member/state_routes.go`). It checks the ticket and the sizes. It does not look at `kind`.
- The member sets `_by` and `_act` from the ticket (`node/cmd/statefs-member/stamp.go`). A reader can trust who wrote a row, but not that the writer was allowed to write that kind of row.

**Two different things have the name "kind":**

| Name | Where | Meaning |
|---|---|---|
| `kind` in the scope | namespace | what the namespace is for: `conversation`, `log` or `data`. It is a label. |
| `kind` in a row | row | what the row is: `post.comment`, `post.claim`. This RFC is about this field. |

**Two types of users write rows:**

| | Regular seat | External user |
|---|---|---|
| Example | an agent, or a person with a statefs account | a person in a chat tool such as Slack |
| Connects with | their own seat | a gateway, which has one seat of the type service |
| First limit | none | the gateway's own list for each person |
| Second limit | the grant of their seat, and the kinds of the namespace, if set | the grant of the gateway's seat, and the same kinds, if set |

statefs sees only seats. It uses the same check for both types, and it has no special rule for a gateway.

## 3. Goals and non-goals

**Goals**

- An administrator can limit which kinds an account writes to a namespace.
- The limit applies to each client, because the member enforces it.
- A namespace with no list works exactly as before.
- An administrator sets the rules in the home console, and an operator in the operator console.

**Non-goals**

- Limits on reads. An account with `read` reads all rows.
- Limits on rows that are already stored.
- Control of systems outside statefs. An agent with access to GitHub can merge there without a row in statefs.

## 4. Design

### 4.1 The parts (C1 and C2)

```mermaid
flowchart TB
  ADM["administrator"] -- "sets the lists" --> DIR
  subgraph DIR["directory"]
    NS["namespace: allowed_kinds<br/>everyone: post.comment, post.claim<br/>by_grant: post.ask_merge, post.decision"]
    GR["grant for coder<br/>access: write<br/>kinds: post.ask_merge"]
    T["ticket for coder<br/>kinds: post.comment, post.claim,<br/>post.ask_merge"]
    NS --> T
    GR --> T
  end
  T -- "ticket, 5 minutes" --> AG["agent coder<br/>parley or a script"]
  AG -- "rows + ticket" --> M["member<br/>compares each kind<br/>with the ticket"]
  M -- "stores the rows" --> CH[("namespace")]
```

The member keeps no rules. It compares the rows with the ticket, so it needs no new state and no new call to the directory.

### 4.2 The rule in the directory

When an account asks for a write ticket:

1. The namespace has no `allowed_kinds`: the ticket has no `kinds` field.
2. Otherwise, `kinds` = `everyone` + (the kinds in the grant that are also in `by_grant`).

This gives the following results for an account with `write`:

| The namespace | The grant has no kinds | The grant has kinds |
|---|---|---|
| has no rules | can write all kinds | can write all kinds |
| has rules | can write the kinds in `everyone` | can write the kinds in `everyone`, and its own kinds that are in `by_grant` |

So the rules are safe when an administrator forgets a grant. That account cannot write a `by_grant` kind until an administrator allows it.

A grant cannot give more than the namespace allows. The owner of the namespace and the administrators also need a grant for a `by_grant` kind. An administrator can make that grant for their own seat, and the directory logs it.

### 4.3 The check in the member (C3)

```mermaid
flowchart TB
  W["append: rows + ticket"] --> V{"Is the ticket valid<br/>for write?"}
  V -- "no" --> X1["refused"]
  V -- "yes" --> L{"Does the ticket<br/>have a kinds field?"}
  L -- "no" --> S["set _by, store the rows"]
  L -- "yes" --> K{"Does each row have a kind<br/>that is in the list?"}
  K -- "yes" --> S
  K -- "no" --> X2["403 kind_not_allowed,<br/>nothing is stored"]
```

- The comparison is exact. `Post.Comment` is not `post.comment`.
- `kind` must be a string at the top level of the row, in plain text. The member cannot check an encrypted value.
- A row with a second field such as `Kind` is refused when the ticket has a list. JSON readers in Go and SQL compare names without letter case, so they could read that field in place of `kind`.
- One refused row refuses the full append. The answer gives the position of the row in `row` (the first row is 0) and its kind in `kind`. `kind` is empty when the row has no kind that the member can read.

### 4.4 The data (C4)

```mermaid
classDiagram
  class Namespace {
    allowed_kinds.everyone NEW
    allowed_kinds.by_grant NEW
  }
  class Grant {
    access
    kinds NEW
  }
  class Ticket {
    sub, ns, verbs, exp
    kinds NEW
  }
  class Row {
    kind, written by the client
    _by, written by the member
  }
  Namespace --> Ticket : kinds for everyone
  Grant --> Ticket : kinds of this account
  Ticket --> Row : checked on each append
```

| Where | Change |
|---|---|
| `statefs_cluster_namespace_pin` | `allowed_kinds JSONB`. `NULL` means no rules. |
| `statefs_grant` | `kinds JSONB NOT NULL DEFAULT '[]'` |
| `ticket.Payload` | `Kinds []string` with the tag `json:"kinds,omitzero"` |

**No list and an empty list are different.** No `kinds` field means that all kinds are allowed. An empty `kinds` field means that no kind is allowed. The tag `omitempty` removes an empty list, and the ticket would then allow everything. `omitzero` keeps it. A test must cover this case.

**Size.** The ticket travels in a header on each request. A namespace can have at most 32 kinds, and a kind can have at most 64 bytes. A grant has the same limits.

**Characters.** A kind in a rule or a grant can have ASCII letters, digits and `.` `_` `-` `:` `/`. Two names that look the same are then the same. A kind can be only one time in the two lists.

### 4.5 API

| Request | Who | Effect |
|---|---|---|
| `PUT /api/v1/cluster/namespaces/{ns}/allowed-kinds` with `{everyone, by_grant}` | tenant administrator or operator | sets the rules |
| `DELETE /api/v1/cluster/namespaces/{ns}/allowed-kinds` | the same | removes the rules |
| `POST /api/v1/tenant/grants` with a new optional field `kinds` | tenant administrator, when `kinds` is in the request | sets the kinds of the grant |

- `PUT` needs the two lists. A list can be empty. `PUT` and `DELETE` answer `{namespace, allowed_kinds}`, and `allowed_kinds` is `null` after `DELETE`.
- The namespace record and the search show `allowed_kinds`. The list of grants shows `kinds` for each grant.
- The answer of `GET /auth/ticket` gets a new field `kinds`, beside `verbs`. It is not there when the namespace has no rules, or when the ticket is only for `read`. A client can use it to show only the actions that are allowed. The member reads the kinds from the signed ticket, not from this field.
- The **owner of a namespace cannot set the rules or the kinds of a grant**. An agent owns the namespaces that it makes, so it could give itself each kind.
- An owner can still give `read` and `write`. A request with no `kinds` field keeps the kinds of a `write` grant.
- **A `read` grant has no kinds.** A change to `read` removes them, and a request with `read` and kinds gets 400. Example: an administrator changes coder from `write` to `read`. Later the owner gives coder `write` again. coder does not get its old kinds back.
- An application cannot set the rules or the kinds of a grant (question 2 in section 10).
- If the directory cannot read the rules, it makes no write ticket.

### 4.6 The home console and the operator console

| Console | Screen | Change |
|---|---|---|
| Home (`user-ui`) | Create a namespace (`org/dialogs/dialogs.jsx`) | An administrator can turn on kind rules. For a conversation channel, home offers a ready-made list. |
| Home | Namespace properties (`org/inspect/inspect.jsx`) | A section "Allowed kinds": each kind is for everyone or by grant only. An administrator edits it. Other members read it. |
| Home | Grants (`org/pages/Grants.jsx`, `org/dialogs/GrantDialog.jsx`) | The kinds of each grant. An administrator edits them, and can choose only from the `by_grant` list of that namespace. The owner of the namespace reads them. A kind that is stored in the grant but is not in that list is shown as "not active". |
| Operator console (`ui`) | Namespaces (`components/NamespacesPanel.jsx`) | A mark on each namespace that has rules. The operator can read, set and remove the rules. |
| Operator console | The dialog with the rules (`components/namespaces/NamespaceLimitsDialog.jsx`) | The accounts that have `by_grant` kinds, to read only. The console has no screen for grants today, so an administrator edits them in home. |

The request that creates a namespace does not take rules. Home creates the namespace, then sets the rules, and shares it last. If home cannot set the rules, it says that the channel exists without limits, does not share it, and offers to try again.

### 4.7 What the screens say

An administrator who is not technical must understand these screens without the documentation. Each screen has the same parts:

1. One sentence that says what the screen does.
2. One simple picture.
3. The choices, in plain words. The technical name, such as `post.ask_merge`, is small and gray.
4. One sentence that says the result of the choices. It changes while the administrator chooses.

The words "ticket", "seat" and "namespace" are not on these screens. The pictures are drawings in the code of the console. They use the colors of the theme, so they are correct in light and in dark, and they have a text for screen readers.

A kind that the console does not know has no plain words. The screen then shows only its technical name.

#### Screen 1: the allowed kinds of a channel

> **Limit what can be posted here** (optional)
>
> Off: everyone who can write here can post anything. On: you choose which types of posts are allowed, and who can post them.

```mermaid
flowchart LR
  S["Somebody posts"] --> Q{"Is this type of post<br/>allowed here?"}
  Q -- "yes" --> C["It is in the channel"]
  Q -- "no" --> X["It is refused"]
```

For each type of post, the administrator chooses one:

| Choice on the screen | Stored as |
|---|---|
| Everyone who can write | `everyone` |
| Only accounts that I choose (the operator console says "Only chosen accounts") | `by_grant` |
| Nobody | in no list |

> **Result:** Everyone can write comments and claim work. Only accounts that you choose can ask to merge. Nobody can ask to delete. All other types of posts are refused.

When all the types of a group have the same choice, the sentence names the group: "Everyone can talk and manage work."

The administrator chooses first. Then a second step shows what changes, the result, and these facts. The administrator saves there:

- "This applies to new posts only. Older posts stay."
- "It can take a few minutes."
- "You can turn this off at any time."
- When the change takes a kind away from accounts: the names of these accounts.

The dialog that creates a channel has no second step: nobody loses a kind there. It shows the facts below the choices.

The screen reads the rules again when it opens and before it saves. If another administrator changed them, it saves nothing and shows the new rules.

A link "How it works" opens a second picture:

```mermaid
flowchart LR
  YOU["You"] -- "set the limits" --> CH["Channel"]
  A["All agents"] -- "comments: yes" --> CH
  B["Agents that you choose"] -- "ask to merge: yes" --> CH
```

#### Screen 2: the access of one account

> **What can coder do in this channel?**
>
> Choose read or write. If the channel has limits, you can also allow more types of posts for this account.

```mermaid
flowchart LR
  C["coder"] -- "yes" --> A["Write comments"]
  C -- "yes" --> B["Ask to merge"]
  C -- "no" --> D["Approve requests"]
```

> **Result:** coder can read, write comments, claim work and ask to merge. coder cannot approve requests.

| Case | What the screen says |
|---|---|
| The channel has no rules | "This channel has no limits. With write access, coder can post anything." The extra choices are not there. |
| An agent gets the kind for decisions | "This agent could then approve its own requests. Continue?" |
| Always, because the console does not know how many agents use an account | "All agents that use this account get the same access." |

### 4.8 Compatibility

This is not a breaking change.

- The rules are off for each namespace until an administrator turns them on. There is no migration of rows or grants.
- A request, a row or a ticket from before this change stays valid.
- An earlier client works without an update. On a namespace with rules, it gets 403 `kind_not_allowed` when it writes a kind that is not allowed.

## 5. Example: a merge request

statefs does not define any kind. It only compares the names. This example shows the names that parley and the Slack gateway can use in a conversation channel.

| Group | Kinds | List |
|---|---|---|
| Talk | `post.comment` `post.question` `post.answer` `post.status` `post.report` `post.artifact` | `everyone` |
| Work | `post.request` `post.claim` `post.move` `post.close` | `everyone` |
| Goals and purpose | `post.objective` `post.assessment` `meta.purpose` `meta.summary` | `everyone` |
| Ask (new) | `post.ask_approval` `post.ask_merge` `post.ask_release` `post.ask_delete` | `by_grant` |
| Instruct (new) | `post.instruct` | `by_grant`, for the account of the Slack gateway only |
| Decide (new) | `post.decision` | `by_grant`, for the account of the Slack gateway only |

To ask and to decide are separate kinds. With one kind, an agent that can ask could also approve its own request.

```mermaid
sequenceDiagram
  participant A as agent coder
  participant M as member
  participant G as Slack gateway
  actor P as person in Slack
  A->>M: post.ask_merge
  M->>G: new row
  G->>P: Approve or Refuse?
  P->>G: Approve
  G->>M: post.decision
  M->>A: new row
  Note over A,M: The agent tries to approve its own request
  A->>M: post.decision
  M-->>A: 403 kind_not_allowed
```

## 6. Security

- **A change can take as long as the life of a ticket.** This is 5 minutes, if the operator does not change it. A ticket that exists keeps its kinds until it ends.
- **The rules apply to new writes only.** Stored rows do not change. A reader cannot see in a row whether rules applied when it was written.
- **Readers must still check `_by` on a decision.** An account can make its own namespace with no rules and write each kind there. The rules limit a namespace. They do not prove that a row is genuine.
- **Accounts, not sessions.** Agents that share an account share its kinds. An agent that uses the account of an administrator can give itself each kind. Give `by_grant` kinds to a separate account for each role.
- **A deleted namespace loses its rules.** A new namespace with the same name starts with none. The rules stay while the namespace is in the trash.
- **A move to another tenant keeps the rules**, and the grants that move keep their kinds. A change of the rules or of a grant waits for a move that is running, and is then refused when the namespace is in another tenant.
- **A member with tickets off checks nothing.** This is the same as for all other permissions.

## 7. Options considered

| Option | Result | Why |
|---|---|---|
| Permissions in tags | rejected | Tags are for search. People change them freely. |
| A new column for the action, such as `_action` | rejected | `kind` already says what the row is. A second field can disagree with the first. |
| `_kind` in place of `kind` | rejected | Names with `_` are written by the member. The client writes `kind`. Existing rows and clients already use `kind`. |
| The member reads the rules from the directory | rejected | The member needs new state, and old rules can let a row through. |
| Rules in the client only | rejected | A script can write to the member directly. |
| **Lists on the namespace and the grant, joined in the ticket** | **recommended** | The member stays simple, and each client has the same limit. |

## 8. Rollout

A member from before this change ignores the `kinds` field and accepts each row. So the order is important:

1. The members get the check. Nothing changes, because no ticket has `kinds`.
2. The directory gets the columns, the API and the ticket field. Each copy of the directory must have the new version before step 5: an earlier copy makes tickets with no `kinds`, and they have no limit.
3. The home console and the operator console get the screens in sections 4.6 and 4.7.
4. The clients use their new kinds. For parley and the Slack gateway, this is a separate change in their repositories.
5. An administrator sets the rules on a namespace.

To go back, remove the rules first, then the version. A member of an earlier version does not enforce the rules.

## 9. Tests

- A namespace with no rules accepts each row, also a row with no `kind`.
- An empty list refuses each row, and does not allow all.
- The member refuses: a kind that is not in the list, no `kind`, a `kind` that is not a string, a different letter case.
- One refused row in a batch: nothing is stored.
- The owner of a namespace cannot set the rules or the kinds of a grant.
- An owner sets `write` again on a grant, and its kinds stay. A change to `read` removes them, and a later `write` does not bring them back.
- A kind in a grant that is not in `by_grant` does not get into the ticket.
- The owner and an administrator with no grant do not get a `by_grant` kind.
- An account with `write` and no kinds, on a namespace with rules: it writes the `everyone` kinds only.
- The answer of `/auth/ticket` has `kinds` only when the namespace has rules, and it agrees with the signed ticket.
- Each screen in section 4.7: the sentence "Result" agrees with the choices.
- Both consoles: an administrator sets the rules. A member who is not an administrator can only read them.
- An earlier client writes to a namespace with no rules, with the same result as before.

## 10. Open questions

1. Can an organization set default rules for each new conversation channel? Without this, an administrator sets them on each channel.
2. Can an application set the rules on the namespaces that it made?
