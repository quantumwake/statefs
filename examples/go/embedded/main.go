// Command embedded runs the statefs engine as a library inside this
// process: no server, no sign-in. It opens a data directory, appends two
// batches to a namespace, reads every row back, prints the discovered
// schema and closes the engine. Run it twice: the second run finds the
// rows of the first, because they are on disk.
//
//	go run ./embedded                 # from examples/go; data in ./data
//	go run ./embedded -data /tmp/sfs  # another data directory
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

func main() {
	dataDir := flag.String("data", "./data", "the data directory (created when missing)")
	namespace := flag.String("namespace", "trades", "the namespace to append to")
	flag.Parse()

	if err := run(context.Background(), *dataDir, *namespace); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, dataDir, namespace string) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("make data directory: %w", err)
	}

	// The data directory holds the Parquet blocks and the SQLite manifest.
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dataDir, "blocks")
	cfg.ManifestPath = filepath.Join(dataDir, "statefs.db")
	// The write-ahead log collects small appends and seals them into one
	// Parquet block. With the default WALSync ("always") every Append
	// fsyncs before it returns.
	cfg.WALEnabled = true

	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		return fmt.Errorf("open engine: %w", err)
	}
	defer eng.Close()

	batches := [][]types.Record{
		{{"sym": "AAPL", "px": 191.2}, {"sym": "MSFT", "px": 415.0}},
		{{"sym": "AAPL", "px": 192.8, "venue": "XNAS"}},
	}
	for _, batch := range batches {
		res, err := eng.Append(ctx, namespace, batch)
		if err != nil {
			return fmt.Errorf("append: %w", err)
		}

		fmt.Printf("appended rows %d..%d\n", res.RowStart, res.RowEnd)
	}

	// Read pages until the end. A page reports the next offset to ask for.
	var offset int64
	for {
		page, err := eng.Read(ctx, namespace, offset, 100)
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}

		for i, rec := range page.Records {
			fmt.Printf("row %d: %v\n", offset+int64(i), rec)
		}

		if !page.HasMore {
			fmt.Printf("%s holds %d rows\n", namespace, page.TotalRows)
			break
		}

		offset = page.NextOffset
	}

	// The Parquet files DuckDB (or any Parquet reader) can query, unsealed
	// rows included. cleanup removes the staged copies.
	paths, cleanup, err := eng.MaterializeLocal(ctx, namespace)
	if err != nil {
		return fmt.Errorf("materialize: %w", err)
	}
	defer cleanup()

	fmt.Printf("%d Parquet file(s) ready for a query\n", len(paths))
	return nil
}
