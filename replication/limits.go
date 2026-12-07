package replication

import (
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
)

// MaxMessageBytes bounds every ReplicaFeed gRPC message, send and receive, on
// BOTH ends of the wire (leader and follower). gRPC's own default is 4 MiB,
// far below a 4096-row catch-up batch, which is what SR-7 hit: the leader
// built an ~18.7 MB AppendBatch and the follower's receive limit rejected it
// with ResourceExhausted on every attempt, forever.
//
// Why 16 MiB, and what it does and does not cover:
//
//   - The member's HTTP append handler caps a request BODY at 8 MiB
//     (node/cmd/statefs-member/main.go:368), so one row admitted through a
//     member is at most ~8 MiB of JSON.
//   - A row travels here in the WAL's TLV encoding, not as JSON, and TLV is
//     not always smaller. Strings and vectors shrink or stay flat (no quoting,
//     no escaping, floats as raw bytes), but a scalar field costs 4 bytes of
//     key length + 1 tag + 8 bytes of value against JSON's quotes-colon-comma.
//     Measured: a record of 200k small float fields encodes at 1.70x its JSON;
//     the arithmetic worst case, short keys chosen to maximise field count
//     within 8 MiB of JSON, is about 1.89x — ~15.9 MiB. It fits under 16 MiB,
//     but the margin is thin, not "comfortable".
//   - A row past this bound is not a crash: shipRecords refuses it with
//     ResourceExhausted and the stream ends (refuse, never queue).
//   - The ENGINE imposes no per-row limit at all. A library embedding
//     pkg/engine directly, or a future member with a larger body cap, can
//     create rows no feed can ship. That is a deliberate boundary: the engine
//     is a storage library and does not know about gRPC. The feed's contract
//     is that such a row stops replication loudly at a named position rather
//     than wedging or killing either end.
//
// The bound is kept at 16 MiB rather than raised further because the feed
// port is not authenticated (see SECURITY.md), so every byte of receive
// limit is receive-buffer an unauthenticated peer can make the process
// allocate.
//
// ServerOptions.MaxBatchBytes keeps ordinary batches far under this bound by
// construction; MaxMessageBytes is the backstop for a single outsized row,
// and the ceiling every dial/serve site must configure so a message that DOES
// approach it is handled by this package's own logic rather than by gRPC's
// default.
const MaxMessageBytes = 16 << 20

// Wire-framing allowances. MaxBatchBytes and MaxMessageBytes are budgets for
// what gRPC will actually measure — the SERIALIZED message — but the leader
// only knows the row payloads it is about to put in one. These two constants
// are the (deliberately generous) difference, so a message built right up to
// a budget cannot cross it once proto framing is added. Without them a row of
// exactly MaxMessageBytes would pass the "can this ship?" check and then be
// rejected on the wire by framing alone — the SR-7 loop, reintroduced at the
// boundary.
const (
	// perRecordWireOverhead covers one `repeated bytes records` element's
	// field tag plus its length varint (5 bytes at the 16 MiB scale).
	perRecordWireOverhead = 8

	// messageWireOverhead covers the FeedEntry/AppendBatch wrapper: term,
	// floor, the oneof tag, and the namespace string.
	messageWireOverhead = 1 << 10
)

// DialOptions are the gRPC dial options every ReplicaFeed CLIENT connection
// must be created with, so the connection can send and receive a message up
// to MaxMessageBytes. Centralized here so no dial site can forget them — every
// site that dials a feed endpoint (the follower's subscribe loop, block
// bootstrap, the drain-to-candidate check, the query service's feed source)
// appends these to its grpc.NewClient call.
func DialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(MaxMessageBytes),
			grpc.MaxCallSendMsgSize(MaxMessageBytes),
		),
		// Keepalive is what tells a client its peer's HOST is gone, not just
		// its process: a member that vanishes without a RST (a node that
		// dies, a partition) otherwise leaves every blocked Recv waiting on
		// the kernel TCP timeout, ~15 minutes, which stalled a failover
		// (STAB-REP-5). A ping every KeepaliveTime with no reply within
		// KeepaliveTimeout fails the connection, so blocked streams return.
		grpc.WithKeepaliveParams(KeepaliveClientParams()),
	}
}

// KeepaliveClientParams is the client half of the feed's liveness probe
// (see DialOptions). Exported so a test can pin its values: the probe is
// the second line of defence against a blackholed peer, and nothing else
// fails when it is deleted.
func KeepaliveClientParams() keepalive.ClientParameters {
	return keepalive.ClientParameters{
		Time:                KeepaliveTime,
		Timeout:             KeepaliveTimeout,
		PermitWithoutStream: true,
	}
}

// KeepaliveServerParams and KeepaliveEnforcement are the server half. The
// enforcement floor MUST stay at or below the client's KeepaliveTime: a
// client that pings more often than the server's MinTime is answered with
// GOAWAY (too_many_pings) and disconnected — the probe would then cause
// the very outages it is there to detect.
func KeepaliveServerParams() keepalive.ServerParameters {
	return keepalive.ServerParameters{Time: KeepaliveTime, Timeout: KeepaliveTimeout}
}

func KeepaliveEnforcement() keepalive.EnforcementPolicy {
	return keepalive.EnforcementPolicy{MinTime: KeepaliveMinTime, PermitWithoutStream: true}
}

// KeepaliveTime and KeepaliveTimeout are the feed's liveness probe on both
// sides: a ping after KeepaliveTime of silence, the connection failed after
// KeepaliveTimeout with no reply. 10s + 5s keeps a dead-host detection well
// inside the directory's instance TTLs, and the server's enforcement floor
// (KeepaliveMinTime) is below the client's Time so a client is never
// GOAWAY'd for pinging too often.
const (
	KeepaliveTime    = 10 * time.Second
	KeepaliveTimeout = 5 * time.Second
	KeepaliveMinTime = 5 * time.Second
)

// GRPCServerOptions are the gRPC server options the ReplicaFeed server's
// grpc.Server must be constructed with, matching DialOptions on the client
// side, so the server can receive and send a message up to MaxMessageBytes.
func GRPCServerOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.MaxRecvMsgSize(MaxMessageBytes),
		grpc.MaxSendMsgSize(MaxMessageBytes),
		// The server side of the same liveness probe (see DialOptions): it
		// pings its clients too, so a leader whose follower's host vanished
		// drops that stream instead of holding its mark board open on a
		// ghost, and it permits the client's ping cadence.
		grpc.KeepaliveEnforcementPolicy(KeepaliveEnforcement()),
		grpc.KeepaliveParams(KeepaliveServerParams()),
	}
}
