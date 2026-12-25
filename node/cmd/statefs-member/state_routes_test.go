package main

// state_routes_test.go exercises the read/append caps (2026-09-18
// incident) against the real registerStateRoutes mux — see
// index_routes_test.go and declarations_test.go for why a full replicated
// *node.Node is a heavier rig than these handler tests need: a Node built
// with node.New but never Started answers Cordoned/SyncFloor correctly
// (they read a sync.Map whose zero value is exactly "not cordoned"/"not
// synced") and is never asked anything past those two checks, because
// every cap refusal below fires before the door is ever consulted.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/node/door"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// newCapsTestMember builds a Node cheap enough for these tests: New, never
// Started, so it never dials a directory. See the file doc comment for why
// that is sufficient for every cap refusal exercised here.
func newCapsTestMember(t *testing.T, eng *engine.Engine) *node.Node {
	t.Helper()

	member, err := node.New(node.Config{
		GroupID:    "g",
		InstanceID: "i",
		Engine:     eng,
		Directory:  directory.New("http://unused.invalid", "", nil),
	})
	if err != nil {
		t.Fatalf("new node: %v", err)
	}

	return member
}

// newCapsTestServer wires registerStateRoutes onto a bare mux with an open
// (nil verifier) ticket gate — the smallest rig the caps need.
func newCapsTestServer(t *testing.T, eng *engine.Engine, member *node.Node, caps memberCaps) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	registerStateRoutes(mux, member, eng, newTicketGate(nil, nil, admission{}), caps, &node.ReadMeter{})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// defaultTestCaps mirrors the member's own defaults (main.go).
func defaultTestCaps() memberCaps {
	return memberCaps{
		ReadMaxRows:       readMaxRowsDefault,
		ReadMaxBytes:      readMaxBytesDefault,
		AppendMaxBytes:    appendMaxBytesDefault,
		AppendMaxRows:     appendMaxRowsDefault,
		AppendMaxRowBytes: appendMaxRowBytesDefault,
	}
}

func newCapsTestEngine(t *testing.T) *engine.Engine {
	t.Helper()

	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")

	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	t.Cleanup(func() { eng.Close() })
	return eng
}

// TestReadHandlerClampsLimitAboveCap pins the read row cap: a limit above
// ReadMaxRows is CLAMPED, not refused — the API already pages via
// HasMore/NextOffset, so a clamped read simply answers fewer rows with
// HasMore: true.
func TestReadHandlerClampsLimitAboveCap(t *testing.T) {
	eng := newCapsTestEngine(t)
	ctx := context.Background()
	ns := "clamp-ns"

	const rowCount = 20
	for i := 0; i < rowCount; i++ {
		if _, err := eng.Append(ctx, ns, []types.Record{{"i": int64(i)}}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	caps := defaultTestCaps()
	caps.ReadMaxRows = 5
	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), caps)

	resp, err := http.Get(server.URL + "/api/v1/state/" + ns + "?offset=0&limit=1000")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	var result types.ReadResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if len(result.Records) != 5 {
		t.Fatalf("records = %d, want 5 (clamped to ReadMaxRows)", len(result.Records))
	}
	if !result.HasMore {
		t.Fatalf("has_more = false, want true (%d of %d rows read)", len(result.Records), rowCount)
	}
	if result.NextOffset != 5 {
		t.Fatalf("next_offset = %d, want 5", result.NextOffset)
	}
}

// TestReadHandlerLimitZeroKeepsTotalRowsContract pins a contract another
// branch also tests: limit=0 answers total_rows honestly with no block
// touched (offset >= totalRows || limit <= 0 returns first, read.go) — the
// row-cap clamp above must never interfere with it, since clamping only
// ever LOWERS a limit that started positive.
func TestReadHandlerLimitZeroKeepsTotalRowsContract(t *testing.T) {
	eng := newCapsTestEngine(t)
	ctx := context.Background()
	ns := "limit-zero-ns"

	if _, err := eng.Append(ctx, ns, []types.Record{{"a": 1}, {"a": 2}, {"a": 3}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), defaultTestCaps())

	resp, err := http.Get(server.URL + "/api/v1/state/" + ns + "?offset=0&limit=0")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	var result types.ReadResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if result.TotalRows != 3 {
		t.Fatalf("total_rows = %d, want 3", result.TotalRows)
	}
	if len(result.Records) != 0 {
		t.Fatalf("records = %d, want 0 (limit=0 touches no block)", len(result.Records))
	}
	if result.HasMore {
		t.Fatalf("has_more = true, want false (limit<=0 returns first, per read.go)")
	}
}

