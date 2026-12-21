# Repair guide: a damaged WAL file

This guide tells an operator what to do when a member refuses new rows for one namespace because of a damaged WAL file. The other namespaces of the member are not affected.

Do the sections in order. Each step has one instruction, and a warning comes before its step. The commands that move files are only in section 5, under the case that they are for: find your case first. The commands are tested: [`pkg/engine/wal_repair_guide_test.go`](../../pkg/engine/wal_repair_guide_test.go) takes them from this page and runs them.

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

## 3. Find the file and its rows

In Kubernetes, first copy the log to a file: `kubectl logs <pod> > member.log`. `LOG` is that file.

```sh
grep 'cannot be read and can hold rows' "$LOG"
```

The value of `path` is the file: `<data>/blocks/<namespace>/wal/<first row>.wal`. The value of `error` is the cause.

Set `FILE` to that path. If the log names more than one file of the namespace, use the one with the lowest number. Look at the other files of the namespace:

```sh
ls "$(dirname "$FILE")"
```

The damaged range starts at the number in the name of the damaged file. It ends before the next higher number in this list. If there is no higher number, all rows from the first one on are in the range.

The number of rows that a member has (`total_rows`) is in each answer of `GET /api/v1/state/<namespace>`. The role of a member is `role` in `GET /status`.

## 4. Decide

> **WARNING:** Do not stop or restart a primary before you did steps 1 to 5. Its stop can start an automatic promotion. The directory promotes a member that has as many rows of each namespace as the last primary reported. A primary that lost the end of a namespace (section 2 or section 7) reports a lower number of rows than before. A member with fewer rows than the group had can then become the primary.

> **WARNING:** Do not delete the damaged file. No tool restores rows from it, but its good rows can still be read with the format in [`pkg/wal`](../../pkg/wal).

> **WARNING:** Do not empty the data volume of a member to repair one namespace. A volume can have the only copy of rows: rows that no other member has, a `forked/` directory, a `.kept-` copy. Case D in section 5 says what to check first.

1. Read the damaged range on each other member of the group: `GET /api/v1/state/<namespace>?offset=<first row>&limit=1000`, at the address of that member, page after page. A page with no rows, or the answer `503 rows_unavailable`, says that the member does not have them. A page can also step over rows that are not there: `next_offset` is then larger than the start plus the number of rows. **Do not compare only the heads (`total_rows`).** A member with a lower head, or with the same one, can have rows of the damaged range.
2. Look for a directory `<data>/blocks/<namespace>/forked/` on each other member. A follower with more rows than its primary moves the extra rows there when it connects. So the rows of the damaged file can be there already (section 8).
3. Write the rows of the damaged range that you find on another member to a file outside the group. Do this before the repair.
4. Write down which member has the most rows of the damaged range, and the rows behind it. If the group needs a new primary before the repair is complete, only this member is a good one for this namespace.
5. Before each promotion, compare the other namespaces too: the new primary is the primary of all namespaces of the group. If the old primary runs, use a planned switchover (`POST /admin/switchover` on the primary, with the cluster token and `{"candidate": "<instance id>"}`). It waits until the new primary has each row that the old one has now. It does not know the rows of the damaged range: for those, use the result of step 4.
6. Read the cause. If it is `permission denied`, `input/output error` or `row count: …`, the file can be good. Remove the cause and restart the member. Stop here if the error does not come back: the member has each row again. If it was the primary and another member is the primary now, look also for `forked/` on this member. Rows behind the file are not put into blocks while the file cannot be read, so that this works. If the cause is `the file is good, but later rows are sealed`, the member cannot put the rows back: go on with step 7.
7. Decide who is the primary during the repair:

| The rows of the damaged range are | Then |
|---|---|
| all on another member, and that member also has each row behind the range that this member has | If this member is the primary, make the other member the primary first (steps 4 and 5). This member is then a follower. After the repair it gets the rows from the new primary. |
| on another member, but this member has rows behind the range that the other one does not have | No member has all rows, and no tool puts the two together. Keep the file from step 3. |
| only in `forked/` of another member | Keep that directory. See section 8. |
| on no other member | They are only in the damaged file. The repair takes them away from the namespace. |

## 5. Repair

**Find your case first. Each case has its own commands. Do not use the commands of another case.** Use the role that the damaged member has now, after section 4.

