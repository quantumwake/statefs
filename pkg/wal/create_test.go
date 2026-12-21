package wal

// create_test.go pins what a crash inside Create can leave, and what recovery
// may remove.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/pkg/internal/killpoint"
)

// TestCreateNamesOnlyACompleteFile: at each step of Create a crash leaves
// either no file at path, or one that replays.
func TestCreateNamesOnlyACompleteFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	var steps []string
	killpoint.Hook = func(step string) {
		steps = append(steps, step)
		_, err := os.Stat(path)
		if step != killpoint.WALPublished {
			if !os.IsNotExist(err) {
				t.Errorf("at %s the file has its name already (err=%v)", step, err)
			}
			return
		}
		if _, err := Replay(path); err != nil {
			t.Errorf("at %s the file does not replay: %v", step, err)
		}
	}
	defer func() { killpoint.Hook = nil }()

	w, err := Create(path, "ns", 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if len(steps) != 3 {
		t.Fatalf("steps = %v, want three", steps)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("Create left %d files, want one", len(entries))
	}
	if _, err := w.Append(makeRec(0, 3)); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	res, err := Replay(path)
	if err != nil || len(res.Records) != 3 || res.Header.CreatedAtUnixNano != 7 {
		t.Fatalf("replay = %+v, %v", res, err)
	}
}

// TestCreateOverAStagedFile: what a crash left under the staging name does not
// stand in the way, and none of its bytes come back.
func TestCreateOverAStagedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	if err := os.WriteFile(path+StagingSuffix, bytes.Repeat([]byte("x"), 500), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if info, err := os.Stat(path); err != nil || info.Size() != HeaderSize("ns") {
		t.Fatalf("stat = %v, %v, want only a header", info, err)
	}
}

// TestCreateRefusals: a file in the way keeps its bytes and is reported as
// such, and a failure leaves nothing behind.
func TestCreateRefusals(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "0.wal")
	if err := os.WriteFile(path, []byte("rows"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(path, "ns", 0, 0); !errors.Is(err, os.ErrExist) {
		t.Fatalf("err = %v, want ErrExist", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "rows" {
		t.Fatalf("the file in the way now holds %q", b)
	}

	if _, err := Create(filepath.Join(dir, "missing", "0.wal"), "ns", 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want ErrNotExist", err)
	}

	// The rename fails: a directory took the name after the check.
	taken := filepath.Join(dir, "1.wal")
	killpoint.Hook = func(step string) {
		if step == killpoint.WALHeader {
			_ = os.MkdirAll(filepath.Join(taken, "x"), 0o755)
		}
	}
	defer func() { killpoint.Hook = nil }()
	if _, err := Create(taken, "ns", 0, 0); err == nil {
		t.Fatal("Create over a directory worked")
	}
	if _, err := os.Stat(taken + StagingSuffix); !os.IsNotExist(err) {
		t.Fatalf("a failed Create left its staging file (err=%v)", err)
	}
}

func TestHoldsNoRow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "0.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(makeRec(0, 2)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	header := int(HeaderSize("ns"))
	with := func(from int, b ...byte) []byte {
		out := bytes.Clone(full)
		copy(out[from:], b)
		return out
	}

	cases := []struct {
		name  string
		bytes []byte
		want  bool
	}{
		{"no bytes", nil, true},
		{"part of the magic", full[:3], true},
		{"a header cut in its fields", full[:20], true},
		{"a header cut in the namespace", full[:header-1], true},
		{"a header of zeros", make([]byte, header-1), true},
		{"a header only", full[:header], true},
		{"a cut frame", full[:header+7], true},
		{"a cut first record", full[:header+12], true},
		{"zeros after the header", append(bytes.Clone(full[:header]), make([]byte, 4096)...), true},

		{"short, and not a header", []byte("not a wal"), false},
		{"all zeros, longer than a header", make([]byte, 4096), false},
		{"a damaged magic with rows behind", with(0, 'X'), false},
		{"another version", with(magicLen, 9), false},
		{"another namespace", with(header-2, 'z', 'z'), false},
		{"a damaged first record with a row behind", with(header+9, 0xFF), false},
		{"a length no writer makes", with(header, 0xFF, 0xFF, 0xFF, 0xFF), false},
		{"rows", full, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, tc.bytes, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := HoldsNoRow(path, "ns")
			if err != nil || got != tc.want {
				t.Fatalf("HoldsNoRow = %v, %v, want %v", got, err, tc.want)
			}
		})
	}

	if _, err := HoldsNoRow(filepath.Join(dir, "missing.wal"), "ns"); err == nil {
		t.Fatal("no error for a missing file")
	}
	if _, err := HoldsNoRow(dir, "a-namespace-with-a-long-name-so-that-a-directory-is-short"+string(bytes.Repeat([]byte("x"), 9000))); err == nil {
		t.Fatal("no error for a directory")
	}
}

// TestCreateNeedsADurableName: rows go into a file only when its name is
// durable. A directory that cannot be opened cannot be synced.
func TestCreateNeedsADurableName(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every directory")
	}
	dir := filepath.Join(t.TempDir(), "wal")
	if err := os.Mkdir(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)

	if _, err := Create(filepath.Join(dir, "0.wal"), "ns", 0, 0); err == nil {
		t.Fatal("Create worked although the directory was not synced")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("a failed Create left %d files", len(entries))
	}
}
