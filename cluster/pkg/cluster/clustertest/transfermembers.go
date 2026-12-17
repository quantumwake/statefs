package clustertest

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TransferMembers is a fake cluster.TransferMembers. It keeps a log of the
// calls ("verb:instance:namespace[:detail]") and answers from the function
// fields; a nil field gives the happy answer (prepare answers Head, import is
// done at once, release and cordon succeed).
type TransferMembers struct {
	mu    sync.Mutex
	calls []string

	// Head is what the default Prepare answers and the default Import copies.
	Head int64

	PrepareFn func(m cluster.Instance, ns, kind string) (cluster.TransferPrepared, error)
	ImportFn  func(m cluster.Instance, ns, source string, head int64) (cluster.TransferImported, error)
	ReleaseFn func(m cluster.Instance, ns string) error
	CordonFn  func(m cluster.Instance, ns string, cordoned bool) error

	// BlockImport, when set, makes every import wait for ctx to end (a
	// directory that stops in the middle of a copy).
	BlockImport chan struct{}
}

var _ cluster.TransferMembers = (*TransferMembers)(nil)

func (f *TransferMembers) log(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
}

// Calls answers a copy of the call log.
func (f *TransferMembers) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// Count answers how many calls start with prefix, for example "prepare:m1".
func (f *TransferMembers) Count(prefix string) int {
	n := 0
	for _, c := range f.Calls() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}

	return n
}

func (f *TransferMembers) Prepare(_ context.Context, m cluster.Instance, ns, kind string) (cluster.TransferPrepared, error) {
	f.log("prepare:%s:%s:%s", m.ID, ns, kind)
	if f.PrepareFn != nil {
		return f.PrepareFn(m, ns, kind)
	}

	return cluster.TransferPrepared{Head: f.Head, Watermark: f.Head}, nil
}

func (f *TransferMembers) Import(ctx context.Context, m cluster.Instance, ns, source string, head int64) (cluster.TransferImported, error) {
	f.log("import:%s:%s:%s", m.ID, ns, source)
	if f.BlockImport != nil {
		select {
		case <-ctx.Done():
			return cluster.TransferImported{}, ctx.Err()
		case <-f.BlockImport:
		}
	}

	if f.ImportFn != nil {
		return f.ImportFn(m, ns, source, head)
	}

	return cluster.TransferImported{Head: head, Done: true}, nil
}

func (f *TransferMembers) Release(_ context.Context, m cluster.Instance, ns string) error {
	f.log("release:%s:%s", m.ID, ns)
	if f.ReleaseFn != nil {
		return f.ReleaseFn(m, ns)
	}

	return nil
}

func (f *TransferMembers) Cordon(_ context.Context, m cluster.Instance, ns string, cordoned bool) error {
	f.log("cordon:%s:%s:%t", m.ID, ns, cordoned)
	if f.CordonFn != nil {
		return f.CordonFn(m, ns, cordoned)
	}

	return nil
}
