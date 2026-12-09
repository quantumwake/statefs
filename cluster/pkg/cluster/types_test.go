package cluster

import (
	"encoding/json"
	"testing"
)

// TestHeartbeat_DecodesOldWireShapeReadTotalsAsZero pins the read totals'
// compatibility rule: an old member's heartbeat, encoded before
// ReadRequestsTotal/ReadRowsTotal existed, carries neither field on the
// wire (they are omitempty and additive) — decoding it must answer 0 for
// both, never fail, and must not disturb any other field.
func TestHeartbeat_DecodesOldWireShapeReadTotalsAsZero(t *testing.T) {
	oldWire := []byte(`{"written_total":42,"seq":7}`)

	var hb Heartbeat
	if err := json.Unmarshal(oldWire, &hb); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if hb.ReadRequestsTotal != 0 || hb.ReadRowsTotal != 0 {
		t.Fatalf("read totals = (%d, %d), want (0, 0) for an old wire shape",
			hb.ReadRequestsTotal, hb.ReadRowsTotal)
	}
	if hb.WrittenTotal != 42 || hb.Seq != 7 {
		t.Fatalf("other fields disturbed: written_total=%d seq=%d", hb.WrittenTotal, hb.Seq)
	}
}

// TestHeartbeat_ReadTotalsRoundTrip pins the other half: a heartbeat that
// DOES carry read totals round-trips them exactly, and omits them from the
// wire when both are zero (omitempty — indistinguishable, on purpose, from
// "not counting reads at all", same as UpdatesPending).
func TestHeartbeat_ReadTotalsRoundTrip(t *testing.T) {
	hb := Heartbeat{WrittenTotal: 10, ReadRequestsTotal: 3, ReadRowsTotal: 12}

	encoded, err := json.Marshal(hb)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	var decoded Heartbeat
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if decoded.ReadRequestsTotal != 3 || decoded.ReadRowsTotal != 12 {
		t.Fatalf("round trip = (%d, %d), want (3, 12)", decoded.ReadRequestsTotal, decoded.ReadRowsTotal)
	}

	zero := Heartbeat{WrittenTotal: 10}
	encodedZero, err := json.Marshal(zero)
	if err != nil {
		t.Fatalf("encode zero: %v", err)
	}

	var raw map[string]any
	if err := json.Unmarshal(encodedZero, &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}

	if _, present := raw["read_requests_total"]; present {
		t.Fatalf("read_requests_total present at zero, want omitted: %s", encodedZero)
	}
	if _, present := raw["read_rows_total"]; present {
		t.Fatalf("read_rows_total present at zero, want omitted: %s", encodedZero)
	}
}

// TestInstance_DecodesOldWireShapeReadTotalsAsZero is Heartbeat's own test
// for Instance — the directory's stored/served shape, same compatibility
// rule.
func TestInstance_DecodesOldWireShapeReadTotalsAsZero(t *testing.T) {
	oldWire := []byte(`{"instance_id":"i-1","written_total":42}`)

	var in Instance
	if err := json.Unmarshal(oldWire, &in); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if in.ReadRequestsTotal != 0 || in.ReadRowsTotal != 0 {
		t.Fatalf("read totals = (%d, %d), want (0, 0) for an old wire shape",
			in.ReadRequestsTotal, in.ReadRowsTotal)
	}
}
