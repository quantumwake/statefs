package api

import (
	"sync"
	"time"
)

// Event is one recent cluster/node occurrence worth surfacing to operators —
// primarily errors (upstream failures, fail-closed routing, registration
// problems). It is the "error log" the console shows, from the cluster's vantage.
type Event struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"` // error | warn | info
	Node    string    `json:"node,omitempty"`
	Kind    string    `json:"kind"`
	Message string    `json:"message"`
}

// Events is a bounded ring of recent events (newest returned first).
type Events struct {
	mu   sync.Mutex
	ring []Event
	idx  int
	fill int
}

// eventsCapacity is the default ring size and the clamp bound for ?limit.
const eventsCapacity = 500

func NewEvents(capacity int) *Events {
	if capacity <= 0 {
		capacity = eventsCapacity
	}
	return &Events{ring: make([]Event, capacity)}
}

func (e *Events) add(level, node, kind, msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ring[e.idx] = Event{Time: time.Now().UTC(), Level: level, Node: node, Kind: kind, Message: msg}
	e.idx = (e.idx + 1) % len(e.ring)
	if e.fill < len(e.ring) {
		e.fill++
	}
}

// snapshot returns up to limit recent events (newest first), optionally filtered
// to a node. nodeFilter "" = all; "cluster" = only cluster-level (no node).
func (e *Events) snapshot(nodeFilter string, limit int) []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	if limit <= 0 || limit > e.fill {
		limit = e.fill
	}
	out := make([]Event, 0, limit)
	// Walk backwards from the most recent.
	for i := 0; i < e.fill && len(out) < limit; i++ {
		pos := (e.idx - 1 - i + len(e.ring)) % len(e.ring)
		ev := e.ring[pos]
		switch nodeFilter {
		case "":
			// all
		case "cluster":
			if ev.Node != "" {
				continue
			}
		default:
			if ev.Node != nodeFilter {
				continue
			}
		}
		out = append(out, ev)
	}
	return out
}
