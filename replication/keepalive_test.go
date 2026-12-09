package replication

import (
	"testing"
	"time"
)

// TestKeepaliveIsWiredAndConsistent pins the SHAPE of the feed's liveness
// probe (STAB-REP-5's second line of defence), because nothing else does:
// with keepalive deleted from DialOptions every behavioural test still
// passes. So: the option sets carry it, and the server's enforcement floor
// sits at or below the client's cadence — a client pinging under the
// server's MinTime is GOAWAY'd (too_many_pings), which would turn the
// probe into an outage of its own.
func TestKeepaliveIsWiredAndConsistent(t *testing.T) {
	c := KeepaliveClientParams()
	if c.Time <= 0 || c.Timeout <= 0 || !c.PermitWithoutStream {
		t.Fatalf("client keepalive must probe (Time, Timeout > 0) even with no stream open: %+v", c)
	}

	s := KeepaliveServerParams()
	if s.Time <= 0 || s.Timeout <= 0 {
		t.Fatalf("server keepalive must probe: %+v", s)
	}

	e := KeepaliveEnforcement()
	if e.MinTime > c.Time {
		t.Fatalf("server enforcement MinTime %v is above the client's Time %v: the client would be GOAWAY'd for pinging too often", e.MinTime, c.Time)
	}
	if !e.PermitWithoutStream {
		t.Fatal("the server must permit pings with no stream open, or an idle follower's probe is a violation")
	}

	// The option sets carry the probe: message limits alone are two options
	// on each side; keepalive adds one dial option and two server options.
	if got := len(DialOptions()); got != 2 {
		t.Fatalf("DialOptions has %d options, want 2 (message limits + keepalive); the probe has been dropped", got)
	}
	if got := len(GRPCServerOptions()); got != 4 {
		t.Fatalf("GRPCServerOptions has %d options, want 4 (two limits + enforcement + keepalive); the probe has been dropped", got)
	}

	// And the cadence detects a dead host well inside a failover's clock.
	if c.Time+c.Timeout > 30*time.Second {
		t.Fatalf("dead-host detection takes %v; it must sit well inside the directory's instance TTLs", c.Time+c.Timeout)
	}
}
