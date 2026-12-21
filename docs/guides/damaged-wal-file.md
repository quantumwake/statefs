# Repair guide: a damaged WAL file

This guide tells an operator what to do when a member refuses new rows for one namespace because of a damaged WAL file. The other namespaces of the member are not affected.

Each step has one instruction. A warning comes before its step. The commands are tested: [`pkg/engine/wal_repair_guide_test.go`](../../pkg/engine/wal_repair_guide_test.go) takes them from this page and runs them.

## 1. What you see

| Where | What |
|---|---|
| Log of the member, one time at each start | `level=ERROR msg="wal recovery: a wal file cannot be read and can hold rows; …" namespace=<namespace> path=<file> error=<cause>` |
| An append | `500` with `"code": "wal_damaged"` |
| `GET /status` of the member | `damaged_wal_files` is above zero |
| A follower's log, every 10 seconds at most | `feed: stream failed; reconnecting`, with `takes no new rows: its WAL file … could not be read` |

## 2. What it means

A WAL file has the newest rows of one namespace, before they go into a block. The member writes them there and then answers the append. The name of the file is the position of its first row.

The member could not read this file when it started. It keeps the file. It takes no new rows for the namespace, because a new row would get the position of a row that is in the file. You can read all other rows.

A file that a crash cut off in its last write is not damaged. The member repairs that by itself.

## 3. Find the file

In Kubernetes, first copy the log to a file: `kubectl logs <pod> > member.log`. `LOG` is that file.

```sh
grep 'cannot be read and can hold rows' "$LOG"
```

The value of `path` is the file: `<data>/blocks/<namespace>/wal/<first row>.wal`. The value of `error` is the cause.

## 4. Decide

1. Read the cause. If it is `permission denied`, `input/output error` or `row count: …`, the file can be good. Remove the cause and restart the member. Stop here if the error does not come back: the member has each row again. Rows behind the file are not put into blocks while the file cannot be read, so that this works. If the cause is `the file is good, but later rows are sealed`, the member cannot put the rows back: go on with step 2.
2. Read the head (`total_rows`) of the namespace on each other member of the group.
3. If another member has more rows, that member has rows that this one lost. If the damaged member is the primary, make the other member the primary first. Then the damaged member is a follower, and it gets the rows from the new primary after the repair.
4. If no other member has more rows, the rows in the file are only in the file. The repair takes them away from the namespace.

> **WARNING:** Do not delete the file. No tool restores rows from it, but its good rows can still be read with the format in [`pkg/wal`](../../pkg/wal).

## 5. Repair

Do these steps on the damaged member. In Kubernetes, open a shell in the pod: `kubectl exec -it <pod> -- sh`. The member can run.

Set `FILE` to the path from step 3. Set `SAFE` to a directory outside `<data>/blocks`, for example `/data/damaged`.

```sh
NAMESPACE=$(basename "$(dirname "$(dirname "$FILE")")")
mkdir -p "$SAFE/$NAMESPACE"
mv -n "$FILE" "$SAFE/$NAMESPACE/"
sync
```

Look if the directory has files with a higher number:

```sh
ls "$(dirname "$FILE")"
```

- No higher number: the repair is complete. A restart is not necessary. A follower goes on in 10 seconds at most.
- A higher number, on a follower: this copy has a gap that the feed cannot fill. Stop the member, give it an empty data volume, and start it. It copies all namespaces from the primary.
- A higher number, on the primary: the member keeps the rows behind the damaged file. The positions of the lost rows stay empty. A page that is inside this gap answers `503 rows_unavailable`: start the read behind the gap. A longer page steps over the gap and does not say so: `next_offset` is then larger than the start plus the number of rows. A client that counts rows to get a position is wrong from there on.

## 6. Check

1. Append a row, or wait for the next one. The append is accepted.
2. Look for this line in the log: `the damaged wal files of the namespace are gone; it takes rows again`.
3. `GET /status` answers `"damaged_wal_files": 0`.
4. Compare the head of the namespace on each member. The heads become equal.

A follower that had more rows than the new head puts them into `<data>/blocks/<namespace>/forked/` and does not delete them.

Copy `SAFE` to a place outside the member. Keep it until you know that nobody needs the rows.

## 7. A file that was cut

A second line can come at a start:

`level=ERROR msg="wal recovery: a damaged record stands before whole rows; …" path=<file> copy=<file>.kept-1 next_row=<position>`

One record inside the file is damaged, and there are good rows before and behind it. The member keeps the good rows before it, takes new rows from `next_row` on, and does not serve the ones behind it. The whole file, as it was, is in `copy`. No step is necessary to make the namespace work. Move `copy` to a safe place if you need its rows.
