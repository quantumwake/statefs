# statefs-query: the query service

`statefs-query` runs SQL over a namespace's rows on the server, in a sandboxed DuckDB. A client posts a namespace and a SQL statement, and gets back columns and rows; the namespace's rows appear as the table `rows`. It answers only for namespaces the caller's token may read, and it can also narrow the rows first, through an index (point, range or vector filter) or by position ranges. It runs as a pod (the `query` part of the `statefs-directory` chart), either one shared service or one per tenant, and the directory routes `/api/v1/query` to it. Its statement allowlist and locked DuckDB configuration stop untrusted SQL from writing, attaching databases or reading the filesystem. The chart adds the container posture: non-root, read-only root filesystem and all capabilities dropped, and, with `query.networkPolicy: true`, restricted egress.

## How it authenticates

It holds no signing secret and no database. Every caller's bearer token is checked by asking the directory (`POST /auth/introspect`), so a compromised pod cannot mint or forge tokens. To make that call, and to read rows through the Go client, it presents `CLUSTER_TOKEN`, a service-to-service token. The chart sets it to the same value (`query.clusterToken`) it gives the directory as `CLUSTER_SERVICE_TOKEN`, the limited token that may only introspect and read.

## Build and run

DuckDB needs cgo:

```bash
CGO_ENABLED=1 go build -o bin/statefs-query ./query/cmd/statefs-query    # from the repository root (go.work)
docker build -f deploy/docker/Dockerfile.query -t statefs-query:dev .
```

`make install-images` (part of `make install`) builds the image for the kind demo. It has no release asset and takes no flags.

## Configuration

Environment only:

| Variable | Default | Meaning |
|---|---|---|
| `DIRECTORY_URL` | `http://directory:8090` | the directory (introspection and row reads) |
| `PORT` | `8091` | listen port |
| `CLUSTER_TOKEN` | (empty) | service token presented to the directory |
| `QUERY_TENANT` | (empty: shared) | set, the service answers for this one tenant only |
| `TENANT_CLAIM` | `tenant` | claim that names the caller's tenant |
| `QUERY_MAX_CONCURRENT` | `1` | queries and exports at once (each is a DuckDB under its own memory limit); a request over this number gets 503 at once and is not queued |
| `QUERY_MAX_RESULT_BYTES` | `16777216` (16 MiB) | largest answer: the primary limit of a query |
| `QUERY_MAX_ROWS` | `1000000` | most rows in an answer; a guard behind the size limit |
| `QUERY_MAX_EXPORT_BYTES` | `1073741824` (1 GiB) | largest export file; `0` means the free disk space is the only limit |
| `QUERY_EXPORT_TIMEOUT` | `10m` | longest time for one export |
| `QUERY_TIMEOUT` | `30s` | longest time for one query |
| `QUERY_CORS_ORIGINS` | (empty) | browser origins allowed to call it, comma-separated |
| `QUERY_CACHE_DIR` | (empty) | turns on the block-cache access layer, rooted here (a volume in production); empty keeps the older scan path |

Routes:

- `POST /api/v1/query` with `{"namespace": "...", "sql": "...", "filter": {...}, "positions": [[0, 99]], "format": "json"}` answers `{"columns", "rows", "scanned", "elapsed"}`. `filter`, `positions` and `format` are optional. Set `"format": "ndjson"`, or send `Accept: application/x-ndjson`, to get one JSON object per row instead. The NDJSON answer puts the other facts in headers: `Statefs-Rows`, `Statefs-Scanned`, `Statefs-View-Rows`, `Statefs-Elapsed`, `Statefs-Truncated`, `Statefs-As-Of-Head`, `Statefs-As-Of-Term` and `Statefs-Types-From-Sample`.
- `POST /api/v1/query/export` with the same body answers the rows as one Parquet file (`application/vnd.apache.parquet`).
- `GET /health`.

## Positions

