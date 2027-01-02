// fetch_during_merge_test.go tests how a block fetch and a compaction pass
// wait for each other (ENG-9): on the same namespace they do, on two
// namespaces they do not.
package replication

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// hold parks the calls of one kind on one namespace until the test opens it.
type hold struct {
	prefix  string
	entered chan struct{}
	gate    chan struct{}
	enter   sync.Once
	open    func()
}

func newHold(t *testing.T, namespace string) *hold {
	h := &hold{prefix: namespace + "/", entered: make(chan struct{}), gate: make(chan struct{})}
	h.open = sync.OnceFunc(func() { close(h.gate) })
	t.Cleanup(h.open)
	return h
}

func (h *hold) wait(path string) {
	if h == nil || !strings.HasPrefix(path, h.prefix) {
		return
	}

	h.enter.Do(func() { close(h.entered) })
	<-h.gate
}

// slowTier is an S3 stand-in, kept in a directory, whose uploads and reads a
// test can hold.
type slowTier struct {
	types.TierStorage
	mu            sync.Mutex
	writes, reads *hold
}

func (s *slowTier) holds() (writes, reads *hold) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes, s.reads
}

func (s *slowTier) set(writes, reads *hold) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes, s.reads = writes, reads
}

func (s *slowTier) Write(ctx context.Context, path string, data io.Reader) (int64, error) {
	writes, _ := s.holds()
	writes.wait(path)
	return s.TierStorage.Write(ctx, path, data)
}

func (s *slowTier) Read(ctx context.Context, path string) (io.ReadCloser, error) {
	_, reads := s.holds()
	reads.wait(path)
	return s.TierStorage.Read(ctx, path)
}

// tieredEngine merges at two blocks, uploads to the stand-in, and deletes the
// merged blocks in the same pass.
func tieredEngine(t *testing.T) (*engine.Engine, *slowTier) {
	t.Helper()
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 10
	cfg.DiskCacheDisabled = true // each read of an S3 block goes to the stand-in
	cfg.Compaction.MinBlocksToCompact = 2
	cfg.Compaction.MaxRowsPerFile = 1000
	cfg.Compaction.TombstoneTTL = 0
	e, err := engine.NewEngine(cfg, testLogger())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = e.Close() })
	store, err := tier.NewLocalStorage(filepath.Join(dir, "s3"))
	if err != nil {
		t.Fatal(err)
	}

	s3 := &slowTier{TierStorage: store}
	e.WithS3(s3)
	return e, s3
}

// fillBlocks adds three sealed blocks of 10 rows.
func fillBlocks(t *testing.T, e *engine.Engine, ns string, from int) {
	t.Helper()
	ctx := context.Background()
	for i := from; i < from+30; i += 10 {
		if _, err := e.Append(ctx, ns, makeRecs(i, 10)); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := e.SealTail(ctx, ns, false); err != nil {
		t.Fatal(err)
	}
}

// fetchFirst asks for the manifest of ns and fetches its first block, as the
// query service does.
func fetchFirst(ctx context.Context, feed replicafeedpb.ReplicaFeedClient, ns string) ([]byte, error) {
	manifest, err := feed.SnapshotManifest(ctx, &replicafeedpb.SnapshotManifestRequest{Namespace: ns})
	if err != nil {
		return nil, err
	}

	stream, err := feed.FetchBlock(ctx, &replicafeedpb.FetchBlockRequest{Namespace: ns, Id: manifest.Blocks[0].Id})
	if err != nil {
		return nil, err
	}

	var data []byte
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return data, nil
		}

		if err != nil {
			return nil, err
		}

		data = append(data, chunk.Data...)
	}
}

// While a merge of namespace "a" is in its upload, the manifest and a block of
// namespace "b" must come back.
func TestAFetchDoesNotWaitForAMergeOfAnotherNamespace(t *testing.T) {
	e, s3 := tieredEngine(t)
	fillBlocks(t, e, "a", 0)
	fillBlocks(t, e, "b", 0)
	_, conn := startFeed(t, e)

	upload := newHold(t, "a")
	s3.set(upload, nil)
	merge := make(chan error, 1)
	go func() { merge <- e.Compact(context.Background(), "a") }()
	<-upload.entered

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	data, err := fetchFirst(ctx, replicafeedpb.NewReplicaFeedClient(conn), "b")
	if err != nil {
		t.Errorf("the fetch of b did not end while a merged; after %v: %v", time.Since(start).Round(time.Millisecond), err)
	}

	if err == nil && len(data) == 0 {
		t.Error("the fetch of b answered no bytes")
	}

	t.Logf("fetch of b during the merge of a: %v", time.Since(start).Round(time.Microsecond))
	upload.open()
	if err := <-merge; err != nil {
		t.Fatal(err)
	}
}

// While a fetch of "b" reads a block, a pass of "b" waits: it must not merge
// and delete that block. A pass of "a" goes on, also with the pass of "b"
// waiting, and it does not delete the block either (one cleanup serves every
// namespace).
func TestAPassWaitsOnlyForFetchesOfItsOwnNamespace(t *testing.T) {
	e, s3 := tieredEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fillBlocks(t, e, "a", 0)
	fillBlocks(t, e, "b", 0)
	if err := e.Compact(ctx, "b"); err != nil {
		t.Fatal(err)
	}

	blocks, err := e.SealedBlocks(ctx, "b")
	if err != nil || len(blocks) != 1 || blocks[0].Tier != types.TierS3 {
		t.Fatalf("b must be one S3 block: %+v (%v)", blocks, err)
	}

	served := blocks[0].Path
	fillBlocks(t, e, "b", 30) // the next pass of b merges the served block away
	_, conn := startFeed(t, e)

	read := newHold(t, "b")
	s3.set(nil, read)
	type answer struct {
		data []byte
		err  error
	}
	fetched := make(chan answer, 1)
	go func() {
		data, err := fetchFirst(ctx, replicafeedpb.NewReplicaFeedClient(conn), "b")
		fetched <- answer{data, err}
	}()
	<-read.entered
	s3.set(nil, nil) // only the fetch is held, not the reads of a merge

	passOfB := make(chan error, 1)
	go func() { passOfB <- e.Compact(ctx, "b") }()
	select {
	case err := <-passOfB:
		t.Fatalf("the pass of b did not wait for the fetch of b (%v)", err)
	case <-time.After(200 * time.Millisecond):
	}

	short, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if err := e.Compact(short, "a"); err != nil {
		t.Errorf("the pass of a waited for the fetch of b: %v", err)
	}

	if ok, err := s3.Exists(ctx, served); err != nil || !ok {
		t.Errorf("the served block is gone during its fetch (%v)", err)
	}

	size, _ := s3.Size(ctx, served)
	read.open()
	got := <-fetched
	if got.err != nil || int64(len(got.data)) != size {
		t.Errorf("the fetch answered %d bytes of %d: %v", len(got.data), size, got.err)
	}

	if err := <-passOfB; err != nil {
		t.Fatal(err)
	}

	if ok, _ := s3.Exists(ctx, served); ok {
		t.Error("the pass of b did not merge the block after the fetch ended")
	}
}
