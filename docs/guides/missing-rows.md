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

**The leader has missing rows.** A promoted member with this fault logs an
error. Look at `row_faults` of the other members. If one of them has no fault,
make it the leader with a switchover. The member with the gap then is a
follower and repairs itself.

**All members lack the rows.** Do not restart a member and do not delete a
file. Look for the rows in the WAL directory of the namespace on each member
(`blocks/<namespace>/wal/`): the name of a file is its first row. Look in your
backups too.

**Displaced rows.** Make a member without the fault the leader, so that readers
get the right rows. There is no command yet that repairs the other member. Keep
its block files, and keep the member that has the right rows.
