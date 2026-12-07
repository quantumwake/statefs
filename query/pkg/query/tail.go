package query

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/types"
	accesspkg "github.com/quantumwake/statefs/query/pkg/access"
)

// SDKTail is the v1 TailSource: a bounded positional scan of
// [from, head) through the pinned member's HTTP read API, written as
// JSONL (the only JSON left in the read path — capped by the unsealed
// segment). The recorded future implementation is a feed subscription
// (binary, continuously warm) behind the same port.
type SDKTail struct {
	SDK *client.Client
}

// Head implements access.TailSource: the namespace's head as the pinned
// member sees it, read with a ONE-ROW request rather than a scan, so a
// view that skips the tail still answers a true as_of head (P1). It acts
// as the caller for the same reason WriteTail does — the head is the
// member's data, behind the same data-plane ticket.
func (t SDKTail) Head(ctx context.Context, m accesspkg.Member, ns string) (int64, error) {
	head, err := SDKAs(t.SDK, CallerBearer(ctx)).Head(ctx, m.ScanURL, ns)
	if err != nil {
		return 0, fmt.Errorf("head of %s: %w", ns, err)
	}

	return head, nil
}

// WriteTail implements access.TailSource.
func (t SDKTail) WriteTail(ctx context.Context, m accesspkg.Member, ns string, from int64, dest string) (int64, error) {
	f, err := os.Create(dest)
	if err != nil {
		return 0, err
	}

	// Members enforce data-plane tickets: scan AS the caller when the
	// request stamped its bearer on the context (capability flow — the
	// query service holds no data authority of its own).
	enc := json.NewEncoder(f)
	n, err := SDKAs(t.SDK, CallerBearer(ctx)).Scan(ctx, m.ScanURL, ns, client.ScanOptions{Start: from}, func(_ int64, page []types.Record) error {
		for _, rec := range page {
			if err := enc.Encode(rec); err != nil {
				return err
			}
		}

		return nil
	})
	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		os.Remove(dest)
		return 0, err
	}

	return from + n, nil
}
