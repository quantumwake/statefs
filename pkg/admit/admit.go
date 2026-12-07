// Package admit is per-caller admission control: a token bucket for each
// caller, kept in a bounded LRU, so one caller cannot saturate a member or
// the directory. It answers the same "refuse, never queue" contract the write
// budget already does (the 2026-09-18 OOM rule): over the rate, a caller is
// told 429 with a Retry-After, never queued.
//
// The limiter is the shape of the attack it defends against, so it must not
// itself be a memory leak: the number of buckets is capped (an LRU evicts
// the least-recently-seen caller), and access is O(1). Keys are sharded so
// the hot path does not serialize on one mutex.
package admit

import (
	"hash/maphash"
	"sync/atomic"
	"time"
)

// Limiter admits at most Rate requests per second per key, with a burst of
// Burst. A zero Rate disables it: Allow then always admits, so a deployment
// that sets no rate keeps its current behaviour.
type Limiter struct {
	// rate is the fixed per-key rate in FLAT mode; in FAIR-SHARE mode it is
	// 0 and ceiling is set instead. Exactly one of the two is non-zero.
	rate    float64
	ceiling float64       // FAIR-SHARE total requests/s, split across active keys; 0 = flat
	burst   float64       // bucket capacity
	ttl     time.Duration // a bucket idle this long is evictable early
	shards  []*shard
	active  atomic.Int64 // live buckets across all shards; the divisor in fair share
	now     func() time.Time
}

// Config sets a Limiter's rate, burst and capacity. Set EITHER Ceiling (fair
// share) OR Rate (a flat per-key cap); Ceiling wins if both are set. Both
// zero disables the limiter.
type Config struct {
	// Ceiling is the member/directory's TOTAL requests/s, split max-min-fair
	// across the callers active right now: one caller alone may use all of
	// it, and each new caller splits it (max-min fair). 0 = not
	// fair share.
	Ceiling float64
	// Rate is a FLAT per-caller cap in requests/s — the same for every
	// caller, whatever the others do. Used for the coarse per-IP guard. 0 =
	// not flat.
	Rate    float64
	Burst   float64       // how many may arrive at once; defaults below
	MaxKeys int           // total buckets across all shards; defaults to defaultMaxKeys
	IdleTTL time.Duration // a bucket unused this long is dropped by Sweep; defaults to defaultIdleTTL
	Shards  int           // concurrency shards; defaults to defaultShards
	nowFunc func() time.Time
}

const (
	defaultMaxKeys = 50000
	defaultIdleTTL = 10 * time.Minute
	defaultShards  = 16
)

// New builds a Limiter. A Config with Rate <= 0 yields a disabled limiter
// whose Allow always admits and whose Sweep is a no-op.
func New(cfg Config) *Limiter {
	now := cfg.nowFunc
	if now == nil {
		now = time.Now
	}

	if cfg.Ceiling <= 0 && cfg.Rate <= 0 {
		return &Limiter{now: now}
	}

	// The reference rate for the default burst: the ceiling in fair share
	// (a lone caller's rate), else the flat rate.
	refRate := cfg.Ceiling
	if refRate <= 0 {
		refRate = cfg.Rate
	}

	burst := cfg.Burst
	if burst <= 0 {
		burst = refRate
		if burst < 1 {
			burst = 1
		}
	}

	shardCount := cfg.Shards
	if shardCount <= 0 {
		shardCount = defaultShards
	}

	maxKeys := cfg.MaxKeys
	if maxKeys <= 0 {
		maxKeys = defaultMaxKeys
	}

	ttl := cfg.IdleTTL
	if ttl <= 0 {
		ttl = defaultIdleTTL
	}

	// The per-shard cap floors at 1 so a small MaxKeys still evicts rather
	// than growing.
	perShard := maxKeys / shardCount
	if perShard < 1 {
		perShard = 1
	}

	l := &Limiter{rate: cfg.Rate, ceiling: cfg.Ceiling, burst: burst, ttl: ttl, now: now, shards: make([]*shard, shardCount)}
	for i := range l.shards {
		l.shards[i] = newShard(perShard)
	}

	return l
}

// Enabled reports whether this limiter admits at all.
func (l *Limiter) Enabled() bool { return l != nil && (l.rate > 0 || l.ceiling > 0) }

// Allow charges one request to key and reports whether it is admitted. When
// it is refused, retryAfter is how long until a token frees, rounded up to
// at least one second so a client's Retry-After is never zero. A disabled
// limiter (or a nil one) always admits.
func (l *Limiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	if !l.Enabled() {
		return true, 0
	}

	// In fair share, a caller's rate is the ceiling divided by the callers
	// active right now, so a lone caller gets the whole ceiling and each new
	// caller splits it. In flat mode the rate is fixed.
	rate := l.rate
	if l.ceiling > 0 {
		active := l.active.Load()
		if active < 1 {
			active = 1
		}

		rate = l.ceiling / float64(active)
	}

	ok, retry, delta := l.shardFor(key).allow(key, rate, l.burst, l.now())
	if delta != 0 {
		l.active.Add(int64(delta))
	}

	return ok, retry
}

// Sweep drops buckets idle longer than the configured TTL and returns how
// many it removed. Call it on a timer; it is safe to run concurrently with
// Allow. A disabled limiter sweeps nothing.
func (l *Limiter) Sweep() int {
	if !l.Enabled() {
		return 0
	}

	cutoff := l.now().Add(-l.ttl)
	dropped := 0
	for _, s := range l.shards {
		dropped += s.sweep(cutoff)
	}

	l.active.Add(int64(-dropped))
	return dropped
}

// Len is the total number of live buckets, for tests and telemetry.
func (l *Limiter) Len() int {
	if !l.Enabled() {
		return 0
	}

	n := 0
	for _, s := range l.shards {
		s.mu.Lock()
		n += len(s.buckets)
		s.mu.Unlock()
	}

	return n
}

var hashSeed = maphash.MakeSeed()

func (l *Limiter) shardFor(key string) *shard {
	h := maphash.String(hashSeed, key)
	return l.shards[h%uint64(len(l.shards))]
}
