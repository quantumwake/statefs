package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A tail's connection is closed by the member when the stream ends: the
// response says Connection: close, so the socket — whose send buffer was
// bounded for this tail — is never reused for another request through a
// keep-alive pool. Observed raw: after the stream's last frame the next
// read answers EOF instead of waiting for a next response.
func TestATailClosesItsConnectionWhenItEnds(t *testing.T) {
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 3)
	srv, _ := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), fastEvents())

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A position past the head on a primary ends the stream at once with `moved`.
	if _, err := io.WriteString(conn, "GET /api/v1/state/ns/events?from=900 HTTP/1.1\r\nHost: member\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	if !resp.Close {
		t.Fatal("the tail's response did not say Connection: close; the bounded socket would go back to the keep-alive pool")
	}
	body, err := io.ReadAll(resp.Body) // ends only when the server closes the connection
	if err != nil {
		t.Fatalf("reading the stream to its end: %v", err)
	}
	if !strings.Contains(string(body), "event: moved") {
		t.Fatalf("stream did not end with moved: %q", body)
	}
}
