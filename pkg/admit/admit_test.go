package admit

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// a manual clock so the token-refill maths is exact, not wall-clock-flaky.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestLimiter(cfg Config) (*Limiter, *fakeClock) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	cfg.nowFunc = clk.now
	return New(cfg), clk
}

// One caller draining its burst is refused; a second caller in the same
// window is unaffected.
func TestOneCallerIsCappedWhileOthersPass(t *testing.T) {
	l, _ := newTestLimiter(Config{Rate: 10, Burst: 5})

	for i := 0; i < 5; i++ {
		if ok, _ := l.Allow("hot"); !ok {
			t.Fatalf("burst token %d should be admitted", i)
		}
	}

	ok, retry := l.Allow("hot")
	if ok {
		t.Fatal("the sixth request in the burst window must be refused")
	}

	if retry < time.Second {
		t.Fatalf("Retry-After must be at least a second, got %v", retry)
	}

	// A different caller has its own full bucket.
	if ok, _ := l.Allow("cold"); !ok {
		t.Fatal("a different caller must not be charged for the hot caller's flood")
	}
}

// Tokens refill at the configured rate, so a caller that waits is admitted
// again — the limiter throttles, it does not lock out.
func TestBucketRefillsOverTime(t *testing.T) {
	l, clk := newTestLimiter(Config{Rate: 2, Burst: 2}) // 2/s

	l.Allow("k")
	l.Allow("k")
	if ok, _ := l.Allow("k"); ok {
		t.Fatal("burst of 2 is spent")
	}

	clk.advance(500 * time.Millisecond) // one token at 2/s
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("one token should have refilled after 500ms at 2/s")
	}

	if ok, _ := l.Allow("k"); ok {
		t.Fatal("only one token refilled; the next is refused")
	}
}

// The bucket count is bounded by MaxKeys: a flood of distinct keys evicts
// the least-recently-used, so the defence cannot itself grow without limit.
func TestBucketsAreBoundedByLRU(t *testing.T) {
	l, _ := newTestLimiter(Config{Rate: 1, Burst: 1, MaxKeys: 100, Shards: 4})

	for i := 0; i < 100000; i++ {
		l.Allow("k" + strconv.Itoa(i))
	}

	if n := l.Len(); n > 100 {
		t.Fatalf("bucket count %d exceeds the cap of 100; the LRU is not evicting", n)
	}
}

// Sweep drops idle buckets and keeps active ones.
func TestSweepDropsIdleBuckets(t *testing.T) {
	l, clk := newTestLimiter(Config{Rate: 5, Burst: 5, IdleTTL: time.Minute})

	l.Allow("idle")
	clk.advance(30 * time.Second)
	l.Allow("active")
	clk.advance(31 * time.Second) // idle is now 61s old, active 31s

	if dropped := l.Sweep(); dropped != 1 {
		t.Fatalf("Sweep dropped %d, want 1 (only the idle bucket)", dropped)
	}

	if n := l.Len(); n != 1 {
		t.Fatalf("one bucket should remain, got %d", n)
	}
}

// A disabled limiter (Rate 0) admits everything and keeps no state, so
// wiring the middleware in before a rate is set changes nothing.
func TestDisabledLimiterAdmitsAll(t *testing.T) {
	l := New(Config{Rate: 0})
	if l.Enabled() {
		t.Fatal("Rate 0 must disable the limiter")
	}

	for i := 0; i < 1000; i++ {
		if ok, _ := l.Allow("anyone"); !ok {
			t.Fatal("a disabled limiter must admit every request")
		}
	}

	if l.Len() != 0 || l.Sweep() != 0 {
		t.Fatal("a disabled limiter holds no buckets and sweeps nothing")
	}
}

// A nil *Limiter is safe to call (a deployment that built none).
func TestNilLimiterIsSafe(t *testing.T) {
	var l *Limiter
	if l.Enabled() {
		t.Fatal("a nil limiter is not enabled")
	}

	if ok, _ := l.Allow("x"); !ok {
		t.Fatal("a nil limiter admits")
	}
}