There are rows behind the damaged file in two conditions: a file has a higher number (section 3), or the cause was `the file is good, but later rows are sealed`.

| Role | Rows behind the damaged file | Case |
|---|---|---|
| primary or follower | none | A |
| primary | in files, or in blocks | B |
| follower | in files with a higher number only | C |
| follower | in blocks: the cause was `the file is good, but later rows are sealed` | D |

> **WARNING:** On a follower, do not move the damaged file while a file with a higher number is there. The member would take rows behind the gap, and the lost rows would not come back.

If the damaged member is the primary (case A or B), look at each follower before you move a file. Read `total_rows` of the namespace on the follower and on the primary. If the follower has more, it is not connected to this primary. Then do one of these before the repair:

- Make that follower the primary (section 4), if it has the rows that this member lost.
- Or start it, and wait until it has the same number as the primary. It moves its extra rows to `forked/`.

If you cannot reach a follower, see "A follower that was not connected" in section 6.

Do the steps of your case on the damaged member. In Kubernetes, open a shell in the pod: `kubectl exec -it <pod> -- sh`. Set `SAFE` to a directory outside `<data>/blocks`, for example `/data/damaged`. `FILE` is the damaged file in all cases.

`mv -n` does nothing, and says nothing, if `SAFE` has a file with that name already. The commands then answer `STOP`: use another directory for `SAFE`.

### Case A: no rows behind the damaged file

Use this case only if the cause is not `the file is good, but later rows are sealed`. The member can run. Move the damaged file:

```sh
LAST=$(ls "$(dirname "$FILE")" | grep '^[0-9]*\.wal$' | sort | tail -n 1)
if [ "$LAST" = "$(basename "$FILE")" ]; then
  NAMESPACE=$(basename "$(dirname "$(dirname "$FILE")")")
  mkdir -p "$SAFE/$NAMESPACE"
  mv -n "$FILE" "$SAFE/$NAMESPACE/"
  sync
  if [ -e "$FILE" ]; then echo "STOP: the file is still there"; else echo "the file is gone"; fi
else
  echo "STOP: a file with a higher number is there, or FILE is wrong. Nothing was moved"
fi
```

Check that the answer is `the file is gone`. The repair is complete. A restart is not necessary. A follower goes on in 10 seconds at most.

### Case B: the primary, with rows behind the damaged file

The member can run. Move only the damaged file:

```sh
NAMESPACE=$(basename "$(dirname "$(dirname "$FILE")")")
mkdir -p "$SAFE/$NAMESPACE"
mv -n "$FILE" "$SAFE/$NAMESPACE/"
sync
if [ -e "$FILE" ]; then echo "STOP: the file is still there"; else echo "the file is gone"; fi
```

Check that the answer is `the file is gone`. The member keeps the rows behind the file. The positions of the lost rows stay empty. A page that is inside this gap answers `503 rows_unavailable`: start the read behind the gap. A longer page steps over the gap and does not say so: `next_offset` is then larger than the start plus the number of rows. A client that counts rows to get a position is wrong from there on.

### Case C: a follower, with files that have a higher number

The feed cannot fill a gap. The member must give up the rows behind the gap too, and get them again from the primary.

1. Read the rows behind the damaged range on this member and on the primary. If the primary does not have each of them, write them to a file. They can be rows that this member took when it was the primary.
2. Move the files with a higher number. These commands do not move the damaged file: while it is there, the namespace takes no rows.

```sh
NAMESPACE=$(basename "$(dirname "$(dirname "$FILE")")")
mkdir -p "$SAFE/$NAMESPACE"
BEHIND=no
LEFT=0
for f in "$(dirname "$FILE")"/*.wal; do
  if [ "$BEHIND" = yes ]; then
    mv -n "$f" "$SAFE/$NAMESPACE/"
    if [ -e "$f" ]; then LEFT=$((LEFT+1)); fi
  fi
  if [ "$f" = "$FILE" ]; then BEHIND=yes; fi
done
sync
if [ "$BEHIND" = no ]; then echo "STOP: FILE is wrong. Nothing was moved"
elif [ "$LEFT" != 0 ]; then echo "STOP: $LEFT files are still there"
else echo "only the damaged file is left"; fi
```

