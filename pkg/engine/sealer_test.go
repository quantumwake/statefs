package engine

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// TestSealerPoolConcurrentNamespaces exercises the poolSealer (SealWorkers > 1):
// many namespaces append concurrently with frequent rotation, so seals fan across
// workers. Reading each namespace back must yield every row, contiguous and in
// order — i.e. the pool preserves FIFO-per-namespace and loses/duplicates nothing.
func TestSealerPoolConcurrentNamespaces(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.SealWorkers = 8      // select the pool strategy
	cfg.MaxRowsPerFile = 100 // frequent rotation ⇒ many seals fanned across workers
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	const (
		nNs     = 12
		batches = 20
		batch   = 50 // 20×50 = 1000 rows/ns ⇒ ~10 seals/ns
	)
	var wg sync.WaitGroup
	for n := 0; n < nNs; n++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ns := fmt.Sprintf("ns-%d", id)
			for b := 0; b < batches; b++ {
				if _, err := e.Append(ctx, ns, makeRecs(b*batch, batch)); err != nil {
					t.Errorf("append %s: %v", ns, err)
					return
				}
			}
		}(n)
	}
	wg.Wait()

	for n := 0; n < nNs; n++ {
		ns := fmt.Sprintf("ns-%d", n)
		res, err := e.Read(ctx, ns, 0, batches*batch)
		if err != nil {
			t.Fatalf("read %s: %v", ns, err)
		}
		if len(res.Records) != batches*batch {
			t.Fatalf("%s: got %d rows, want %d (rows lost across the seal pool?)", ns, len(res.Records), batches*batch)
		}
		assertContiguous(t, res.Records, 0)
	}
}
