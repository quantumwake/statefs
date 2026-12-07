package node

import (
	"sync"
	"testing"
)

// TestReadMeter_NilIsSafe proves Config.Reads' own zero value (a member not
// counting reads at all) never crashes a caller that always calls Record.
func TestReadMeter_NilIsSafe(t *testing.T) {
	var m *ReadMeter
	m.Record(5)
	m.Record(0)

	requests, rows := m.Totals()
	if requests != 0 || rows != 0 {
		t.Fatalf("nil ReadMeter: got (%d, %d), want (0, 0)", requests, rows)
	}
}

// TestReadMeter_RecordsRequestsAndRows pins the counting contract: one
// Record call is one request, whatever rows it carries, including zero (the
// limit=0 head probe's own shape).
func TestReadMeter_RecordsRequestsAndRows(t *testing.T) {
	m := &ReadMeter{}
	m.Record(3)
	m.Record(0)
	m.Record(7)

	requests, rows := m.Totals()
	if requests != 3 {
		t.Fatalf("requests = %d, want 3", requests)
	}
	if rows != 10 {
		t.Fatalf("rows = %d, want 10", rows)
	}
}

// TestReadMeter_ConcurrentRecordIsRaceFree proves the counters are safe
// under concurrent HTTP handlers — run with -race, as required.
func TestReadMeter_ConcurrentRecordIsRaceFree(t *testing.T) {
	m := &ReadMeter{}
	const goroutines, perGoroutine = 50, 200

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				m.Record(2)
			}
		}()
	}
	wg.Wait()

	requests, rows := m.Totals()
	wantRequests := int64(goroutines * perGoroutine)
	wantRows := wantRequests * 2
	if requests != wantRequests {
		t.Fatalf("requests = %d, want %d", requests, wantRequests)
	}
	if rows != wantRows {
		t.Fatalf("rows = %d, want %d", rows, wantRows)
	}
}
