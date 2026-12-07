package main

import "testing"

// TestCompare runs the full statefs-vs-FrostDB benchmark suite and logs the
// results table via t.Logf. Run with:
//
//	go test -run TestCompare -v -timeout 30m
//
// It is the same code path as `main()`; exposed as a test so it executes under
// the standard `go test` harness.
func TestCompare(t *testing.T) {
	if err := runAll(t.Logf); err != nil {
		t.Fatal(err)
	}
}
