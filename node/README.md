# statefs node — a group member you can embed

`node.Node` is one member of a replication group. You give it two things —
an engine (your storage) and a directory client (the cluster's referee) —
and it handles everything else: who leads, who follows, when to accept
writes, when to refuse them, and how to recover after a crash.

You build your app on top of it. Your app owns auth, request handling, and
what a "state id" means. The node owns replication and leadership.

```go
eng, _ := engine.NewEngine(cfg, logger)               // your storage
dir := directory.New("http://cluster:8090", "", nil)  // the referee

n, _ := node.New(node.Config{
    GroupID:    "orders",        // the replication group
    InstanceID: "orders-node-1", // this member
    BaseURL:    "http://me:8080",
    Engine:     eng,
    Directory:  dir,
})
n.Start(ctx)
defer n.Close()

// Write path — the node decides if this member may accept the write:
result, err := n.Append(ctx, "customer-123", records)
```

## The one rule everything follows

**A node never decides it is the leader. It is told.**

Every couple of seconds the node sends a heartbeat to the directory. The
directory's answer contains two facts: *your role* and *the group's term*
(a counter that goes up by one every time leadership changes). That answer
is the only thing a node trusts about leadership. Everything below is just
reactions to that answer — or to its absence.

## The flow, start to finish

This is the exact lifecycle as implemented. Numbers match the order things
happen in.

**1. Birth.** The node starts as a follower with its door shut. It binds
its replication port, then registers with the directory as a REPLICA —
always, even if it was the leader before a restart.

**2. Following.** As a follower it asks the directory "who leads?", then
streams that leader's rows into its own engine. If a client tries to write
to it, the door answers: *"not me — go to `orders-node-2` at this address"*.

**3. Getting promoted.** The directory (or an operator) picks a new leader.
The node finds out from its next heartbeat answer: *"you are PRIMARY,
term 5"*. It stops consuming, waits for the last in-flight copy to finish,
stamps its feed with term 5, and opens the door. Writes now flow.

**4. Losing the directory (the zombie problem).** Suppose the network
breaks between a healthy leader and the directory. The directory thinks the
leader is dead and promotes someone else — but the old leader is still
happily accepting writes. Two leaders. To prevent this, every heartbeat
answer also renews a **lease**: permission to keep leading for the next N
seconds. No answers → lease runs out → the node shuts its own door
*before* the directory is even allowed to promote a replacement. The door
now answers *"I don't know who leads — ask the directory"*.

**5. Finding out what happened.** When heartbeats get through again, the
answer settles it:
   - *"still PRIMARY"* → it was a network blip. Reopen the door. Total cost:
     writes paused for the blip.
   - *"you are REPLICA, term 6"* → it was replaced while unreachable. Shut
     the door properly and go back to step 2 — but through the gate first:

**6. The rejoin gate.** A replaced leader (or even a replica that was ahead
of the new leader) may hold rows the new timeline never adopted — a
**forked suffix**. Example: the old leader accepted rows 100–110, died, and
the new leader was only at row 100. Those 10 rows exist on the old leader
only. They must not be silently kept. So before following again, the node
checks the directory's ledger: *"leadership changed at row 100"* — and if
its own log goes past that, it calls your `Reconciler` to deal with the
extra rows. No reconciler configured? It refuses to follow and says so
loudly. Bad data never wins by default.

**7. Planned handover (switchover).** `n.Switchover(ctx, "orders-node-2")`
does the polite version of a leadership change, in strict order: shut the
door (redirecting writers to the successor) → wait for in-flight writes to
finish → wait until the successor confirms it holds *every* row → only
then ask the directory to promote. If anything fails, the door reopens and
nothing happened. This ordering is why a switchover loses nothing, ever.

```mermaid
flowchart LR
    F[FOLLOWER<br/>door redirects] -->|ack says PRIMARY| P[PRIMARY<br/>door open]
    P -->|"switchover (planned)"| F
    P -->|lease runs out| Z[SELF-FENCED<br/>door says: ask the directory]
    Z -->|"ack: still primary (blip)"| P
    Z -->|ack: replaced| F
```

## Handling a refused write

When the node is not the leader, `Append` returns a `*RefusalError` that
tells your app exactly what to answer the client:

```go
res, err := n.Append(ctx, id, records)
var refusal *node.RefusalError
if errors.As(err, &refusal) {
    if t := refusal.Refusal.Target; t != nil {
        // We know who leads: send the client there.
        http.Redirect(w, r, t.BaseURL, http.StatusTemporaryRedirect)
        return
    }

    // We don't know who leads (self-fenced): client should re-resolve.
    w.WriteHeader(http.StatusServiceUnavailable)
    return
}
```

## The two plug-in points (ports)

You only need these if you want recovery to be automatic.

**`Reconciler` — "I have rows the group abandoned. What do I do?"**
Called by the rejoin gate with the namespace and the row range in question.
The built-in `DiscardRebuild` drops the whole namespace and lets the feed
rebuild it from the leader — blunt but always correct, and opt-in because
it destroys the extra rows:

```go
cfg.Reconcile = node.DiscardRebuild{Engine: eng}
```

**`Bootstrapper` — "I'm too far behind to catch up from the live feed."**
The leader only keeps recent history in its replication log. A member that
starts from zero (or fell very far behind) needs the older rows from
storage instead — **directly from the sealed blocks**, which are the real
history. That transfer SHIPPED as P10 (2026-07-27): `BlockBootstrap` fetches the leader's sealed block files over the feed connection and is the DEFAULT; without
one, the node logs the situation and waits.

It fetches the blocks with rows that the member lacks below the leader's last
sealed row, wherever they are, not only those above its head. The engine adds
only positions that no local block has, and removes a WAL file only when blocks
have each of its rows. A follower also calls `BlockBootstrap.Repair`, one time
for each leader and term, for namespaces with
[missing rows](../docs/guides/missing-rows.md).

This port is what will make the full join-from-scratch story work: a brand
new member joins as a replica, bootstraps from blocks, catches up on the
feed, and from then on is a normal member — including being promotable to
primary. That same sequence plus one `Switchover` call is also how you
migrate a group to new hardware.

## Config quick reference

| Field | What it does | Default |
|---|---|---|
| `GroupID`, `InstanceID` | which group, which member | required |
| `Engine`, `Directory` | storage + referee client | required |
| `HeartbeatInterval` | how often to check in | 2s |
| `LeaseTTL` | how long to keep leading without answers | 36s (must stay below the directory's 45s dead-timer) |
| `FollowPoll` | how often a follower looks for new namespaces | 250ms |
| `Reconcile` | forked-rows policy | nil = refuse loudly |
| `Bootstrap` | too-far-behind recovery | nil = the default `BlockBootstrap` (P10) |

One number matters: **`LeaseTTL` must be shorter than the directory's
`INSTANCE_DEAD_TTL`.** The leader must give up before the directory is
allowed to replace it — that gap is what makes two-leaders impossible.

## What's known-incomplete (v1)

- **Cold-start fork detection.** If a node crashes *and restarts*, it can't
  tell its own good rows from forked ones (that needs per-row term stamps,
  planned in P9). The gate only runs on leadership changes it sees live.
- **`DiscardRebuild` re-transfers the whole namespace.** Precise
  truncate-to-fork-point (keeping the suffix archived, not deleted) arrives
  with engine truncate support.
- **Bootstrap** shipped (P10, 2026-07-27): `BlockBootstrap` is the default — a nil `Config.Bootstrap` re-seeds from the leader's sealed blocks with zero wiring.

Scenario walkthroughs: [`docs/cluster/SCENARIOS.md`](../docs/cluster/SCENARIOS.md).