`positions` narrows `rows` to ranges of positions. The first row of a namespace is at position 0. Each range is `[from, to]`, and both ends are included.

```json
{"namespace": "trades", "sql": "SELECT avg(px) FROM rows", "positions": [[0, 999], [50000, 50999]]}
```

- A request has 1 to 1000 ranges, in any order. Ranges may overlap or touch. Each row counts once.
- The service fetches only the blocks that a range touches. It reads the newest, unsealed rows only when a range reaches them.
- `positions` needs the block cache (`QUERY_CACHE_DIR`). Without it the service answers HTTP 400.
- Without the field, or with `null`, a query reads every row.

The answer has `view_rows`: how many rows the SQL read from. The JSON answer has it as a field. The NDJSON answer and the export have it in the header `Statefs-View-Rows`, before the first row. Every answer to a query with `positions` has it, also when it is 0. **Refuse an answer without it:** an earlier version of this service ignores `positions` and answers over all rows. The Go and Python clients do this check.

`view_rows` is counted from the data. It is smaller than the ranges when the member has [lost rows](../../../docs/guides/missing-rows.md) in them. `scanned` keeps its meaning: the head of the namespace.

The service answers HTTP 400 when:

- a range is not exactly two integers, has a negative position, or starts after it ends;
- the list is empty, or has more than 1000 ranges;
- the request also has a `filter`;
- a range ends after the last row. `as_of.head` is the position of the next row, so the largest `to` is `head - 1`. In an empty namespace every range is refused.

A column has the type that the blocks in the view give it. A block that no range touches adds no column and does not change a type. A column that only such blocks have is therefore unknown to the SQL. A filter does the same. When no block and no new row is in the ranges, `rows` has no columns, and only a statement that names none (`SELECT count(*) FROM rows`) runs.

`SHOW TABLES` reads no rows, so its `view_rows` is 0.

## Result size

The size of a result is the primary limit. The row count is a second guard.

1. The service writes the rows of a query to a file in its cache directory with DuckDB's `COPY`. `COPY` writes one row group at a time, so memory does not grow with the result.
2. The service reads the file size while `COPY` runs. When the file is larger than `QUERY_MAX_RESULT_BYTES`, the service stops `COPY` and answers HTTP 413: "narrow the query, select fewer columns, or use export".
3. When `COPY` ends below the limit, DuckDB measures the JSON size of the answer from the file. An answer larger than the limit gets the same 413. A small file of NULLs or repeated values can make a large answer.
4. The service reads the file back and sends the rows one at a time. Then it deletes the file.

`DESCRIBE`, `SHOW` and `SUMMARIZE` answer one row per column. They do not use `COPY`.

A query that adds no `LIMIT` gets `LIMIT QUERY_MAX_ROWS`, and the answer then says `"truncated": true` when the result reached that limit. A query may write `LIMIT n` with `n` from 0 to `QUERY_MAX_ROWS`. Other `LIMIT` forms are refused.

A tail with more columns than the type pass allows is typed from a sample of its first rows. The JSON answer then carries `"types_from_sample": true`. The NDJSON answer and the export set the response header `Statefs-Types-From-Sample: true`. A later column can then be absent from the answer.

The type pass reads an object in full. Many keys of one kind stay in the answer. Many keys of mixed kinds can make the query fail with a clear error. A sample of those keys can return a wrong sum, so the service leaves that read whole.

A result column cannot be a `UNION`, or a list, struct or map that holds a `HUGEINT`, `UHUGEINT`, `VARINT`, `BIT` or `TIME WITH TIME ZONE`. The service cannot carry these values through the file without a change, so it refuses them. Cast the column, for example to `VARCHAR` or `DOUBLE`. A column of one of those five types on its own is answered exactly.

Each query runs with one DuckDB thread. A query runs with `preserve_insertion_order` off, unless an index filters it or its `positions` reach the unsealed rows. With it off, DuckDB does not hold the rows of a `LIMIT` before it writes them. Rows without `ORDER BY` come out in scan order. Use `ORDER BY` when the order matters.

