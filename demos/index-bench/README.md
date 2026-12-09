# index-bench

Measures what indexes cost and what they answer, on random data of a chosen
size, and checks every answer against what the data generator knows to be
true. Repeatable: the same seed gives the same rows, queries, and expected
answers, and any discrepancy fails the run.

```
make bench-index                  # two million rows, 64 dims → bench-results/index_<stamp>.{csv,log}
make smoke-index                  # two hundred thousand rows; a smoke test, non-zero exit on any discrepancy
make bench-index INDEX_ROWS=500000 INDEX_DIMS=128
cd demos && go run ./index-bench -mode replicated -rows 1000000
```

## Phases

| Phase | What happens | What is measured |
|---|---|---|
| `plain` | rows appended to an engine with no indexes | rows/s, MB/s of vectors, append p50 and p99, close time |
| `indexed` | the same rows with a hash index on `id`, a hash on `user`, a btree on `seq`, a vector index on `embedding` | the same, so the overhead of indexing is the ratio; then query latencies |
| `replicated` | the indexed engine as a primary feeding a replica over gRPC; the replica declares the same indexes and builds its own from the feed | primary append rate under replication, replica lag after the last append, then queries on both sides |

## The checks

Every query is checked, not sampled.

- **Lookup by id** must answer exactly the row's own position.
- **Lookup by user** must answer exactly the rows the generator assigned to that user, in order.
- **Range by seq** must answer exactly the closed range.
- **Nearest** to a row's own vector must answer that row first at similarity one; for the first few queries the whole top-10 is compared to a brute-force scan over regenerated vectors.
- **Filtered nearest** must answer only rows in the filter.
- **Primary and replica** must agree on the row count, on two hundred spreads of fifty rows compared field by field, and on identical answers to identical queries.

## The row

```
{"id": "id-<n>", "user": "user-<n mod users>", "seq": n, "score": <random>, "embedding": [<dims> floats]}
```

Vectors are written as `[]float32`, the Go SDK's shape, which the engine carries as bytes through the WAL, the blocks, and the feed without re-encoding. Pass `-dims` to change the width; 2 million rows at 64 dims is 512 MB of vectors.

## Flags

`-rows`, `-batch`, `-dims`, `-users`, `-seed`, `-point-queries`, `-vector-queries`, `-brute-force`, `-mode plain|indexed|replicated|all`, `-out <csv>`, `-keep`, `-rows-per-block`, `-index-memtable <bytes>` (the per-namespace index memtable; the 1 MB it once defaulted to cost three times the append rate), `-cpuprofile <file>`.

A race-instrumented pass is `go run -race ./index-bench -rows 60000 -dims 16 -mode all`; it found the one data race this code has had.