// TestAppendHandlerOverRowsReturns413 pins the row cap: more records than
// AppendMaxRows in one append answers 413 with code "append_too_many_rows",
// checked AFTER the ticket gate and AFTER JSON decoding.
func TestAppendHandlerOverRowsReturns413(t *testing.T) {
	eng := newCapsTestEngine(t)
	caps := defaultTestCaps()
	caps.AppendMaxRows = 3
	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), caps)

	records := make([]map[string]any, 4)
	for i := range records {
		records[i] = map[string]any{"i": i}
	}
	body, _ := json.Marshal(records)

	resp, err := http.Post(server.URL+"/api/v1/state/rows-ns", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}

	var out map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["code"] != "append_too_many_rows" {
		t.Fatalf("code = %q, want append_too_many_rows (body: %+v)", out["code"], out)
	}
}

// TestAppendHandlerOverBytesReturns413 pins the byte cap: a body over
// AppendMaxBytes answers 413 with code "append_too_large" — detected via
// errors.As(*http.MaxBytesError), not the generic 400 "body read failed"
// an oversized body answered before this cap existed.
func TestAppendHandlerOverBytesReturns413(t *testing.T) {
	eng := newCapsTestEngine(t)
	caps := defaultTestCaps()
	caps.AppendMaxBytes = 64
	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), caps)

	body := []byte(`[{"a":"` + strings.Repeat("x", 200) + `"}]`)

	resp, err := http.Post(server.URL+"/api/v1/state/bytes-ns", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}

	var out map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["code"] != "append_too_large" {
		t.Fatalf("code = %q, want append_too_large (body: %+v)", out["code"], out)
	}
}

// TestAppendHandlerRowTooLargeReturns413 pins RFC-0022 D-M9: a single
// record over AppendMaxRowBytes answers 413 with code "row_too_large",
// naming the offending record's index — and does not just fall back to the
// generic "bad_body" 400.
func TestAppendHandlerRowTooLargeReturns413(t *testing.T) {
	eng := newCapsTestEngine(t)
	caps := defaultTestCaps()
	caps.AppendMaxRowBytes = 20
	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), caps)

	body := []byte(`[{"a":"x"},{"a":"` + strings.Repeat("y", 100) + `"}]`)

	resp, err := http.Post(server.URL+"/api/v1/state/row-too-large-ns", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}

	var out map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["code"] != "row_too_large" {
		t.Fatalf("code = %q, want row_too_large (body: %+v)", out["code"], out)
	}
	if !strings.Contains(out["error"], "1") {
		t.Fatalf("error message %q should name the offending record's index (1)", out["error"])
	}
}

// TestWriteAppendErrorOverWriteBudgetReturns503 pins RFC-0022 D-M8's HTTP
// mapping directly against writeAppendError (rather than the full mux + a
// *node.Node, whose door refuses everything here since it never settles
// leadership without a real directory — see newCapsTestMember's doc
// comment): a bare engine.ErrOverWriteBudget answers 503 with Retry-After
// and code "over_write_budget", the same shape over_memory_budget uses.
func TestWriteAppendErrorOverWriteBudgetReturns503(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/state/write-budget-ns", nil)

	writeAppendError(rec, req, engine.ErrOverWriteBudget)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatalf("Retry-After header missing")
	}

	var out map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["code"] != "over_write_budget" {
		t.Fatalf("code = %q, want over_write_budget (body: %+v)", out["code"], out)
	}
}

// TestWriteAppendErrorDamagedWAL: the client learns that an operator must act,
// and it does not learn a path on the member's disk.
func TestWriteAppendErrorDamagedWAL(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/state/ns", nil)
	writeAppendError(rec, req, fmt.Errorf("append: %w", &engine.DamagedWALError{Namespace: "ns", Path: "/data/blocks/ns/wal/0.wal", Reason: "bad wal magic"}))
	var out map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusInternalServerError || out["code"] != "wal_damaged" || strings.Contains(out["error"], "/data") {
		t.Fatalf("status %d, body %v", rec.Code, out)
	}
}