3. Check that the answer is `only the damaged file is left`.
4. Restart the member.
5. Check that `total_rows` of the namespace on this member is not higher than the number in the name of the damaged file. If it is higher, the member did not restart: do not go on.
6. Move the damaged file:

```sh
LAST=$(ls "$(dirname "$FILE")" | grep '^[0-9]*\.wal$' | sort | tail -n 1)
if [ "$LAST" = "$(basename "$FILE")" ]; then
  NAMESPACE=$(basename "$(dirname "$(dirname "$FILE")")")
  mkdir -p "$SAFE/$NAMESPACE"
  mv -n "$FILE" "$SAFE/$NAMESPACE/"
  sync
  if [ -e "$FILE" ]; then echo "STOP: the file is still there"; else echo "the file is gone"; fi
else
  echo "STOP: a file with a higher number is there, or FILE is wrong. Nothing was moved"
fi
```

7. Check that the answer is `the file is gone`. The member gets the rows from the primary.

### Case D: a follower, with rows behind the damaged file in blocks

Only a new copy of all namespaces helps. Do the steps in this order:

1. For **each** namespace on this member, compare the rows with the primary. Look for `forked/` directories and for files with `.kept-` in the name.
2. Stop the member.
3. Copy the full data volume to a place outside the member. Do not go on without this copy.
4. Give the member an empty data volume and start it. It copies all namespaces from the primary.

## 6. Check

1. `GET /status` answers `"damaged_wal_files": 0`.
2. Look for this line in the log: `the damaged wal files of the namespace are gone; it takes rows again`.
3. Append a row to the primary, or wait for the next one. The append is accepted.
4. Compare the head of the namespace on each member. The heads become equal.
5. Read the rows from the start of the damaged range on, on each member, and compare them. Equal heads do not prove equal rows.

**A follower that was not connected.** A follower that connects compares only the number of rows with the primary. Think of a follower that was not connected while the primary was repaired. The primary can take new rows at the positions of the lost ones before the follower connects. The follower then keeps its old rows at those positions. No log line says that they are different. Step 5 finds it. If the rows are different, write the rows that only the follower has to a file. Then give the follower a new copy, with the steps of case D.

Copy `SAFE` to a place outside the member. Keep it until you know that nobody needs the rows.

## 7. A file that was cut

A second line can come at a start:

`level=ERROR msg="wal recovery: a damaged record stands before whole rows; …" path=<file> copy=<file>.kept-1 next_row=<position>`

One record inside the file is damaged, and there are good rows before and behind it. The member keeps the good rows before it, takes new rows from `next_row` on, and does not serve the ones behind it. The whole file, as it was, is in `copy`. No step is necessary to make the namespace work.

If the member is the primary, a follower can then have rows that the primary does not have: the ones from `next_row` on. Do this:

1. Before a promotion, read the first warning and steps 1 to 5 of section 4. The primary reports a lower number of rows than before the cut. The damaged range starts at `next_row`.
2. Read the rows from `next_row` on, on each member, and compare them. New rows on the primary have the same positions, so equal heads do not prove equal rows. For a follower that was not connected, see the end of section 6.
3. Go on with section 8.

The member never removes the copy. Move it to a safe place, or delete it when nobody needs its rows.

## 8. Rows that the primary does not have

A follower that has more rows than its primary does not delete them. When it connects to the primary, it moves them out of the namespace and then follows the primary. Its log says `ahead of leader — reconciling forked suffix`, and then `forked suffix archived` with the directory.

The rows that the primary lost can thus be in two places:

| Member | Place | Content |
|---|---|---|
| the one with the damage | `SAFE`, or `<file>.kept-1` after a cut | the whole WAL file. The format is in [`pkg/wal`](../../pkg/wal). |
| each follower that had the rows | `<data>/blocks/<namespace>/forked/<tag>/` | WAL files, and Parquet files if the rows were in blocks. `ARCHIVE.json` has the first row that was cut (`fork`) and the old head (`head`). A file can also have rows from before the cut. |

No tool puts these rows back at their old positions, because the namespace can have new rows there. To have them in the namespace again:

1. Copy the directory to a place outside the member.
2. Read the rows from the files. The copy on the follower is the better one: nothing in it is damaged.
3. Compare them with the rows that the primary has now. An application can have sent some of them again.
4. Append the ones that are not there. They get new positions at the end of the namespace.
