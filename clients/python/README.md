# statefs-client

The Python SDK for a statefs cluster: identity exchange (api key,
password, or keypair), scoped namespaces, streaming append and scan,
SQL, the live tail, and the index read surface (RFC-0018).

## Install

```sh
pip install statefs-client        # or: uv pip install statefs-client
# extras: pip install "statefs-client[pandas]"  # read_df / rows_df / query_df
#         pip install "statefs-client[keypair]" # identity-file (ed25519) login
```

From a checkout of this repository: `pip install "./clients/python[pandas,keypair]"`.

This document describes version 0.6.0. To see which version you have:
`python -c "import statefs_client; print(statefs_client.__version__)"`.
Version 0.5.0 has no `__version__`.

### New since 0.5.0

- The live tail: `events`.
- `positions` on `query`, `query_rows` and `export`, and `drop_token`.
- Allowed kinds: `write_kinds`, `allowed_kinds`, `set_allowed_kinds`,
  `clear_allowed_kinds` and `KindNotAllowedError`.
- Grants, teams, tenants, accounts, invitations, `whoami` and index
  management: the client offers what the Go client offers.
- Reads from a replica (`read_mode`, `at_least`).
- Security and error fixes. Upgrade from 0.5.0.

The [changelog](https://github.com/quantumwake/statefs/blob/main/CHANGELOG.md) has the full list, with what to change in your code.

### Releasing

The version is `version` in [`pyproject.toml`](https://github.com/quantumwake/statefs/blob/main/clients/python/pyproject.toml) and
`__version__` in [`statefs_client/__init__.py`](https://github.com/quantumwake/statefs/blob/main/clients/python/statefs_client/__init__.py); a test checks that
they agree. Raise both in a PR; after it merges, tag the merge commit `py-v<version>` and push the tag. The release
workflow checks the tag against `pyproject.toml`, builds the sdist and
wheel, runs [`tests/`](https://github.com/quantumwake/statefs/tree/main/clients/python/tests) against the built wheel, and publishes. To see what it
would publish without publishing: [`deploy/ci/build-python-client.sh`](https://github.com/quantumwake/statefs/blob/main/deploy/ci/build-python-client.sh) from
the repository root. The [release guide](https://github.com/quantumwake/statefs/blob/main/docs/developers/releasing.md) has the whole
scheme.

## Use

```python
from statefs_client import Client

client = Client("http://directory.statefs.localhost", api_key="sk_...")
ns = client.create_namespace(scope={"firm": "acme"})
client.append(ns, [{"event": "login", "user": "u-1"}])
rows = list(client.scan(ns))
client.head(ns)  # the row count, read without fetching a row
```

`Client` resolves namespaces through the directory and reads/writes the
owning group's members directly, following leadership as it moves. See
[`client.py`](https://github.com/quantumwake/statefs/blob/main/clients/python/statefs_client/client.py)'s docstrings for the full surface (login, scopes, cordon,
durability, delete, trash and restore, snapshots); this document covers the index read surface,
added on top of that.

## The index read surface

A namespace's secondary indexes (hash, btree, exact vector) are declared
once and answered as row **positions**, the same numbers `scan` and
`rows` count by. Every call here routes and ticket-gates exactly like
`append` and `scan`.

### `indexes(ns)`

Every declared index's state, keyed by name: `state`, `built_through`,
and the declaration `epoch`, so a caller can tell an empty answer from
an index that has not caught up yet.

```python
client.indexes(ns)
# {"by_user": {"state": "ready", "built_through": 119, "epoch": 1}}
```

### `lookup(ns, index, key)`

Every position whose indexed column carries `key` (a hash or btree
index), walking every page of the posting list.

```python
client.lookup(ns, "by_user", "u-3")
# [3, 9, 15, ...]
```

### `range(ns, index, low=None, high=None)`

Every position whose indexed column falls in `[low, high]` (a btree
index). Either bound may be `None` for an open-ended range; at least
one is required.

```python
client.range(ns, "by_seq", low=40, high=49)
# [40, 41, ..., 49]
```

### `search(ns, index, vector, k=10, model=None, filter=None)`

The `k` nearest positions to `vector` in a vector index, closest first.
`model` must match the index's declared model; `filter`, a list of
positions, narrows the search to a prior `lookup` or `range` answer.

```python
client.search(ns, "by_embedding", vector=[0.1, 0.2, 0.3], k=10, model="text-embedding-3-small")
# [{"position": 77, "score": 0.98}, ...]
```

### `rows(ns, positions)`

Positions turned into records, in the order asked. A position past the
namespace's head is omitted, so the result may be shorter than the ask.

```python
client.rows(ns, [10, 55, 100])
# [{"position": 10, "record": {...}}, ...]
```

### `rows_df(ns, positions)`

`rows`, as a pandas `DataFrame` of the records (the `pandas` extra).

```python
client.rows_df(ns, [10, 55, 100])
```

### `set_indexes(ns, definitions)`

Declares a namespace's indexes through the directory, which validates
them and fans the declaration to every member of the namespace's group.
The declaration is REPLACED wholesale: an index the list omits is
dropped, and `[]` drops every index.

```python
client.set_indexes(ns, [
    {"name": "by_user", "type": "hash", "column": "user"},
    {"name": "by_seq", "type": "btree", "column": "seq"},
    {"name": "by_embedding", "type": "vector", "column": "embedding",
     "dimensions": 3, "metric": "cosine", "model": "text-embedding-3-small"},
])
```

### `query(ns, sql, filter=None, positions=None)`

Runs read-only SQL server-side on the tenant's isolated DuckDB service.
`filter` narrows the SQL to the rows one index names, resolved on the
member and joined into the bound view before the SQL runs: one of
`{"index", "key"}`, `{"index", "low", "high"}`, or
`{"index", "vector", "k", "model"}`. Without `filter`, `query` runs
exactly as before indexes existed. The response carries `filtered_by:
{index, built_through}` when a filter applied.

```python
client.query(
    "sessions",
    "SELECT count(*) FROM rows WHERE user = 'u-3'",
    filter={"index": "by_user", "key": "u-3"},
)
```

`positions` narrows `rows` to ranges of positions, `(from, to)` with both
ends included: at most 1000 ranges, in any order. It cannot go with
`filter`. The answer then has `view_rows`, the number of rows the SQL read
from. A range that ends after the last row raises `StatefsError` (HTTP 400).
A query service that does not know positions raises
`PositionsUnsupportedError`, because its answer covers every row.

```python
res = client.query("sessions", "SELECT count(*) FROM rows", positions=[(0, 999), (5000, 5999)])
print(res["view_rows"])
```

The answer is at most the service's result size (16 MiB by default). A
larger result raises `TooLargeError` (HTTP 413). Narrow the query, select
fewer columns, or use `export`.

### `query_rows(ns, sql, filter=None, positions=None)`

Runs the same SQL and yields each row as a dict while the answer
arrives. The keys follow the column order. The service sends NDJSON, so
the rows are never all in memory. The size limit is the same as for
`query`.

```python
for row in client.query_rows("sessions", "SELECT user, at FROM rows ORDER BY at"):
    handle(row)
```

### `export(ns, sql, path, filter=None, progress=None, timeout=600, positions=None)`

Writes the rows of the SQL to a Parquet file at `path`. There is no row
cap; the service limits the file size (1 GiB by default) and refuses an
export when its disk is low. The client writes to `path + ".partial"` and
renames it when the export is complete. When the export fails, it
deletes the partial file and raises `StatefsError`. `progress` gets the
bytes received so far. `timeout` is the longest wait for the next bytes,
in seconds: a sorted export sends nothing until the sort is done.

```python
res = client.export("sessions", "SELECT * FROM rows WHERE day = '2026-12-01'", "day.parquet")
print(res["bytes"], res["rows"])
```

The result also has `view_rows` (None without `positions`) and
`types_from_sample`. The service reads the rows with the sign-in token of
the call. Before an export that can be long, call `client.drop_token()`:
the next call signs in again and gets a new token.

## Administration, accounts and the live tail

The client offers each method of the Go client. [`PARITY.md`](https://github.com/quantumwake/statefs/blob/main/clients/python/PARITY.md)
lists them, with the few differences.

| Task | Methods |
|---|---|
| Grants | `grant_namespace`, `revoke_namespace`, `list_grants`, `list_grants_where` |
| Allowed kinds | `write_kinds`, `allowed_kinds`, `set_allowed_kinds`, `clear_allowed_kinds` |
| Teams | `list_teams`, `create_team`, `rename_team`, `delete_team`, `add_team_member`, `remove_team_member`, `set_team_grant`, `delete_team_grant` |
| Sign-in and keys | `providers`, `whoami`, `enroll`, `redeem`, `register_public_key` |
| Invitations (machines) | `mint_invitation`, `invitations`, `revoke_invitation` |
| Accounts and organizations (people) | `ensure_account`, `read_account`, `create_org`, `redeem_invitation`, `invite_person` |
| Tenants (operator) | `tenants`, `create_tenant`, `delete_tenant` |
| Namespaces | `resolve`, `create_namespace_with`, `find_by_owner`, `enrich_scope`, `delete_namespace_result` |
| Index management | `index_detail`, `add_index`, `drop_index`, `rebuild_index`, `namespace_columns` |
| Groups (operator) | `groups`, `group_instances`, `group_namespaces` |
| Live tail | `events` |
| Members and access (Python only) | `tenant_members`, `access_seat` |

`events` follows a namespace and gives each batch of rows as it lands.
A stream ends by itself after some minutes. Open the next one from
`stream.position`:

```python
position = client.head(ns)
while True:
    stream = client.events(ns, start=position)
    for offset, rows in stream:
        handle(offset, rows)

    position = stream.position
```

A member without a live tail raises `EventsUnsupportedError`; use `scan`.

### Allowed kinds

A namespace can limit which values of a row's `kind` field an account
writes ([RFC-0035](https://github.com/quantumwake/statefs/blob/main/docs/rfcs/cluster/RFC-0035-allowed-kinds.md)).
The member refuses the full append and stores nothing:

```python
from statefs_client import KindNotAllowedError

client.set_allowed_kinds(ns, everyone=["post.comment"], by_grant=["post.decision"])
client.grant_namespace("bob", ns, "write", kinds=["post.decision"])

client.write_kinds(ns)  # what this account may write; None = no rules

try:
    client.append(ns, [{"kind": "post.ask_merge"}])
except KindNotAllowedError as err:
    print(err.row, err.kind)  # 0 post.ask_merge
```

`allowed_kinds(ns)` reads the rules and `clear_allowed_kinds(ns)` removes
them. Only a tenant admin or the operator sets rules and grant kinds.
`write_kinds` answers from the cached ticket, so a change of the rules can
take as long as the life of a ticket (5 minutes by default). A
`KindNotAllowedError` drops the write ticket: the append is not sent again,
but the next `append` or `write_kinds` gets a new ticket with the rules as
they are now.

### Replica reads

`head`, `scan`, `read_df` and `events` read the leader. With `read_mode`
a replica may serve the read. A replica can be behind the leader, so
`at_least` excludes a replica that reported less than that position:

```python
from statefs_client import ReadMode

rows = list(client.scan(ns, read_mode=ReadMode.REPLICA_FIRST, at_least=written))
```

`ReadMode.REPLICA_FIRST` uses a replica, and the leader only when no
replica qualifies. `ReadMode.ANY` uses any eligible member. To choose the
member yourself, `client.target(ns).read_url_for(mode, at_least)`.

A program that runs inside the cluster and cannot resolve the external
member hosts passes `Client(..., in_cluster=True)`.

### Sign-in helpers

The functions the Go CLI uses for a sign-in are in the package. They
make no request:

| Function | Use |
|---|---|
| `pick_provider(client.providers(), issuer="")` | the sign-in provider to use |
| `account_orgs(account)`, `pick_org(slugs, asked, current)` | the organization to act in |
| `parse_invitation(text)` | the code in a pasted invitation link |
| `choose_tenants(err)` | the tenants a "choose a tenant" refusal lists |
| `printable(text)` | a server's words, safe to show in a terminal |

`Client(id_token_source=fn)` takes a function that answers a current
identity provider token. The client calls it on every exchange.

### Members, access and the client's name

These are in the Python client only:

- `tenant_members()` lists the seats of the acting tenant: `username`,
  `kind`, `is_admin`, and `retired_at` on a retired seat. An admin seat
  with `manage` gets each full row; another seat gets the live seats.
- `access_seat(username="")` yields every namespace a seat reaches, page
  after page, with its `owner`, the `effective` access and the `routes`
  that give it. It stops with an error after `max_pages` pages (100).
- `Client(user_agent="parley/0.10.0 (python)")` sends that `User-Agent`
  on every call. When the directory accepts no client of that name below
  a version, it answers 426 and the call raises `ClientTooOldError`, with
  `min_version` and `upgrade` (the commands that bring it up to date).

## Request caps

A member refuses rather than queues when a request is over a cap, and
every refusal carries a stable `code` beside the human `error`. Branch on
the `code`.

- **413** `append_too_large` / `append_too_many_rows` — split the batch
  and retry the halves.
- **413** `row_too_large` — one record is over the cap for a row. It can
  never be written, so truncate it or fail the write.
- **400** `bad_number` — a number that neither int64 nor float64 holds
  unchanged (`18446744073709551615`, `1e400`). Do not retry; send the
  value as a string.
- **400** `bad_body`, `too_many_positions` — do not retry. `rows()`
  already batches at 256 positions, so the latter only bites a
  hand-written caller.
- **503** `over_memory_budget` (a read) or `over_write_budget` (an
  append; nothing was stored) — raised as `OverBudgetError`, with
  `.retry_after` carrying the member's own `Retry-After` (seconds, or
  `None`). This client does **not** retry it: a plain 503 is
  leadership-in-motion and is retried, a budget refusal is handed
  straight to you.
- **507** `block_exceeds_budget` — never retry. Surface it.

A read is never refused for size: `limit` is clamped and a page may come
back short. Page on `has_more`/`next_offset`, never on the row count —
`scan()` already does. To learn a head, read with `limit=0`.

```python
from statefs_client import OverBudgetError

try:
    client.append(ns, records)
except OverBudgetError as e:
    time.sleep(e.retry_after or 1.0)
```

## Notebooks

[`notebooks/`](https://github.com/quantumwake/statefs/tree/main/clients/python/notebooks) walks through the client in order: connect and
store, bulk loading, fetching (scan, paged reads, find by scope, indexes),
SQL, following new rows with a saved cursor, and a multi-namespace example.
[`notebooks/local_stack.sh`](https://github.com/quantumwake/statefs/blob/main/clients/python/notebooks/local_stack.sh) runs a throwaway statefs on 127.0.0.1 to try
them against; see [`notebooks/README.md`](https://github.com/quantumwake/statefs/blob/main/clients/python/notebooks/README.md).

## Full reference

The docstrings in [`statefs_client/client.py`](https://github.com/quantumwake/statefs/blob/main/clients/python/statefs_client/client.py)
carry the wire-level detail: paging, refusals, leadership following, and
how the query filter's row-grain join works.
