package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/engine"
)

// The tail's slow-reader rule (I-5) is "closed at the write deadline, never
// buffered for" — and the write deadline can only trip once the KERNEL's
// send buffer is full. Linux autotunes that buffer to several MiB, so a
// test that never reads its body and expects the write to block within
// seconds passes on macOS (small loopback buffers) and fails on Linux: the
// frames simply sit in the kernel. These helpers pin the buffers small on
// both ends of the test connection so the block is deterministic on every
// OS. What is being tested is the member's behaviour once the buffer is
// full; what the buffer's size is belongs to the kernel and the RFC says so.
const testSocketBuffer = 8 << 10

func setBuffer(opt int) func(string, string, syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, opt, testSocketBuffer)
		})
		if err != nil {
			return err
		}
		return serr
	}
}

// smallBufferServer serves mux on a listener whose accepted connections
// carry a small SO_SNDBUF (accepted sockets inherit the listener's options).
func smallBufferServer(t *testing.T, mux http.Handler) *httptest.Server {
	t.Helper()
	lc := net.ListenConfig{Control: setBuffer(syscall.SO_SNDBUF)}
	l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ConnContext = TailConnContext
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// smallBufferClient dials with a small SO_RCVBUF, so a body that is never
// read fills up after a few KiB rather than a few MiB.
func smallBufferClient() *http.Client {
	d := &net.Dialer{Control: setBuffer(syscall.SO_RCVBUF)}
	return &http.Client{Transport: &http.Transport{DialContext: d.DialContext}, Timeout: 60 * time.Second}
}

// eventsServerSmallBuffers is eventsServer on small socket buffers, for the
// oracles whose premise is a write that blocks.
func eventsServerSmallBuffers(t *testing.T, eng *engine.Engine, gate ticketGate, ev eventsCaps) (*httptest.Server, *streamSlots, *http.Client) {
	t.Helper()
	mux := http.NewServeMux()
	caps := defaultTestCaps()
	registerStateRoutes(mux, newCapsTestMember(t, eng), eng, gate, caps, &node.ReadMeter{})
	slots := registerEventsRoute(mux, eng, gate, caps, ev, &node.ReadMeter{}, func() bool { return true })
	return smallBufferServer(t, mux), slots, smallBufferClient()
}
