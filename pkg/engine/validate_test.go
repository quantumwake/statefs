package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// Raw binary must FAIL FAST at the engine ingress — the codec/parquet string
// fallback would otherwise silently mangle it ("%v" decimal rendering).
func TestAppendRejectsRawBinary(t *testing.T) {
	e := openEngine(t, walConfig(t.TempDir()))
	defer e.Close()
	ctx := context.Background()

	// []byte → rejected, nothing written.
	_, err := e.Append(ctx, "ns", []types.Record{{"payload": []byte{0x01, 0x02}}})
	if !errors.Is(err, ErrBinaryUnsupported) {
		t.Fatalf("[]byte: want ErrBinaryUnsupported, got %v", err)
	}

	// NAMED byte-slice types (json.RawMessage) mangle identically → also rejected.
	_, err = e.Append(ctx, "ns", []types.Record{{"payload": json.RawMessage(`{"a":1}`)}})
	if !errors.Is(err, ErrBinaryUnsupported) {
		t.Fatalf("json.RawMessage: want ErrBinaryUnsupported, got %v", err)
	}

	// The replica-apply path enforces the same contract.
	_, err = e.AppendAt(ctx, "ns", []types.Record{{"payload": []byte{0x03}}}, 0)
	if !errors.Is(err, ErrBinaryUnsupported) {
		t.Fatalf("AppendAt []byte: want ErrBinaryUnsupported, got %v", err)
	}

	// Nothing landed: the namespace is still empty.
	if rr, err := e.Read(ctx, "ns", 0, 10); err != nil || len(rr.Records) != 0 {
		t.Fatalf("namespace should be empty after rejections, got %d records (err=%v)", len(rr.Records), err)
	}

	// The v1 contract works: caller-encoded strings pass through intact.
	enc := base64.StdEncoding.EncodeToString([]byte{0x01, 0x02, 0xFF})
	if _, err := e.Append(ctx, "ns", []types.Record{{"payload": enc, "i": int64(0)}}); err != nil {
		t.Fatalf("base64 string append: %v", err)
	}
	rr, err := e.Read(ctx, "ns", 0, 10)
	if err != nil || len(rr.Records) != 1 {
		t.Fatalf("read after string append: %d records, err=%v", len(rr.Records), err)
	}
	if got := rr.Records[0]["payload"]; got != enc {
		t.Fatalf("string payload round-trip: want %q got %q", enc, got)
	}
}