// TestWriteAppendErrorWrappedOverWriteBudgetStillMaps pins that a WRAPPED
// ErrOverWriteBudget (fmt.Errorf("...: %w", ...), the shape a real engine
// call actually returns) still maps via errors.Is, not a direct ==.
func TestWriteAppendErrorWrappedOverWriteBudgetStillMaps(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/state/write-budget-ns", nil)

	writeAppendError(rec, req, fmt.Errorf("wal append: %w", engine.ErrOverWriteBudget))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

// --- engine.ErrOverMemoryBudget / ErrBlockExceedsBudget -> 503/507 ---
//
// A LOCAL-tier sealed block is read through its OPEN FILE (readBlockRecords,
// pkg/engine/read.go) and never touches the block-load budget at all (see
// readBlockRecords's doc comment there) — so exercising these two refusals at
// the HTTP layer needs a block the file-backed path CANNOT reach: an
// S3-tier block with the disk cache disabled. memberFakeTier below stands
// in for S3; a single LOCAL block cannot become S3-tier by itself
// (pkg/compaction only ever retiers the OUTPUT of a merge, never a solo
// block), so the fixture appends twice and compacts once.

// memberFakeTier is an in-memory types.TierStorage, standing in for S3.
type memberFakeTier struct {
	data map[string][]byte
}

func newMemberFakeTier() *memberFakeTier { return &memberFakeTier{data: map[string][]byte{}} }

func (m *memberFakeTier) Write(_ context.Context, path string, r io.Reader) (int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	m.data[path] = b
	return int64(len(b)), nil
}

func (m *memberFakeTier) Read(_ context.Context, path string) (io.ReadCloser, error) {
	b, ok := m.data[path]
	if !ok {
		return nil, fmt.Errorf("not found: %s", path)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memberFakeTier) Delete(_ context.Context, path string) error {
	delete(m.data, path)
	return nil
}

func (m *memberFakeTier) Exists(_ context.Context, path string) (bool, error) {
	_, ok := m.data[path]
	return ok, nil
}

func (m *memberFakeTier) Size(_ context.Context, path string) (int64, error) {
	b, ok := m.data[path]
	if !ok {
		return 0, fmt.Errorf("not found: %s", path)
	}
	return int64(len(b)), nil
}

// blockingMemberTier wraps memberFakeTier and blocks each Read until
// proceed is closed — the same deterministic-overlap seam
// pkg/engine/budget_test.go uses, redefined here because it is unexported
// there. Size is never blocked, matching readBlockFromTier's real order
// (Size, then acquire, then Read): a refused acquire never reaches Read.
type blockingMemberTier struct {
	*memberFakeTier
	started chan struct{}
	proceed chan struct{}
}

func (b *blockingMemberTier) Read(ctx context.Context, path string) (io.ReadCloser, error) {
	b.started <- struct{}{}
	<-b.proceed
	return b.memberFakeTier.Read(ctx, path)
}

// seedOneS3Block appends two tiny records (as two LOCAL blocks) and
// compacts them into ONE merged, S3-tier block on tier — see this test
// group's doc comment for why a merge is required.
func seedOneS3Block(t *testing.T, eng *engine.Engine, ns string) {
	t.Helper()

	ctx := context.Background()
	if _, err := eng.Append(ctx, ns, []types.Record{{"a": "one"}}); err != nil {
		t.Fatalf("append 1: %v", err)
	}
	if _, err := eng.Append(ctx, ns, []types.Record{{"a": "two"}}); err != nil {
		t.Fatalf("append 2: %v", err)
	}
	if err := eng.Compact(ctx, ns); err != nil {
		t.Fatalf("compact: %v", err)
	}
}

func newBudgetMemberEngine(t *testing.T, budgetBytes int64) (*engine.Engine, *blockingMemberTier) {
	t.Helper()

	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.DiskCacheDisabled = true // never stage the S3 block locally
	cfg.BlockLoadBudgetBytes = budgetBytes
	cfg.Compaction.MinBlocksToCompact = 2

	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	tier := &blockingMemberTier{memberFakeTier: newMemberFakeTier(), started: make(chan struct{}, 4), proceed: make(chan struct{})}
	close(tier.proceed) // reads proceed immediately unless a test reopens this
	eng.WithS3(tier)

	return eng, tier
}

// TestReadHandlerBlockExceedsBudgetReturns507 pins a block whose own size
// exceeds the WHOLE budget: 507, code "block_exceeds_budget", not
// retryable.
func TestReadHandlerBlockExceedsBudgetReturns507(t *testing.T) {
	eng, _ := newBudgetMemberEngine(t, 8) // smaller than any real parquet block
	ns := "budget-507"
	seedOneS3Block(t, eng, ns)

	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), defaultTestCaps())

	resp, err := http.Get(server.URL + "/api/v1/state/" + ns + "?offset=0&limit=10")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusInsufficientStorage {
		t.Fatalf("status = %d, want 507", resp.StatusCode)
	}

	var out map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["code"] != "block_exceeds_budget" {
		t.Fatalf("code = %q, want block_exceeds_budget (body: %+v)", out["code"], out)
	}
}

