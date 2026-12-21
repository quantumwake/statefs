package wal

// create_test.go pins what a crash inside Create can leave, and what recovery
// may remove.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/pkg/internal/killpoint"
	"github.com/quantumwake/statefs/pkg/types"
)

// TestCreateNamesOnlyACompleteFile: at each step of Create a crash leaves
// either no file at path, or one that replays.
func TestCreateNamesOnlyACompleteFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	var steps []string
	killpoint.Hook = func(step string) {
		steps = append(steps, step)
		_, err := os.Stat(path)
		if step != killpoint.WALLinked && step != killpoint.WALPublished {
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
	if len(steps) != 4 {
		t.Fatalf("steps = %v, want four", steps)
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
	if err := os.WriteFile(path+stagingSuffix, bytes.Repeat([]byte("x"), 500), 0o600); err != nil {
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

	// The link fails: a directory took the name after the check.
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
	noStaged(t, dir)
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
	end := header + 8 + int(binary.LittleEndian.Uint32(full[header:])) // of the first record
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
		{"zeros as long as a header", make([]byte, header), true},
		{"a header only", full[:header], true},
		{"a cut frame", full[:header+7], true},
		{"a cut first record", full[:header+12], true},
		{"zeros after the header", append(bytes.Clone(full[:header]), make([]byte, 4096)...), true},

		{"short, and not a header", []byte("not a wal"), false},
		{"short, right for four bytes", []byte("STFSxxxx, and not a header"), false},
		{"all zeros, one byte longer than a header", make([]byte, header+1), false},
		{"all zeros, longer than a header", make([]byte, 4096), false},
		{"a damaged magic with rows behind", with(0, 'X'), false},
		{"another version", with(magicLen, 9), false},
		{"another namespace", with(header-2, 'z', 'z'), false},
		{"a damaged first record with a row behind", with(header+9, 0xFF), false},
		{"one whole record that fails its check, and nothing else", with(header+9, 0xFF)[:end], false},
		{"a damaged length with a whole row behind", with(header, byte(len(full))), false},
		{"a damaged length of the only row", with(header, byte(end))[:end], false},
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

// TestCreateDoesNotReplaceAFile: a file that comes to stand at the path after
// the check stays as it is. The old check and rename were two steps.
func TestCreateDoesNotReplaceAFile(t *testing.T) {
	defer func() { hardLink = os.Link }()
	noLinks := func(string, string) error { return errors.ErrUnsupported }
	for name, link := range map[string]func(string, string) error{"with links": os.Link, "without links": noLinks} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "0.wal")
			hardLink = func(from, to string) error {
				if err := os.WriteFile(path, []byte("rows"), 0o600); err != nil {
					t.Fatal(err)
				}
				return link(from, to)
			}
			if _, err := Create(path, "ns", 0, 0); !errors.Is(err, os.ErrExist) {
				t.Fatalf("Create = %v, want ErrExist", err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "rows" {
				t.Fatalf("the file holds %q, %v", got, err)
			}
			noStaged(t, filepath.Dir(path))
		})
	}

	hardLink = noLinks
	path := filepath.Join(t.TempDir(), "0.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatalf("Create on a file system with no hard links: %v", err)
	}
	w.Close()
	if _, err := Replay(path); err != nil {
		t.Fatal(err)
	}
	noStaged(t, filepath.Dir(path))
}

// TestCreateWithNoHardLinksGivesTheNameBack: the rename behind the claim
// fails. The empty file that held the name must go, or it would refuse the
// next Create.
func TestCreateWithNoHardLinksGivesTheNameBack(t *testing.T) {
	defer func() { hardLink = os.Link }()
	hardLink = func(staging, _ string) error {
		if err := os.Remove(staging); err != nil {
			t.Fatal(err)
		}
		return errors.ErrUnsupported
	}
	path := filepath.Join(t.TempDir(), "0.wal")
	if _, err := Create(path, "ns", 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Create = %v, want the error of the rename", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("the name is still taken (err=%v)", err)
	}
}

// TestTwoCreatorsOfOnePath: two calls for one path at the same time. One gets
// a Writer, and the rows it writes are in the file at the path. The other gets
// an error.
func TestTwoCreatorsOfOnePath(t *testing.T) {
	const rounds, rows = 200, 5
	defer func() { hardLink = os.Link }()
	noLinks := func(string, string) error { return errors.ErrUnsupported }
	for name, link := range map[string]func(string, string) error{"with links": os.Link, "without links": noLinks} {
		t.Run(name, func(t *testing.T) {
			hardLink = link
			dir := t.TempDir()
			for round := range rounds {
				path := filepath.Join(dir, fmt.Sprintf("%d.wal", round))
				winner := oneCreatorWins(t, path, rows)
				res, err := Replay(path)
				if err != nil || len(res.Records) != rows {
					t.Fatalf("round %d: the file replays %+v, %v, want %d rows", round, res, err, rows)
				}
				for _, rec := range res.Records {
					if rec["creator"] != winner {
						t.Fatalf("round %d: row %v is not of creator %d, which got the Writer", round, rec, winner)
					}
				}
			}
			noStaged(t, dir)
		})
	}
}

// oneCreatorWins runs two Create calls for path at the same time. The one that
// gets the Writer writes rows and syncs them. It answers which one that was.
func oneCreatorWins(t *testing.T, path string, rows int) int64 {
	t.Helper()
	errs := make([]error, 2)
	start := make(chan struct{})
	var calls sync.WaitGroup
	for creator := range errs {
		calls.Go(func() {
			<-start
			w, err := Create(path, "ns", 0, 0)
			if err != nil {
				errs[creator] = err
				return
			}
			var records []types.Record
			for i := range rows {
				records = append(records, types.Record{"creator": int64(creator), "i": int64(i)})
			}
			if _, err := w.Append(records); err != nil {
				t.Error(err)
			}
			if err := errors.Join(w.Sync(), w.Close()); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	calls.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("the two calls answer %v and %v, want one Writer", errs[0], errs[1])
	}
	for creator, err := range errs {
		if err != nil && !errors.Is(err, os.ErrExist) {
			t.Fatalf("creator %d: %v, want ErrExist", creator, err)
		}
	}
	if errs[0] == nil {
		return 0
	}
	return 1
}

// noStaged fails the test if a staging file stands in dir.
func noStaged(t *testing.T, dir string) {
	t.Helper()
	if left, err := filepath.Glob(filepath.Join(dir, StagingPattern)); err != nil || len(left) > 0 {
		t.Fatalf("staging files stay: %v, %v", left, err)
	}
}

// TestStagingNameOfALiveFile: a crash between the link and the remove leaves
// two names for one file. A later Create must not write through the second
// name.
func TestStagingNameOfALiveFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(makeRec(0, 3)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, path+stagingSuffix); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	f, err := stage(path, Header{Version: formatVer, Namespace: "ns"})
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if res, err := Replay(path); err != nil || len(res.Records) != 3 {
		t.Fatalf("the live file replays %+v, %v, want its 3 rows", res, err)
	}
}

// TestRowBehind: a cut at any byte of a batch is what a crash leaves, and it
// has no whole row behind the place where replay stops. Damage inside a record
// that has rows behind it does.
func TestRowBehind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(makeRec(0, 5)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(content []byte) (int, bool) {
		t.Helper()
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := Replay(path)
		if err != nil {
			t.Fatal(err)
		}
		behind, err := RowBehind(path, res.ValidBytes)
		if err != nil {
			t.Fatal(err)
		}
		return len(res.Records), behind
	}

	for cut := int(HeaderSize("ns")); cut <= len(full); cut++ {
		if rows, behind := ask(full[:cut]); behind {
			t.Fatalf("a file cut at byte %d of %d has a row behind its %d rows", cut, len(full), rows)
		}
	}
	for at := int(HeaderSize("ns")); at < len(full); at++ {
		bad := bytes.Clone(full)
		bad[at] ^= 0x55
		rows, behind := ask(bad)
		if rows == 5 {
			t.Fatalf("damage at byte %d did not stop the replay", at)
		}
		if rows < 4 && !behind {
			t.Fatalf("damage at byte %d: %d rows, and the whole ones behind it are not seen", at, rows)
		}
	}

	if _, err := RowBehind(path+"-missing", 0); err == nil {
		t.Fatal("RowBehind of no file answers no error")
	}
	if _, behind := ask(append(bytes.Clone(full), 1, 2, 3)); behind {
		t.Fatal("three stray bytes count as a row")
	}

	// A record that a crash cut off can have any bytes in its values. These
	// ones have the shape of a record with no fields: its length, a check and
	// four zeros. Only the check says what they are.
	frame := func(check uint32) []byte {
		cut := append(bytes.Clone(full), 0, 1, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF) // 256 bytes long, it says
		cut = append(cut, bytes.Repeat([]byte{0xFF}, 16)...)
		cut = binary.LittleEndian.AppendUint32(cut, 4)
		cut = binary.LittleEndian.AppendUint32(cut, check)
		return append(cut, 0, 0, 0, 0)
	}
	if _, behind := ask(frame(0xFFFFFFFF)); behind {
		t.Fatal("bytes with a bad check count as a row")
	}
	if _, behind := ask(frame(crc32.Checksum(make([]byte, 4), crcTable))); !behind {
		t.Fatal("a record with a good check is not seen")
	}
}

// TestKeep: the copy is whole, and a second one does not replace the first.
func TestKeep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	for i, content := range []string{"first", "second"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		kept, err := Keep(path)
		if err != nil || kept != fmt.Sprintf("%s.kept-%d", path, i+1) {
			t.Fatalf("Keep = %q, %v", kept, err)
		}
		if got, err := os.ReadFile(kept); err != nil || string(got) != content {
			t.Fatalf("the copy holds %q, %v, want %q", got, err, content)
		}
	}
	if _, err := Keep(path + "-missing"); err == nil {
		t.Fatal("Keep of no file answers no error")
	}
}
