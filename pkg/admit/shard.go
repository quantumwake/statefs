package admit

import (
	"container/list"
	"math"
	"sync"
	"time"
)

// shard is one stripe of the limiter: an LRU of token buckets under its own
// mutex, so callers hashing to different shards do not contend. The LRU is
// what bounds memory — the buckets a flood creates evict the buckets of
// callers that have gone quiet, in O(1), so the defence cannot itself grow
// without limit.
type shard struct {
	mu      sync.Mutex
	max     int
	order   *list.List               // MRU at the front, LRU at the back
	buckets map[string]*list.Element // key -> its element; element.Value is *entry
}

type entry struct {
	key    string
	tokens float64
	last   time.Time
}

func newShard(max int) *shard {
	return &shard{max: max, order: list.New(), buckets: make(map[string]*list.Element, max)}
}

// allow charges one token to key's bucket, refilling it lazily for the time
// since its last use, and reports whether a token was available.
// allow charges one token to key's bucket and returns whether it was
// admitted, a Retry-After when not, and the net change in live-bucket count
// (a new key is +1, and each eviction it triggers is -1) so the Limiter can
// track how many callers are active — the divisor in fair share.
func (s *shard) allow(key string, rate, burst float64, now time.Time) (bool, time.Duration, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	el, found := s.buckets[key]
	if found {
		s.order.MoveToFront(el)
		e := el.Value.(*entry)
		refill(e, rate, burst, now)
		ok, retry := e.take(rate, now)
		return ok, retry, 0
	}

	// A new caller starts with a full bucket, then spends one token.
	e := &entry{key: key, tokens: burst, last: now}
	s.buckets[key] = s.order.PushFront(e)
	delta := 1 - s.evictLocked()
	ok, retry := e.take(rate, now)
	return ok, retry, delta
}

// refill adds the tokens accrued since e.last, capped at burst.
func refill(e *entry, rate, burst float64, now time.Time) {
	elapsed := now.Sub(e.last).Seconds()
	if elapsed <= 0 {
		return // clock did not advance (or went backwards): add nothing
	}

	e.tokens = math.Min(burst, e.tokens+elapsed*rate)
	e.last = now
}

// take spends one token if one is available. When it is not, it answers the
// time until the next whole token, rounded up to at least a second so a
// Retry-After header is never zero.
func (e *entry) take(rate float64, now time.Time) (bool, time.Duration) {
	e.last = now
	if e.tokens >= 1 {
		e.tokens--
		return true, 0
	}

	need := 1 - e.tokens
	wait := time.Duration(need / rate * float64(time.Second))
	if wait < time.Second {
		wait = time.Second
	}

	return false, wait
}

// evictLocked drops least-recently-used buckets while over capacity and
// returns how many it removed.
func (s *shard) evictLocked() int {
	dropped := 0
	for len(s.buckets) > s.max {
		back := s.order.Back()
		if back == nil {
			return dropped
		}

		s.order.Remove(back)
		delete(s.buckets, back.Value.(*entry).key)
		dropped++
	}

	return dropped
}

// sweep removes buckets whose last use is at or before cutoff. Because the
// list is in use order, it walks from the back and stops at the first bucket
// newer than the cutoff.
func (s *shard) sweep(cutoff time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	dropped := 0
	for {
		back := s.order.Back()
		if back == nil {
			return dropped
		}

		e := back.Value.(*entry)
		if e.last.After(cutoff) {
			return dropped
		}

		s.order.Remove(back)
		delete(s.buckets, e.key)
		dropped++
	}
}
