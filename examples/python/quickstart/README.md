# python/quickstart: the Python client in one file

This example uses the Python client, `statefs-client`, against a running statefs. The program, [quickstart.py](quickstart.py):

1. Reads the credential from the environment and connects to the directory.
2. Creates a namespace with the scope `{"example": "python-quickstart"}`.
3. Appends a batch of three rows.
4. Reads the rows back with `scan` and prints the head (the row count).
5. Runs SQL through the query service and prints the result.

## The lag after an append

The query service can answer a moment behind an append. Right after the first append, a query can fail with "column not found" or count fewer rows. The program asks again once a second for up to ten seconds. `scan` and `head` read the member directly and show the rows at once.

## Run it against the kind demo

Start the demo with `make install` ([INSTALL.md](../../../INSTALL.md)). `make install` puts the Python client in `.statefs/statefs-demo/venv`. Set a credential as [the examples README](../../README.md#credentials-for-the-kind-demo) shows. Then, from the repository root:

```bash
.statefs/statefs-demo/venv/bin/python examples/python/quickstart/quickstart.py \
  --directory http://directory.statefs.localhost --ingress 127.0.0.1:80
```

With another Python (3.11 or later), install the client from this checkout first:

```bash
python3.11 -m venv .venv && .venv/bin/pip install ./clients/python
```

`--ingress` sends every `*.statefs.localhost` host to the demo's ingress, so you do not need to edit `/etc/hosts`. Against a real installation, give only `--directory https://directory.<domain>`, or set `STATEFS_DIRECTORY`.

The client reads these environment variables, first match wins: `STATEFS_ID_TOKEN`, `STATEFS_ID_TOKEN_COMMAND`, `STATEFS_API_KEY`, `STATEFS_KEY_FILE`, `STATEFS_PRIVATE_KEY`. With none of them, it uses the identity file `~/.statefs/identity`.

## What it prints

The namespace id is different each time. The last line shows only when the SQL needed more than one try.

```text
created namespace 1ca1bf34-001a-4de0-830a-e28d5d51a762
appended rows 0..2
row 0: {'_by': 'admin', 'px': 191.2, 'qty': 100, 'sym': 'AAPL'}
row 1: {'_by': 'admin', 'px': 415, 'qty': 50, 'sym': 'MSFT'}
row 2: {'_by': 'admin', 'px': 192.8, 'qty': 25, 'sym': 'AAPL'}
head: 3
columns: ['sym', 'n', 'qty', 'avg_px']
   ['AAPL', 2, 125, 192]
   ['MSFT', 1, 50, 415]
(SQL caught up after 1 s)
```

The member adds `_by`, the username of the writer, to each row.

## Next

- [python/follow](../follow): follow new rows with a saved cursor.
- [clients/python/notebooks](../../../clients/python/notebooks): bulk loading, paged reads, indexes, SQL and charts.
- [clients/python/README.md](../../../clients/python/README.md): the index read surface and the request caps.
