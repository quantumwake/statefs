# go/embedded: the engine as a library

This example runs the statefs engine inside your own Go process. There is no server and no sign-in. The program:

1. Opens a data directory (Parquet blocks and a SQLite manifest).
2. Turns on the write-ahead log, which collects small appends and seals them into one Parquet block.
3. Appends two batches to the namespace `trades`.
4. Reads every row back, one page at a time.
5. Asks for the Parquet files that DuckDB can query, unsealed rows included.
6. Closes the engine.

The code is [main.go](main.go). The engine is documented in [pkg/engine/README.md](../../../pkg/engine/README.md).

## Run it

From the repository root:

```bash
cd examples/go
go run ./embedded                    # data goes to ./data
go run ./embedded -data /tmp/sfs     # or to another directory
```

The engine uses Unix system calls. It does not run on Windows.

## What it prints

The engine writes its log lines to stderr. The program writes this to stdout:

```text
appended rows 0..1
appended rows 2..2
row 0: map[px:191.2 sym:AAPL]
row 1: map[px:415 sym:MSFT]
row 2: map[px:192.8 sym:AAPL venue:XNAS]
trades holds 3 rows
1 Parquet file(s) ready for a query
```

Run it again with the same data directory. The rows of the first run are still there, so the second run appends rows 3 to 5 and prints `trades holds 6 rows`.

Things to see in the output:

- The third row has a column, `venue`, that the first two do not have. Columns come from the data. You do not declare a schema.
- An append gets the next positions in the namespace. A position never changes.

## Next

- Query the Parquet files with DuckDB: [pkg/engine/README.md](../../../pkg/engine/README.md#querying-a-namespace-with-duckdb).
- Add an S3 tier with `eng.WithS3(...)`.
- The same engine with no Go code: `statefs local append`, `read`, `schema` and `compact` ([cli/recipes.md](../../cli/recipes.md#the-engine-on-a-data-directory-no-server)).