// TestReadHandlerOverMemoryBudgetReturns503 pins the transient refusal: a
// budget that admits ONE concurrent load of the block but not two answers
// the second, overlapping request 503 with Retry-After and code
// "over_memory_budget" — refused immediately, never queued. The budget
// (400 bytes) is sized generously against seedOneS3Block's tiny
// single-field records: comfortably fits ONE such block resident, not two
// held at once.
func TestReadHandlerOverMemoryBudgetReturns503(t *testing.T) {
	const budgetBytes = 400
	ns := "budget-503-fixed"

	eng, tier := newBudgetMemberEngine(t, budgetBytes)
	seedOneS3Block(t, eng, ns)

	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), defaultTestCaps())

	// Block the NEXT read so a second, concurrent one finds the budget
	// already spent.
	tier.proceed = make(chan struct{})

	type getResult struct {
		status int
		body   map[string]string
		header http.Header
	}
	firstDone := make(chan getResult, 1)
	go func() {
		resp, err := http.Get(server.URL + "/api/v1/state/" + ns + "?offset=0&limit=10")
		if err != nil {
			firstDone <- getResult{status: -1}
			return
		}
		defer resp.Body.Close()
		var out map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&out)
		firstDone <- getResult{status: resp.StatusCode, body: out, header: resp.Header}
	}()

	select {
	case <-tier.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first read never reached the tier")
	}

	resp2, err := http.Get(server.URL + "/api/v1/state/" + ns + "?offset=0&limit=10")
	if err != nil {
		t.Fatalf("second get: %v", err)
	}
	defer resp2.Body.Close()

	if resp2.StatusCode != http.StatusServiceUnavailable {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("status = %d, want 503 (body: %s)", resp2.StatusCode, body)
	}
	if resp2.Header.Get("Retry-After") == "" {
		t.Fatalf("Retry-After header missing on the 503")
	}

	var out map[string]string
	if err := json.NewDecoder(resp2.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["code"] != "over_memory_budget" {
		t.Fatalf("code = %q, want over_memory_budget (body: %+v)", out["code"], out)
	}

	close(tier.proceed)
	first := <-firstDone
	if first.status != http.StatusOK {
		t.Fatalf("first read status = %d, want 200 (body: %+v)", first.status, first.body)
	}
}

// TestAppendHandlerBadBodyCarriesCode pins the RFC-0022 §6.3 row this
// branch's first writing pass left out: a body that reads fine but is not a
// JSON array of records is 400 with code "bad_body". Without the code a
// client cannot tell a malformed body from any other 400 the member
// answers, which is the whole reason the code field exists.
func TestAppendHandlerBadBodyCarriesCode(t *testing.T) {
	eng := newCapsTestEngine(t)
	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), defaultTestCaps())

	for _, body := range []string{`{"not":"an array"}`, `[1,2,3`, ``} {
		resp, err := http.Post(server.URL+"/api/v1/state/ns", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("post %q: %v", body, err)
		}

		var out map[string]string
		decodeErr := json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()

		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("body %q: status = %d, want 400", body, resp.StatusCode)
		}
		if decodeErr != nil {
			t.Fatalf("body %q: refusal body did not decode: %v", body, decodeErr)
		}
		if out["code"] != "bad_body" {
			t.Fatalf("body %q: code = %q, want bad_body (body: %+v)", body, out["code"], out)
		}
	}
}

// TestRowsHandlerOverPositionCapCarriesCode pins the /rows refusal: more
// positions than READ_MAX_ROWS is REFUSED, not clamped (dropping positions
// would answer a caller's later ones as "missing" indistinguishably from
// "past the head"), and the refusal names itself like every other.
//
// Both SDKs batch /rows at 256 positions per request (client/index.go's
// rowsPerRequest, clients/python's ROWS_PER_REQUEST), so no shipped caller
// reaches this cap; it bounds a hand-written one.
func TestRowsHandlerOverPositionCapCarriesCode(t *testing.T) {
	eng := newCapsTestEngine(t)
	if _, err := eng.Append(context.Background(), "rows-cap", []types.Record{{"a": 1}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	mux := http.NewServeMux()
	registerIndexRoutes(mux, eng, newTicketGate(nil, nil, admission{}), 4, &node.ReadMeter{})
	server := httptest.NewServer(mux)
	defer server.Close()

	resp, err := http.Get(server.URL + "/api/v1/state/rows-cap/rows?positions=0,1,2,3,4")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}

	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["code"] != "too_many_positions" {
		t.Fatalf("code = %v, want too_many_positions (body: %+v)", out["code"], out)
	}

	// Under the cap the same route still answers normally.
	ok, err := http.Get(server.URL + "/api/v1/state/rows-cap/rows?positions=0")
	if err != nil {
		t.Fatalf("get under cap: %v", err)
	}
	defer ok.Body.Close()
	if ok.StatusCode != http.StatusOK {
		t.Fatalf("under-cap status = %d, want 200", ok.StatusCode)
	}
}

// TestRowsUnavailableAnswers503WithACode pins the refusal for an empty page
// that would have claimed has_more (engine.ErrRowsUnavailable): retryable,
// with Retry-After and a stable code, never a 200 a paging client spins on.
func TestRowsUnavailableAnswers503WithACode(t *testing.T) {
	recorder := httptest.NewRecorder()
	writeEngineError(recorder, fmt.Errorf("read: %w", engine.ErrRowsUnavailable))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", recorder.Code)
	}
	if got := recorder.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}

	var body map[string]string
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["code"] != "rows_unavailable" {
		t.Fatalf("code = %q, want rows_unavailable", body["code"])
	}
}

