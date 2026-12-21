# A member with missing, doubled or displaced rows

Each row of a namespace has one position, and each block holds a range of
positions. The blocks and the WAL of a member must have each position one time.

A member checks this for all namespaces when it starts, and for one namespace
after a bootstrap or a cut. It reads its list of blocks for this, and not the
blocks. `GET /status` shows the result:

```json
"row_faults": {"namespaces_missing_rows": 1, "namespaces_doubled_rows": 0, "namespaces_displaced_rows": 0}
```

| Fault | Log line | What a reader sees |
|---|---|---|
| missing | ERROR `the blocks of the namespace do not have each row at its position on this member`, with `missing` | A read inside the range gives later rows. |
| displaced | the same line, with `displaced_in` | Positions in this block and its count of rows do not agree. A read there can give other rows. |
| doubled | WARN `the namespace has rows in two blocks` | A read by position is right. A query counts the rows two times. |

The member goes on. It does not refuse these namespaces, and it stays
a member of its group.

## What a member does itself

- A follower asks its leader for the blocks with the missing rows, one time for
  each leader and term.
- Compaction merges no block across a gap or an overlap, and no displaced
  block. So the fault does not grow.

It does not repair doubled or displaced rows.

## What you do

**A follower has missing rows.** Wait for one follow round. When the log says
`the namespace has each row one time again`, the repair is complete. When the
fault stays, no block of the leader has the rows. The leader lacks them too, or
it has them only in its WAL. A WAL file goes into a block when it is full, and
at a planned stop of the leader. Restart the follower after that: it asks again.
Do not make this follower the leader before `namespaces_missing_rows` is 0.

**The leader has missing rows.** A member that gets the lead with this fault
logs an error. Look at `row_faults` of the other members. If one of them has no fault,
make it the leader with a switchover. The member with the gap then is a
follower and repairs itself.

**All members lack the rows.** Do not restart a member and do not delete a
file. Look for the rows in the WAL directory of the namespace on each member
(`blocks/<namespace>/wal/`): the name of a file is its first row. Look in your
backups too.

**Displaced rows.** A read of this member can answer other rows. You see the
fault in three places:

- `namespaces_displaced_rows` in `GET /status` is above 0. `role` in the same
  answer says if this member is the leader.
- The error at the start names the namespace and the rows (`displaced_in`).
- A member that gets the lead with this fault logs one more error, `this member
  leads and has rows of some namespaces at other positions`, with the names of
  the first namespaces.

Do this:

1. Read `row_faults` of each member. Find a follower with 0 missing and 0
   displaced rows.
2. If the leader has the fault, make that follower the leader with a switchover:
   `POST /admin/switchover` on the leader, with the cluster token and
   `{"candidate": "<instance id>"}`. If the leader has no fault, leave the lead
   there.
3. Keep the member with the fault a follower. A stop of the leader can give it
   the lead. Do step 1 again after each restart of a member and after each
   update.
4. Change the leader before another member copies blocks: before a new member
   joins, and before a follower gets a new copy or a repair of missing rows. A
   follower that copies blocks from a leader with a displaced block gets that
   block. It then answers the same other rows, also at positions where its own
   rows were right.

If each member has the fault, compare the namespaces in the log lines. The lead
is for all namespaces of the group, so no leader is right for all of them. Keep
the files of each member: one member can have the right rows of a namespace that
another member has wrong.

There is no command yet that repairs a member with displaced rows. Keep its
block files, and keep the member that has the right rows.
