// Package member is the stream proxy's member-facing Source (RFC-0027
// §6.3.1): the live tail and the paged read a member already serves,
// reached through the Go client unchanged, and signed with the credential
// the manager hands over — a viewer's own grant ticket, never anything of
// the proxy's. A transport stamps each request with that ticket (the same
// SignRequest a client uses) and with X-Statefs-Via, so the member's log
// shows the hop beside the ticket subject; the header grants nothing.
package member

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/proxy/pkg/upstream"
)

// ViaHeader is what every upstream request carries (§6.3.1 condition 1).
const ViaHeader = "X-Statefs-Via"

// DefaultHeaderTimeout is how long a member may take to answer a request's
// status line when Source.HeaderTimeout is 0 (PROXY_UPSTREAM_HEADER_TIMEOUT).
// A member accepts a tail and sends its status line at once, so this only
// ends a member that took the connection and then said nothing; without
// it, a viewer waiting for the upstream to open held its downstream slot
// until the viewer itself gave up.
const DefaultHeaderTimeout = 30 * time.Second

// dialTimeout bounds a TCP connect to a member.
const dialTimeout = 30 * time.Second

// Source reaches members over HTTP. Replica names this proxy replica in
// the via header; PageSize is the rows per backfill request (0 = 1024).
type Source struct {
	Replica  string
	PageSize int64
	// HeaderTimeout bounds the wait for a member's status line on every
	// tail and page (0 = DefaultHeaderTimeout). It applies only when HTTP
	// is nil.
	HeaderTimeout time.Duration
	// HTTP is the transport used under the signing wrapper; nil = one
	// shared transport with a 30 s dial timeout, HeaderTimeout for the
	// status line, and no overall timeout (a tail is long-lived).
	HTTP *http.Client

	once sync.Once
	rt   http.RoundTripper
}

// Tail implements upstream.Source: client.Events under the viewer's
// ticket. The member's status line is watched by the transport: 200 is
// opened; anything else is a *upstream.RefusedError with the member's own
// code. A `moved` end is an *upstream.MovedError with the head the member
// named; expired and EOF are a clean end.
func (s *Source) Tail(ctx context.Context, memberURL, namespace string, from int64, cred upstream.Credential, opened func(), fn func(int64, []types.Record) error) (int64, error) {
	tr := &signing{raw: cred.Raw, via: s.via(), next: s.transport(), opened: opened}
	c := &client.Client{HTTP: &http.Client{Transport: tr}}
	var moved *upstream.MovedError
	at, err := c.Events(ctx, memberURL, namespace, client.EventsOptions{From: from, OnEnd: func(event string, data []byte) {
		if event != "moved" {
			return
		}
		var where struct {
			Head *int64 `json:"head"`
		}
		_ = json.Unmarshal(data, &where)
		moved = &upstream.MovedError{Head: where.Head}
	}}, fn)
	if r := tr.refusal(); r != nil {
		return at, r
	}
	if err == nil && moved != nil {
		return at, moved
	}
	return at, err
}

// Page implements upstream.Source: client.Scan of [from, end) under the
// late joiner's own ticket, with the End pinned so the client never asks
// the member for its head.
func (s *Source) Page(ctx context.Context, memberURL, namespace string, from, end int64, cred upstream.Credential, fn func(int64, []types.Record) error) error {
	tr := &signing{raw: cred.Raw, via: s.via(), next: s.transport()}
	c := &client.Client{HTTP: &http.Client{Transport: tr}}
	page := s.PageSize
	if page <= 0 {
		page = 1024
	}
	_, err := c.Scan(ctx, memberURL, namespace, client.ScanOptions{Start: from, End: end, Page: page}, fn)
	var moved *upstream.MovedError
	if errors.As(tr.refusal(), &moved) {
		return moved
	}
	return err
}

func (s *Source) via() string { return "stream-proxy/" + s.Replica }

// transport answers the round tripper under the signing wrapper: the
// caller's own when HTTP is set, else one transport built once, so every
// tail and page shares its connection pool.
func (s *Source) transport() http.RoundTripper {
	if s.HTTP != nil {
		if s.HTTP.Transport == nil {
			return http.DefaultTransport
		}
		return s.HTTP.Transport
	}
	s.once.Do(func() {
		timeout := s.HeaderTimeout
		if timeout <= 0 {
			timeout = DefaultHeaderTimeout
		}
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
		t.ResponseHeaderTimeout = timeout
		s.rt = t
	})
	return s.rt
}

// signing stamps a request with the viewer's ticket (ticket, timestamp,
// nonce and the MAC over method+path+body) and the via header, and reads
// the member's status line: 200 is opened, a refusal is kept for Tail to
// answer with. A read is refused in the client's own words, except for a
// namespace that moved.
type signing struct {
	raw    string
	via    string
	next   http.RoundTripper
	opened func()
	ref    *upstream.RefusedError
}

func (s *signing) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if err := ticket.SignRequest(r, s.raw, nil, time.Now()); err != nil {
		return nil, err
	}
	r.Header.Set(ViaHeader, s.via)
	resp, err := s.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		if s.opened != nil {
			s.opened()
		}
	case s.opened != nil || resp.StatusCode == http.StatusMisdirectedRequest: // refused: keep the member's code for the caller
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		var refusal struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(body, &refusal)
		s.ref = &upstream.RefusedError{Status: resp.StatusCode, Code: refusal.Code}
		return nil, fmt.Errorf("member answered HTTP %d: %s", resp.StatusCode, refusal.Code)
	}
	return resp, nil
}

// refusal is why the member refused, nil when it did not. A namespace that
// moved to another node group (RFC-0036) is a *upstream.MovedError, so the
// resolver forgets this member, as after a "moved" event.
func (s *signing) refusal() error {
	if s.ref == nil {
		return nil
	}
	if s.ref.Status == http.StatusMisdirectedRequest && s.ref.Code == ticket.CodeWrongGroup {
		return &upstream.MovedError{WrongGroup: true}
	}
	return s.ref
}

var _ upstream.Source = (*Source)(nil)