// The middleware answers 429 with a Retry-After and the fixed code, and lets
// admitted requests through; an empty key skips the check.
func TestMiddleware429ContractAndSkip(t *testing.T) {
	l, _ := newTestLimiter(Config{Rate: 100, Burst: 1})
	served := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { served++; w.WriteHeader(http.StatusOK) })

	// key on a header; "" means skip.
	h := Middleware(l, func(r *http.Request) string { return r.Header.Get("Caller") }, next)

	call := func(caller string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/state/ns", nil)
		if caller != "" {
			req.Header.Set("Caller", caller)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := call("u1"); rec.Code != http.StatusOK {
		t.Fatalf("first request admitted: got %d", rec.Code)
	}

	rec := call("u1") // burst 1 spent
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request refused: got %d", rec.Code)
	}

	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Fatal("a 429 must carry Retry-After")
	} else if n, err := strconv.Atoi(ra); err != nil || n < 1 {
		t.Fatalf("Retry-After must be a whole number of seconds >= 1, got %q", ra)
	}

	var body map[string]string
	_ = json.NewDecoder(rec.Body).Decode(&body)
	if body["code"] != "rate_limited" {
		t.Fatalf("the 429 body carries code rate_limited, got %q", body["code"])
	}

	// An empty key is never metered, however many times it is called.
	for i := 0; i < 50; i++ {
		if rec := call(""); rec.Code != http.StatusOK {
			t.Fatalf("an empty key is never rate limited, got %d", rec.Code)
		}
	}

	if served == 0 {
		t.Fatal("admitted requests must reach the next handler")
	}
}

// ForwardedIP trusts X-Forwarded-For only from a configured proxy, and takes
// the rightmost hop that is not itself a trusted proxy — the closest address
// a client could not forge. From an UNtrusted peer, the header is ignored.
func TestForwardedIPTrustsOnlyConfiguredProxies(t *testing.T) {
	tp, err := ParseTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatalf("proxies: %v", err)
	}

	// A request through the trusted proxy: two proxy hops appended, the real
	// client is the rightmost non-trusted hop.
	via := httptest.NewRequest(http.MethodGet, "/", nil)
	via.RemoteAddr = "10.0.0.9:5555" // trusted proxy
	via.Header.Set("X-Forwarded-For", "1.2.3.4, 10.0.0.7")
	if got := tp.ForwardedIP(via); got != "1.2.3.4" {
		t.Fatalf("through a trusted proxy, the real client is the rightmost untrusted hop, got %q", got)
	}

	// A request straight from an UNtrusted peer: its header is a lie, ignored.
	direct := httptest.NewRequest(http.MethodGet, "/", nil)
	direct.RemoteAddr = "203.0.113.5:4444"
	direct.Header.Set("X-Forwarded-For", "1.1.1.1")
	if got := tp.ForwardedIP(direct); got != "203.0.113.5" {
		t.Fatalf("from an untrusted peer, the socket is the key, not the forged header, got %q", got)
	}

	// No trusted proxies configured: always the socket, header ignored.
	none, _ := ParseTrustedProxies(nil)
	spoof := httptest.NewRequest(http.MethodGet, "/", nil)
	spoof.RemoteAddr = "10.0.0.9:5555"
	spoof.Header.Set("X-Forwarded-For", "9.9.9.9")
	if got := none.ForwardedIP(spoof); got != "10.0.0.9" {
		t.Fatalf("with no trusted proxies, the header is never believed, got %q", got)
	}
}

// Fair share: with a ceiling, a lone caller may use nearly all of it, and a
// second active caller roughly halves each one's rate.
func TestFairShareSplitsTheCeiling(t *testing.T) {
	l, clk := newTestLimiter(Config{Ceiling: 100, Burst: 10})

	// One caller alone: it can spend its burst, and refills at ~the whole
	// ceiling (100/s) — after 100ms it has ~10 more tokens.
	for i := 0; i < 10; i++ {
		if ok, _ := l.Allow("solo"); !ok {
			t.Fatalf("a lone caller spends its burst of 10, token %d refused", i)
		}
	}
	if ok, _ := l.Allow("solo"); ok {
		t.Fatal("burst spent")
	}
	clk.advance(100 * time.Millisecond) // at 100/s that is 10 tokens
	admitted := 0
	for i := 0; i < 10; i++ {
		if ok, _ := l.Allow("solo"); ok {
			admitted++
		}
	}
	if admitted < 8 {
		t.Fatalf("a lone caller refills at ~the whole ceiling: got %d of ~10 back", admitted)
	}

	// A second caller is now active (2 buckets): each refills at ~ceiling/2 =
	// 50/s. Over 100ms that is ~5 tokens each, not ~10.
	l.Allow("second") // registers the second bucket, spends its burst gradually
	clk.advance(100 * time.Millisecond)
	solo := 0
	for i := 0; i < 10; i++ {
		if ok, _ := l.Allow("solo"); ok {
			solo++
		}
	}
	if solo > 8 {
		t.Fatalf("with two active callers each gets ~half the ceiling; solo got %d of 10 (should be ~5)", solo)
	}
}

// The limiter is safe under concurrent callers (run with -race).
func TestConcurrentAllowIsRaceFree(t *testing.T) {
	l, _ := newTestLimiter(Config{Rate: 1000, Burst: 1000, Shards: 8})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			key := "caller" + strconv.Itoa(n%4)
			for j := 0; j < 2000; j++ {
				l.Allow(key)
			}
		}(i)
	}
	wg.Wait()
}