A full sort of wide text (`ORDER BY` a long text column over the whole namespace) still uses most of a 768 MiB pod: `COPY` bounds the result, not the sort.

## Export

`POST /api/v1/query/export` runs the same checks as a query, with these differences:

- No row cap. `LIMIT` is optional and has no maximum.
- The file is Parquet with zstd compression, in row groups of 2048 rows.
- The size limit is `QUERY_MAX_EXPORT_BYTES` or the free disk space above the cache's eviction watermark, whichever is smaller. When less than 256 MiB is free above the watermark, the export is refused with HTTP 507 before it starts.
- The service sends the file while DuckDB writes it. When the export fails after the first bytes were sent, the service closes the connection. The client then has a file with no Parquet footer, which no reader accepts. A complete export ends with the trailer `Statefs-Export-Status: complete` and `Statefs-Export-Rows`. A proxy can drop trailers, so a client also checks that the file ends with `PAR1`.
- When the tail types come from a sample, the response header is `Statefs-Types-From-Sample: true`. The service sets that header before the file bytes.
- An export with `positions` has its `view_rows` in the response header `Statefs-View-Rows`.
- The service reads the rows with the token of the request. A token that ends before the rows are read fails the export, so start a long export with a new token.
- An export takes one of the `QUERY_MAX_CONCURRENT` slots.
- `DESCRIBE`, `SHOW` and `SUMMARIZE` are refused. Send them to `/api/v1/query`.
- Parquet stores `HUGEINT` and `UHUGEINT` as `DOUBLE`.

Keep `QUERY_MAX_EXPORT_BYTES` below the size of the cache volume minus the space the block cache uses. The free-space check reads the filesystem, not a Kubernetes `emptyDir` size limit.

## What a query may not do

The gate refuses a statement before any data is read when it:

- is not one read-only statement (`COPY`, `EXPORT DATABASE`, `ATTACH`, `INSTALL`, `LOAD`, `CREATE`, `INSERT`, `SET`, `PRAGMA`, `CALL` and a second statement are refused);
- names a table other than `rows`, or a `WITH` name where that name is not in scope (a `WITH` body does not see its own name, except in the recursive part of `WITH RECURSIVE`);
- uses a `WITH` name that is not letters, digits and underscores;
- calls a table function, or a function that answers about the service: `current_setting`, `current_query`, `getvariable`, `pg_get_viewdef`, `pg_get_constraintdef`, `format_type`, `get_block_size` or `write_log`.

The service puts a checked statement inside its own `COPY (…)`. Before it runs, DuckDB must parse the statement inside parentheses as the same statement, or the query is refused.

## Examples

```bash
DIRECTORY_URL=http://localhost:9000 CLUSTER_TOKEN=<service token> PORT=8091 bin/statefs-query

curl -s localhost:8091/api/v1/query -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"namespace":"trades","sql":"SELECT sym, avg(px) FROM rows GROUP BY sym"}'

curl -s localhost:8091/api/v1/query -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -H 'Accept: application/x-ndjson' \
  -d '{"namespace":"trades","sql":"SELECT sym, px FROM rows ORDER BY px DESC LIMIT 100"}'

curl -s localhost:8091/api/v1/query/export -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -o trades.parquet \
  -d '{"namespace":"trades","sql":"SELECT * FROM rows"}'
```

## Related

- [`statefs-node-cluster`](../../../cluster/cmd/statefs-node-cluster/README.md): the directory that introspects tokens and routes `/api/v1/query` (`QUERY_URL_PATTERN`).
- [`deploy/charts/statefs-directory`](../../../deploy/charts/statefs-directory): `query:` in its values deploys this service.
- [`pkg/engine/README.md`](../../../pkg/engine/README.md): querying a namespace with DuckDB in-process, without this service.