// TestAppendHandlerBodyShapesUnchangedByRawDecode pins that decoding into
// []json.RawMessage first (RFC-0022 D-M9, so a per-record byte cap can be
// measured off the request's own bytes) did not move any body-shape answer
// this route already gave. The shapes that could plausibly have shifted are
// the ones where the two-stage decode disagrees with the old single
// json.Unmarshal into []types.Record: an element that is valid JSON but not
// an object now fails on the SECOND stage rather than the first, and must
// still answer the same 400 "bad_body".
func TestAppendHandlerBodyShapesUnchangedByRawDecode(t *testing.T) {
	eng := newCapsTestEngine(t)
	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), defaultTestCaps())

	cases := []struct {
		name     string
		body     string
		wantCode string // "" = not a 400 bad_body case
		wantHTTP int
	}{
		{"non-array object", `{"a":1}`, "bad_body", http.StatusBadRequest},
		{"not json at all", `nonsense`, "bad_body", http.StatusBadRequest},
		{"array of numbers", `[1,2,3]`, "bad_body", http.StatusBadRequest},
		{"array of strings", `["a"]`, "bad_body", http.StatusBadRequest},
		{"array of arrays", `[[1]]`, "bad_body", http.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Post(server.URL+"/api/v1/state/body-shape-ns", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tc.wantHTTP {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantHTTP)
			}
			var out map[string]string
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if out["code"] != tc.wantCode {
				t.Fatalf("code = %q, want %q (body: %+v)", out["code"], tc.wantCode, out)
			}
		})
	}
}

// TestAppendHandlerAcceptedBodyShapesStillAccepted is the other half: two
// bodies the old single json.Unmarshal into []types.Record ACCEPTED, which
// the two-stage decode must still accept. `[null]` is the interesting one —
// unmarshaling JSON null into a map succeeds and yields a nil map, in both
// the old shape and the new, so it is not a bad_body and never was. The
// route's own rig never settles leadership, so the assertion is on what the
// answer is NOT: not a 400, not a 413.
func TestAppendHandlerAcceptedBodyShapesStillAccepted(t *testing.T) {
	eng := newCapsTestEngine(t)
	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), defaultTestCaps())

	for _, body := range []string{`[]`, `[null]`} {
		t.Run(body, func(t *testing.T) {
			resp, err := http.Post(server.URL+"/api/v1/state/accepted-body-ns", "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d for body %s; it must not be refused as bad_body or too large", resp.StatusCode, body)
			}
		})
	}
}

// ─── the read-rate meter ────────────────────────────────────────────

