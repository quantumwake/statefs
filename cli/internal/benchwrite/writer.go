package benchwrite

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/types"
)

// ClientWriter writes through the client SDK's Appender, so a run takes
// the path every real writer takes: routing, grant tickets, leadership
// moves (307) and the 503 re-resolve. The Appender retries only what it
// always retries (a leadership move, a bounded few times, with a backoff).
// A refusal (429, or a 503 that names a budget) comes back at once and
// is counted, never retried by this tool.
type ClientWriter struct {
	async *client.Appender // nil when no batch is async (SyncPct 100)
	sync  *client.Appender // nil when no batch is sync (SyncPct 0)
}

// NewClientWriter opens the write sessions one worker needs. The client
// must be Instrument-ed, or every batch is classed by its error text only.
func NewClientWriter(ctx context.Context, c *client.Client, namespace string, syncPct int) (*ClientWriter, error) {
	w := &ClientWriter{}
	if syncPct < 100 {
		a, err := c.Appender(ctx, namespace)
		if err != nil {
			return nil, err
		}

		w.async = a
	}

	if syncPct > 0 {
		a, err := c.Appender(ctx, namespace, client.WithSync())
		if err != nil {
			return nil, err
		}

		w.sync = a
	}

	return w, nil
}

// Write sends one batch and classes its answer.
func (w *ClientWriter) Write(ctx context.Context, rows []types.Record, sync bool) Outcome {
	app := w.async
	if sync {
		app = w.sync
	}

	tr := &trace{}
	_, err := app.Append(withTrace(ctx, tr), rows)
	return classify(tr, err)
}

// Instrument wraps c's transport so each append's HTTP answers are seen
// (the Appender follows 307s and retries a leadership 503 itself, so its
// error alone cannot say how many there were). It also sizes the idle
// connection pool for conns concurrent batches: Go's default keeps two
// per host, and a run with more workers would open and close a
// connection per batch.
func Instrument(c *client.Client, conns int) {
	next := c.HTTP.Transport
	switch t := next.(type) {
	case nil:
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConnsPerHost = conns + 4
		next = tr
	case *http.Transport:
		t.MaxIdleConnsPerHost = max(t.MaxIdleConnsPerHost, conns+4)
	}

	c.HTTP.Transport = tracing{next: next}
}

// trace is one batch's view of its HTTP attempts. Only one goroutine
// writes it: a batch's attempts run one after another.
type trace struct {
	statuses  []int // every answer to a state write, in order
	lastFail  bool  // the final attempt got no answer
	bytes     int64 // body size of the last attempt
	redirects int
}

type traceKey struct{}

type haltKey struct{}

// withHalt marks ctx with the run's stop signal: once it is closed, the
// tracing transport sends no further attempt of a batch that already had
// one (the SDK re-sends on a leadership 503 or a 307). The attempt in
// flight still finishes.
func withHalt(ctx context.Context, halt <-chan struct{}) context.Context {
	return context.WithValue(ctx, haltKey{}, halt)
}

// errHalted is the answer to a re-send after the run stopped.
var errHalted = errors.New("bench stopped: batch not re-sent")

func halted(ctx context.Context) bool {
	h, _ := ctx.Value(haltKey{}).(<-chan struct{})
	if h == nil {
		return false
	}

	select {
	case <-h:
		return true
	default:
		return false
	}
}

func withTrace(ctx context.Context, tr *trace) context.Context {
	return context.WithValue(ctx, traceKey{}, tr)
}

// tracing records state-write answers into the request's trace. Calls to
// the directory (route, ticket) are passed through unrecorded.
type tracing struct{ next http.RoundTripper }

func (t tracing) RoundTrip(req *http.Request) (*http.Response, error) {
	tr, _ := req.Context().Value(traceKey{}).(*trace)
	if tr == nil || req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v1/state/") {
		return t.next.RoundTrip(req)
	}

	if len(tr.statuses) > 0 && halted(req.Context()) {
		tr.lastFail = true
		return nil, errHalted
	}

	tr.bytes = req.ContentLength
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		tr.lastFail = true
		return resp, err
	}

	tr.lastFail = false
	tr.statuses = append(tr.statuses, resp.StatusCode)
	if resp.StatusCode == http.StatusTemporaryRedirect {
		tr.redirects++
	}

	return resp, nil
}

// last answers the final attempt's status, or 0 when it got no answer.
func (tr *trace) last() int {
	if tr.lastFail || len(tr.statuses) == 0 {
		return 0
	}

	return tr.statuses[len(tr.statuses)-1]
}

// classify turns a batch's trace and the Appender's error into an Outcome.
func classify(tr *trace, err error) Outcome {
	o := Outcome{Status: tr.last(), Redirects: tr.redirects, Err: err}
	switch {
	case err == nil || o.Status == http.StatusOK:
		// A 200 wrote the rows, even when its body then failed to read.
		o.Class, o.Bytes = ClassOK, tr.bytes
	case errors.Is(err, client.ErrDurabilityNotConfirmed) || o.Status == http.StatusAccepted:
		o.Class, o.Bytes = ClassUnconfirmed, tr.bytes
	case errors.Is(err, errHalted):
		o.Class = classOfStatus(tr.statuses[len(tr.statuses)-1])
	case isTimeout(err):
		o.Class = ClassTimeout
	default:
		o.Class = classOfStatus(o.Status)
	}

	return o
}

// classOfStatus classes a failed batch by its final HTTP status.
func classOfStatus(status int) Class {
	switch {
	case status == http.StatusRequestEntityTooLarge:
		return ClassTooLarge
	case status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable:
		return ClassRefused
	case status >= 500:
		return ClassServer
	case status >= 400:
		return ClassClient
	}

	return ClassOther
}

// isTimeout reports an answer that did not come in time: the client's own
// timeout, a deadline, or a network timeout.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
