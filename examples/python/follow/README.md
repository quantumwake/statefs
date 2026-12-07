# python/follow: a follower that survives restarts

A follower keeps a cursor: the position of the next row it has not seen. This example, [follow.py](follow.py), does these steps in a loop:

1. Reads the head of the namespace. `head` asks for zero rows, so it is cheap.
2. When the head is past the cursor, reads the rows from the cursor to the head with `scan`, and handles each row.
3. Saves the cursor to a JSON file. It writes a new file and renames it over the old one, so a crash never leaves half a file.

Stop the follower at any time. The next run reads the saved cursor and starts there, so no row is skipped. If the process stops after it handles a batch but before it saves the cursor, the next run handles that batch again. Make `handle` safe to run twice on the same row, or save the cursor in the same place as the result of `handle`.

The Python client does not wrap the live tail. The Go client does (`Events`, in [go/client](../../go/client)).

## Run it against the kind demo

Start the demo and set a credential as [the examples README](../../README.md#credentials-for-the-kind-demo) shows. Use three commands from the repository root. Each takes `--directory`, `--ingress` and `--domain`.

```bash
PY=.statefs/statefs-demo/venv/bin/python
F=examples/python/follow/follow.py
export STATEFS_DIRECTORY=http://directory.statefs.localhost

ns=$($PY $F --ingress 127.0.0.1:80 create)                         # 1. a new namespace
$PY $F --ingress 127.0.0.1:80 write "$ns" --rows 20 &                # 2. a writer: 20 rows, one every 0.2 s
$PY $F --ingress 127.0.0.1:80 follow "$ns" --stop-at 10              # 3. follow, stop at position 10
$PY $F --ingress 127.0.0.1:80 follow "$ns" --stop-at 20              #    run it again: it starts at 10
```

Without `--stop-at`, the follower runs until you press Ctrl-C. The cursor file is `./follow-<namespace>.json`; give another with `--cursor-file`.

## What it prints

```text
following 7deafe04-dee3-4aed-91ce-b00f250e80a1 from position 0
row 0: {'_by': 'admin', 'msg': 'event 0', 'seq': 0, 'ts': 1796518609.124865}
...
row 9: {'_by': 'admin', 'msg': 'event 9', 'seq': 9, 'ts': 1796518611.009731}
stopped at position 10; saved to follow-7deafe04-dee3-4aed-91ce-b00f250e80a1.json
following 7deafe04-dee3-4aed-91ce-b00f250e80a1 from position 10
row 10: {'_by': 'admin', 'msg': 'event 10', 'seq': 10, 'ts': 1796518611.2193642}
...
row 19: {'_by': 'admin', 'msg': 'event 19', 'seq': 19, 'ts': 1796518613.103337}
stopped at position 20; saved to follow-7deafe04-dee3-4aed-91ce-b00f250e80a1.json
appended 20 rows; the head is 20
```

The second run starts at position 10, where the first run stopped.

## Where to keep the cursor

This example keeps the cursor in a local file. A follower on more than one machine can keep its cursor in a statefs namespace of its own: append the new cursor after each batch, and read the last row on start.

## Next

- [05_following_new_rows.ipynb](../../../clients/python/notebooks/05_following_new_rows.ipynb): the same follower in a notebook.
- [go/client](../../go/client): the live tail, which pushes rows as they land.
