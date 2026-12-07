package stats

import (
	"net/http"
	"strconv"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
)

// Handler serves the HTTP face of a collector:
//
//	GET /stats                          → one JSON snapshot
//	GET /stats?watch=1&interval_ms=500  → ndjson stream, one snapshot per line
//
// Mount it wherever the component serves HTTP:
//
//	mux.Handle("/stats", stats.Handler(collector))
//	mux.Handle("/metrics", stats.Handler(collector)) // alias, same payload
func Handler(c *Collector) http.Handler {
	// JSON encoding of the SAME proto snapshot the gRPC face serves — one
	// schema, two transports.
	marshal := protojson.MarshalOptions{EmitUnpopulated: true}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// One-shot: sample, encode, done.
		if r.URL.Query().Get("watch") == "" {
			w.Header().Set("Content-Type", "application/json")

			body, err := marshal.Marshal(c.Snapshot(r.Context()))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}

			w.Write(append(body, '\n'))
			return
		}

		// Watch mode: ndjson stream, one snapshot per interval, until the
		// client disconnects. Needs a flusher to actually stream.
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}

		// Default 1s; floor at 50ms so a bad client cannot spin the sampler.
		interval := time.Second
		if ms, err := strconv.Atoi(r.URL.Query().Get("interval_ms")); err == nil && ms >= 50 {
			interval = time.Duration(ms) * time.Millisecond
		}

		w.Header().Set("Content-Type", "application/x-ndjson")
		tick := time.NewTicker(interval)
		defer tick.Stop()

		for {
			// Sample, encode, ship one line.
			body, err := marshal.Marshal(c.Snapshot(r.Context()))
			if err != nil {
				return
			}

			if _, err := w.Write(append(body, '\n')); err != nil {
				return
			}

			flusher.Flush()

			// Wait out the interval (or the client disconnect).
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
			}
		}
	})
}