// TestReadHandlerRecordsSuccessfulReads pins readHandler records
// exactly one request and the rows actually returned on each successful
// read, accumulating across calls.
func TestReadHandlerRecordsSuccessfulReads(t *testing.T) {
	eng := newCapsTestEngine(t)
	ctx := context.Background()
	ns := "reads-meter-ns"

	for i := 0; i < 5; i++ {
		if _, err := eng.Append(ctx, ns, []types.Record{{"i": int64(i)}}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	reads := &node.ReadMeter{}
	mux := http.NewServeMux()
	registerStateRoutes(mux, newCapsTestMember(t, eng), eng, newTicketGate(nil, nil, admission{}), defaultTestCaps(), reads)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	resp, err := http.Get(server.URL + "/api/v1/state/" + ns + "?offset=0&limit=3")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	requests, rows := reads.Totals()
	if requests != 1 || rows != 3 {
		t.Fatalf("got (%d, %d), want (1, 3)", requests, rows)
	}

	// A second, distinct read accumulates rather than replacing.
	resp2, err := http.Get(server.URL + "/api/v1/state/" + ns + "?offset=3&limit=1000")
	if err != nil {
		t.Fatalf("get 2: %v", err)
	}
	resp2.Body.Close()

	requests, rows = reads.Totals()
	if requests != 2 || rows != 5 {
		t.Fatalf("got (%d, %d), want (2, 5)", requests, rows)
	}
}

// TestReadHandlerLimitZeroStillCountsAsARequest pins readHandler's own
// comment: a limit=0 head probe is still ONE recorded request, with zero
// rows — it reached the engine and got an honest answer, just no rows.
func TestReadHandlerLimitZeroStillCountsAsARequest(t *testing.T) {
	eng := newCapsTestEngine(t)
	ns := "limit-zero-reads-meter"
	if _, err := eng.Append(context.Background(), ns, []types.Record{{"a": 1}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	reads := &node.ReadMeter{}
	mux := http.NewServeMux()
	registerStateRoutes(mux, newCapsTestMember(t, eng), eng, newTicketGate(nil, nil, admission{}), defaultTestCaps(), reads)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	resp, err := http.Get(server.URL + "/api/v1/state/" + ns + "?offset=0&limit=0")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	resp.Body.Close()

	if requests, rows := reads.Totals(); requests != 1 || rows != 0 {
		t.Fatalf("got (%d, %d), want (1, 0)", requests, rows)
	}
}

// TestReadHandlerRefusalRecordsNothing pins the other half of an
// engine refusal (block_exceeds_budget, 507 — same fixture as
// TestReadHandlerBlockExceedsBudgetReturns507) must not touch the meter —
// only a SUCCESSFUL read ever reaches reads.Record.
func TestReadHandlerRefusalRecordsNothing(t *testing.T) {
	eng, _ := newBudgetMemberEngine(t, 8) // smaller than any real parquet block
	ns := "budget-507-reads-meter"
	seedOneS3Block(t, eng, ns)

	reads := &node.ReadMeter{}
	mux := http.NewServeMux()
	registerStateRoutes(mux, newCapsTestMember(t, eng), eng, newTicketGate(nil, nil, admission{}), defaultTestCaps(), reads)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	resp, err := http.Get(server.URL + "/api/v1/state/" + ns + "?offset=0&limit=10")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusInsufficientStorage {
		t.Fatalf("status = %d, want 507 (the refusal this test needs)", resp.StatusCode)
	}

	if requests, rows := reads.Totals(); requests != 0 || rows != 0 {
		t.Fatalf("refused read recorded (%d, %d), want (0, 0)", requests, rows)
	}
}

// admitWrites opens the member's write door. A node that never joined a
// directory stays a follower, and the append route refuses before the
// engine sees the ticket.
func admitWrites(member *node.Node) {
	field := reflect.ValueOf(member).Elem().FieldByName("door")
	opened := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
	opened.Interface().(*door.Door).Open()
}

// The append route charges the verified ticket. With the holder removed,
// the identity share does not apply and the second append is accepted.
func TestTheAppendRouteChargesTheTicket(t *testing.T) {
	measure := openRouteEngine(t, 1<<20, 1<<20, 1<<20)
	postMeasure := newTenantRoute(t, measure)
	if code, msg := postMeasure("alice", "acme", "ns-measure"); code != http.StatusOK {
		t.Fatalf("measure append = %d %s", code, msg)
	}
	row := measure.WriteBudgetStats().HeldBytes
	if row < 2 {
		t.Fatalf("one row holds %d", row)
	}

	budget := 2 * row
	eng := openRouteEngine(t, budget, 1, budget)
	post := newTenantRoute(t, eng)
	if code, msg := post("alice", "acme", "ns-a"); code != http.StatusOK {
		t.Fatalf("first append = %d %s", code, msg)
	}
	if code, msg := post("alice", "acme", "ns-b"); code != http.StatusServiceUnavailable {
		t.Fatalf("same identity past its share = %d %s", code, msg)
	}
	if code, msg := post("bob", "other", "ns-c"); code != http.StatusOK {
		t.Fatalf("another identity = %d %s", code, msg)
	}
}

// The append route charges the ticket's tenant. With the tenant removed,
// the tenant share does not apply and the third append is accepted.
func TestTheAppendRouteChargesTheTenant(t *testing.T) {
	measure := openRouteEngine(t, 1<<20, 1<<20, 1<<20)
	postMeasure := newTenantRoute(t, measure)
	if code, msg := postMeasure("bob", "other", "ns-measure"); code != http.StatusOK {
		t.Fatalf("measure append = %d %s", code, msg)
	}
	row := measure.WriteBudgetStats().HeldBytes
	if row < 2 {
		t.Fatalf("one row holds %d", row)
	}

	// Three rows fit in the total. The third row is past the high mark, so
	// only the tenant share can refuse it.
	budget := 3*row + row/2
	eng := openRouteEngine(t, budget, budget, 1)
	post := newTenantRoute(t, eng)
	if code, msg := post("bob", "other", "ns-a"); code != http.StatusOK {
		t.Fatalf("other tenant = %d %s", code, msg)
	}
	if code, msg := post("alice", "acme", "ns-b"); code != http.StatusOK {
		t.Fatalf("first append of the tenant = %d %s", code, msg)
	}
	if code, msg := post("alice", "acme", "ns-c"); code != http.StatusServiceUnavailable {
		t.Fatalf("same tenant past its share = %d %s", code, msg)
	}
}

func openRouteEngine(t *testing.T, budget, identityShare, tenantShare int64) *engine.Engine {
	t.Helper()
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.WriteBudgetBytes = budget
	cfg.WriteIdentityShareBytes = identityShare
	cfg.WriteTenantShareBytes = tenantShare
	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func newTenantRoute(t *testing.T, eng *engine.Engine) func(user, tenant, ns string) (int, string) {
	t.Helper()
	member := newCapsTestMember(t, eng)
	admitWrites(member)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	gate := newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{})
	mux := http.NewServeMux()
	registerStateRoutes(mux, member, eng, gate, defaultTestCaps(), &node.ReadMeter{})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return func(user, tenant, ns string) (int, string) {
		t.Helper()
		body := []byte(`[{"k":"v"}]`)
		now := time.Now()
		raw, err := ticket.Mint(priv, ticket.Payload{
			User: user, Sub: user, Namespace: ns, Tenant: tenant,
			Verbs: []string{ticket.VerbWrite}, Exp: now.Add(time.Minute).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/state/"+ns, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if err := ticket.SignRequest(req, raw, body, now); err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return resp.StatusCode, string(msg)
	}
}

func TestWriteIdentityShareCoversTwoSegments(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Setenv("WRITE_IDENTITY_SHARE_BYTES", "")
	const segment = int64(4 << 10)
	const appendMax = int64(1 << 10)
	const budget = int64(64 << 10)
	want := 2*segment + appendMax
	if got := writeIdentityShareDefault(budget, segment, appendMax); got != want {
		t.Fatalf("default = %d, want %d", got, want)
	}
	if got := shareBytesOr(logger, "WRITE_IDENTITY_SHARE_BYTES", budget, want); got != want {
		t.Fatalf("unset env = %d, want %d", got, want)
	}
	if got := writeIdentityShareDefault(appendMax, segment, appendMax); got != appendMax {
		t.Fatalf("clamped = %d, want the budget %d", got, int64(appendMax))
	}
	seg := engine.DefaultConfig().SegmentMaxBytes
	wide := 2*seg + appendMax + 1
	if got := writeIdentityShareDefault(wide, 0, appendMax); got != 2*seg+appendMax {
		t.Fatalf("zero segment = %d, want two engine segment maxima plus one append", got)
	}
}

// TestWriteBudgetBytesDefaultsToAnEighth pins the write budget's default
// (RFC-0022 D-M8) against the arithmetic that chose it: a member's peak
// heap runs 2.3x-2.7x the unsealed bytes it admits (measured), so the
// block-load budget's quarter-of-the-limit rule would spend more than the
// container has once the read side is counted. One eighth of a 2 GiB
// member is 256 MiB admitted, measured at 577.6 MiB of peak heap with 8
// namespaces sealing at once — which leaves room for BLOCK_LOAD_BUDGET_BYTES'
// own 512 MiB under the 1.6 GiB GOMEMLIMIT.
func TestTheDefaultTenantShareIsHalfTheBudget(t *testing.T) {
	t.Setenv("WRITE_TENANT_SHARE_BYTES", "")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := engine.DefaultConfig()
	cfg.WriteBudgetBytes = 800
	if got := writeTenantShareBytes(logger, cfg); got != 400 {
		t.Fatalf("tenant share %d, want half of the budget", got)
	}
}

func TestWriteBudgetBytesDefaultsToAnEighth(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const appendMax = 8 << 20

	t.Setenv("WRITE_BUDGET_BYTES", "")

	if got := writeBudgetBytes(logger, 2<<30, true, appendMax); got != 256<<20 {
		t.Errorf("2 GiB cgroup: budget = %d, want %d (one eighth)", got, 256<<20)
	}
	if got := writeBudgetBytes(logger, 0, false, appendMax); got != 256<<20 {
		t.Errorf("no cgroup: budget = %d, want %d (the 256 MiB fallback)", got, 256<<20)
	}

	// An eighth of a very small limit would be under one append; the clamp
	// raises it to APPEND_MAX_BYTES rather than refusing every append.
	if got := writeBudgetBytes(logger, 32<<20, true, appendMax); got != appendMax {
		t.Errorf("32 MiB cgroup: budget = %d, want the APPEND_MAX_BYTES clamp %d", got, int64(appendMax))
	}

	// An operator-set 0 is not "disabled" — the computed default takes its place.
	t.Setenv("WRITE_BUDGET_BYTES", "0")
	if got := writeBudgetBytes(logger, 2<<30, true, appendMax); got != 256<<20 {
		t.Errorf("WRITE_BUDGET_BYTES=0: budget = %d, want the computed default %d", got, 256<<20)
	}

	// And an operator's own value is honoured.
	t.Setenv("WRITE_BUDGET_BYTES", "134217728")
	if got := writeBudgetBytes(logger, 2<<30, true, appendMax); got != 128<<20 {
		t.Errorf("operator-set budget = %d, want %d", got, 128<<20)
	}

	// The BLOCK-LOAD budget keeps its own quarter-of-the-limit rule: the two
	// look alike and sit next to each other, and changing the wrong one is an
	// easy mistake (it was made once while writing this).
	t.Setenv("BLOCK_LOAD_BUDGET_BYTES", "")
	if got := blockLoadBudgetBytes(logger, 2<<30, true); got != 512<<20 {
		t.Errorf("block-load budget on a 2 GiB cgroup = %d, want %d (a quarter, unchanged)", got, 512<<20)
	}
}

// TestWriteAppendErrorIndexOpenBusyReturns503 pins PERF-4's HTTP mapping:
// a first touch refused because every index-store opener slot is taken
// answers 503 with Retry-After and code "index_open_busy" — refused, never
// queued, in the same shape as the budgets.
func TestWriteAppendErrorIndexOpenBusyReturns503(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/state/index-busy-ns", nil)

	writeAppendError(rec, req, engine.ErrIndexOpenBusy)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("Retry-After header missing")
	}
	var out map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body: %v", err)
	}
	if out["code"] != "index_open_busy" {
		t.Fatalf("code = %q, want index_open_busy (body: %+v)", out["code"], out)
	}
}

// TestWriteIndexOpenErrorBusyReturns503 pins that a READ's first touch
// during an opener stampede is refused the way a write's is — 503,
// Retry-After, code index_open_busy — not a 500 nobody retries.
func TestWriteIndexOpenErrorBusyReturns503(t *testing.T) {
	rec := httptest.NewRecorder()
	writeIndexOpenError(rec, fmt.Errorf("open index ns.by_name: %w", engine.ErrIndexOpenBusy))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("status = %d, Retry-After %q; want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["code"] != "index_open_busy" {
		t.Fatalf("code = %q, want index_open_busy", out["code"])
	}

	rec = httptest.NewRecorder()
	writeIndexOpenError(rec, fmt.Errorf("open index ns.by_name: %w", errors.New("pebble: corrupt")))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("a broken store stays a 500: got %d", rec.Code)
	}
}

// TestWriteIndexReadErrorRangeTooWideReturns400 pins PERF-5's HTTP
// mapping: a range refused as too wide is the caller's to narrow — 400
// with code range_too_wide, no Retry-After — while a budget refusal on
// the same path keeps the block-load budget's 503.
func TestWriteIndexReadErrorRangeTooWideReturns400(t *testing.T) {
	rec := httptest.NewRecorder()
	writeIndexReadError(rec, fmt.Errorf("range on ns.by_seq: %w", index.ErrRangeTooWide))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["code"] != "range_too_wide" {
		t.Fatalf("code = %q, want range_too_wide (body: %+v)", out["code"], out)
	}

	rec = httptest.NewRecorder()
	writeIndexReadError(rec, fmt.Errorf("range on ns.by_seq: %w", engine.ErrOverMemoryBudget))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("a budget refusal keeps its 503 + Retry-After: got %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
}

// TestWriteAppendErrorInvalidNamespaceReturns400 pins SR-36's HTTP mapping:
// a namespace name the engine refuses is the caller's mistake — 400, code
// invalid_namespace, no Retry-After — on the append and the read funnels.
func TestWriteAppendErrorInvalidNamespaceReturns400(t *testing.T) {
	for _, write := range []func(http.ResponseWriter, error){
		func(w http.ResponseWriter, err error) {
			writeAppendError(w, httptest.NewRequest(http.MethodPost, "/api/v1/state/x", nil), err)
		},
		writeEngineError,
	} {
		rec := httptest.NewRecorder()
		write(rec, fmt.Errorf("append: %w", engine.ErrInvalidNamespace))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		var out map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out["code"] != "invalid_namespace" {
			t.Fatalf("code = %q, want invalid_namespace", out["code"])
		}
		if rec.Header().Get("Retry-After") != "" {
			t.Fatal("a bad name is not transient: no Retry-After")
		}
	}
}

// TestNamespaceRoutesRefuseAnEscapingName drives the member's real API
// handler — the admin delete and compact routes and the declarations
// route, which reach the engine outside the append/read funnels — with
// "..%2Fescape" (the router leaves an encoded separator alone) and expects
// the same 400 invalid_namespace from each, and nothing beside the root.
func TestNamespaceRoutesRefuseAnEscapingName(t *testing.T) {
	root := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(root, "blocks")
	cfg.ManifestPath = filepath.Join(root, "statefs.db")
	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	member := newCapsTestMember(t, eng)

	handler := apiHandler(member, eng, slog.Default(), "", nil, defaultTestCaps(), admission{}, &node.ReadMeter{}, defaultEventsCaps())

	for _, tc := range []struct{ method, path, body string }{
		{http.MethodDelete, "/admin/namespace/..%2Fescape", ""},
		{http.MethodPost, "/admin/compact/..%2Fescape", ""},
		{http.MethodPost, "/admin/indexes/..%2Fescape", `{"indexes":[]}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != http.StatusBadRequest || out["code"] != "invalid_namespace" {
			t.Fatalf("%s %s: %d %s, want 400 invalid_namespace", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	if _, statErr := os.Stat(filepath.Join(root, "escape")); !os.IsNotExist(statErr) {
		t.Fatal("a route created something beside the data root")
	}
}
