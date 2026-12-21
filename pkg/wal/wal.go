// Package wal implements the active-segment write-ahead log for the statefs
// storage engine (RFC-0001). A WAL file is a durable, row-oriented, append-only
// log for one namespace's active segment. Rows accumulate across many Append
// calls and are sealed into a single immutable Parquet block on rotation.
//
// File layout:
//
//	Header: magic "STFSWAL\x01" (8B) | version u32 | rowStart i64 |
//	        createdAtUnixNano i64 | nsLen u32 | ns
//	Record (repeated): payloadLen u32 | crc32c u32(payload) | payload
//
// The per-record CRC gives torn-write detection: on replay we stop at the first
// bad CRC or short read. Rows past that point were never fsync-acked, so dropping
// them honors the durability contract (a record only "returns" after Sync).
package wal

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"

	"github.com/quantumwake/statefs/pkg/internal/durable"
	"github.com/quantumwake/statefs/pkg/internal/killpoint"
	"github.com/quantumwake/statefs/pkg/types"
)

const (
	// Magic identifies a statefs WAL file; the trailing byte is a format tag.
	magic     = "STFSWAL\x01"
	magicLen  = 8
	formatVer = uint32(1)
	maxRecord = 256 << 20 // 256 MiB: a sanity bound so a corrupt length can't drive a huge alloc.
	// headerFixed is the byte size of the header before the variable-length
	// namespace: magic | version u32 | rowStart i64 | createdAt i64 | nsLen u32.
	headerFixed = magicLen + 4 + 8 + 8 + 4
)

// crcTable is the Castagnoli (CRC32C) table used for all record checksums.
var crcTable = crc32.MakeTable(crc32.Castagnoli)

// Header carries the active segment's identity and is written once per WAL file.
type Header struct {
	Version           uint32 // WAL format version (formatVer)
	RowStart          int64  // global position of the segment's first row
	CreatedAtUnixNano int64  // segment creation time (UnixNano)
	Namespace         string // owning namespace
}

// Writer appends records to a WAL file. It is NOT safe for concurrent use; the
// engine serializes appends per namespace under its existing write lock.
//
// After the first failed write or sync it is dead: every later Append, Flush
// and Sync answers ErrFailed (failure.go).
type Writer struct {
	f     File
	bw    *bufio.Writer
	path  string
	hdr   Header
	bytes int64 // payload bytes written (record payloads only), for byte-based rotation
	err   error // the first failed write or sync; nil while the file is good
}

// stagingSuffix ends the name a WAL file has while Create writes its header.
const stagingSuffix = ".new"

// StagingPattern matches, in a WAL directory, each file that Create has not
// published. They are not WAL files: only recovery looks for them, to remove
// what a crash left.
const StagingPattern = "*.wal*" + stagingSuffix

// Create opens a brand-new WAL file at path and writes its header. It fails if
// the file already exists, so a stale WAL is never silently appended to.
//
// The file gets its name only when its header is complete and durable: Create
// writes the header to a staging file, fsyncs it, links it to path, removes
// the staging name, and fsyncs the directory. So a crash at any step leaves
// either no file at path or one that recovery can read. A file made in place
// could stay behind with no header, and it then held the name of the
// namespace's next segment for ever.
//
// The link fails if path exists, so the check and the creation are one step.
// Each call has its own staging file. So when two calls for one path run at
// the same time, one gets the Writer and the other fails.
func Create(path, namespace string, rowStart, createdAtUnixNano int64) (*Writer, error) {
	if _, err := os.Lstat(path); err == nil {
		return nil, fmt.Errorf("create wal: %w", &os.PathError{Op: "create", Path: path, Err: os.ErrExist})
	}

	hdr := Header{
		Version:           formatVer,
		RowStart:          rowStart,
		CreatedAtUnixNano: createdAtUnixNano,
		Namespace:         namespace,
	}
	f, err := stage(path, hdr)
	if err != nil {
		return nil, err
	}

	if err := publish(f.Name(), path); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}

	return &Writer{f: f, bw: bufio.NewWriter(f), path: path, hdr: hdr}, nil
}

// stage writes a file with only a header beside path and makes its bytes
// durable. The name is new for each call and never one that is there: that
// file can belong to another call, or be a second name of a file that publish
// linked before a crash.
func stage(path string, hdr Header) (*os.File, error) {
	staging := fmt.Sprintf("%s.%016x%s", path, rand.Uint64(), stagingSuffix)
	f, err := os.OpenFile(staging, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("create wal %s: %w", staging, err)
	}

	killpoint.At(killpoint.WALStaged)
	err = writeHeader(f, hdr)
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		f.Close()
		os.Remove(staging)
		return nil, fmt.Errorf("write wal header %s: %w", staging, err)
	}

	killpoint.At(killpoint.WALHeader)
	return f, nil
}

// publish gives the staged file its name and makes the name durable. If the
// name cannot be made durable the file goes away again, because rows in it
// could vanish with it after they were acknowledged.
func publish(staging, path string) error {
	if err := link(staging, path); err != nil {
		return fmt.Errorf("create wal %s: %w", path, err)
	}

	killpoint.At(killpoint.WALPublished)
	if err := durable.SyncDir(filepath.Dir(path)); err != nil {
		os.Remove(path)
		return fmt.Errorf("sync wal directory of %s: %w", path, err)
	}

	return nil
}

// hardLink is os.Link; a test puts a file system with no hard links here.
var hardLink = os.Link

// link moves staging to path, and fails if path exists. A file system with no
// hard links gets a rename, which would replace a file. So an empty file takes
// the name first, and only the call that made it renames. A crash between the
// two leaves the empty file, and recovery removes it: it holds no row.
func link(staging, path string) error {
	err := hardLink(staging, path)
	if err == nil {
		killpoint.At(killpoint.WALLinked)
		os.Remove(staging) // a leftover is harmless: recovery removes it
		return nil
	}

	if errors.Is(err, os.ErrExist) {
		return err
	}

	claim, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}

	claim.Close()
	if err := os.Rename(staging, path); err != nil {
		os.Remove(path)
		return err
	}

	return nil
}

// OpenForAppend reopens an existing WAL file for continued appends after crash
// recovery. The caller has already replayed it (see Replay) to know the valid
// tail; OpenForAppend seeks to validBytes (the end of the last good record) and
// truncates any torn tail past it so new records are never interleaved with
// garbage. It also writes the valid bytes again before the sync, so that a
// good sync proves they are on the disk (see rewrite). It returns the parsed
// header.
func OpenForAppend(path string, validBytes int64) (*Writer, Header, error) {
	f, err := openAgain(path)
	if err != nil {
		return nil, Header{}, fmt.Errorf("open wal %s: %w", path, err)
	}
	hdr, err := ReadHeader(f)
	if err != nil {
		f.Close()
		return nil, Header{}, err
	}
	if err := f.Truncate(validBytes); err != nil {
		f.Close()
		return nil, Header{}, fmt.Errorf("truncate torn wal tail: %w", err)
	}
	if err := rewrite(f, validBytes); err != nil {
		f.Close()
		return nil, Header{}, fmt.Errorf("rewrite wal: %w", err)
	}
	if _, err := f.Seek(validBytes, io.SeekStart); err != nil {
		f.Close()
		return nil, Header{}, fmt.Errorf("seek wal: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return nil, Header{}, fmt.Errorf("sync wal truncate: %w", err)
	}
	w := &Writer{f: f, bw: bufio.NewWriter(f), path: path, hdr: hdr}
	return w, hdr, nil
}

// writeHeader serializes h in the layout documented in the package comment.
func writeHeader(w io.Writer, h Header) error {
	buf := make([]byte, 0, headerFixed+len(h.Namespace))
	buf = append(buf, magic...)
	var u32 [4]byte
	var u64 [8]byte
	binary.LittleEndian.PutUint32(u32[:], h.Version)
	buf = append(buf, u32[:]...)
	binary.LittleEndian.PutUint64(u64[:], uint64(h.RowStart))
	buf = append(buf, u64[:]...)
	binary.LittleEndian.PutUint64(u64[:], uint64(h.CreatedAtUnixNano))
	buf = append(buf, u64[:]...)
	binary.LittleEndian.PutUint32(u32[:], uint32(len(h.Namespace)))
	buf = append(buf, u32[:]...)
	buf = append(buf, h.Namespace...)
	if _, err := w.Write(buf); err != nil {
		return fmt.Errorf("write wal header: %w", err)
	}
	return nil
}

// ReadHeader parses a WAL header from r and leaves r positioned at the first
// record frame.
func ReadHeader(r io.Reader) (Header, error) {
	fixed := make([]byte, headerFixed)
	if _, err := io.ReadFull(r, fixed); err != nil {
		return Header{}, fmt.Errorf("read wal header: %w", err)
	}
	if string(fixed[:magicLen]) != magic {
		return Header{}, fmt.Errorf("bad wal magic")
	}
	h := Header{
		Version:           binary.LittleEndian.Uint32(fixed[magicLen:]),
		RowStart:          int64(binary.LittleEndian.Uint64(fixed[magicLen+4:])),
		CreatedAtUnixNano: int64(binary.LittleEndian.Uint64(fixed[magicLen+12:])),
	}
	nsLen := binary.LittleEndian.Uint32(fixed[magicLen+20:])
	if nsLen > maxRecord {
		return Header{}, fmt.Errorf("implausible namespace length %d", nsLen)
	}
	ns := make([]byte, nsLen)
	if _, err := io.ReadFull(r, ns); err != nil {
		return Header{}, fmt.Errorf("read wal namespace: %w", err)
	}
	h.Namespace = string(ns)
	if h.Version != formatVer {
		return Header{}, fmt.Errorf("unsupported wal version %d", h.Version)
	}
	return h, nil
}

// HeaderSize returns the on-disk byte size of the header for a given namespace,
// i.e. the offset of the first record frame.
func HeaderSize(namespace string) int64 {
	return int64(headerFixed + len(namespace))
}

// Append writes records as CRC-framed payloads to the WAL buffer. It does NOT
// fsync — call Sync to make the appended records durable. Returns the number of
// payload bytes written for the batch.
//
// Each error is a failure of the file, a record over maxRecord included: the
// records before it are in the buffer, and nothing takes them out again.
func (w *Writer) Append(records []types.Record) (int64, error) {
	if err := w.refused(); err != nil {
		return 0, err
	}

	var written int64
	var hdr [8]byte
	for _, rec := range records {
		payload := EncodeRecord(rec)
		if len(payload) > maxRecord {
			return written, w.fail(fmt.Errorf("record payload too large: %d", len(payload)))
		}
		binary.LittleEndian.PutUint32(hdr[0:], uint32(len(payload)))
		binary.LittleEndian.PutUint32(hdr[4:], crc32.Checksum(payload, crcTable))
		if _, err := w.bw.Write(hdr[:]); err != nil {
			return written, w.fail(fmt.Errorf("write record frame: %w", err))
		}
		if _, err := w.bw.Write(payload); err != nil {
			return written, w.fail(fmt.Errorf("write record payload: %w", err))
		}
		written += int64(len(payload))
	}
	w.bytes += written
	return written, nil
}

// Sync flushes buffered records to the OS and fsyncs the file, making every
// record appended so far durable.
func (w *Writer) Sync() error {
	if err := w.Flush(); err != nil {
		return err
	}
	if err := w.f.Sync(); err != nil {
		return w.fail(fmt.Errorf("sync wal: %w", err))
	}
	return nil
}

// Flush pushes buffered records to the OS without an fsync (for SyncOff /
// interval policies between syncs).
func (w *Writer) Flush() error {
	if err := w.refused(); err != nil {
		return err
	}
	if err := w.bw.Flush(); err != nil {
		return w.fail(fmt.Errorf("flush wal: %w", err))
	}
	return nil
}

// Bytes returns total record-payload bytes written through this writer.
func (w *Writer) Bytes() int64 { return w.bytes }

// Path returns the WAL file path.
func (w *Writer) Path() string { return w.path }

// Header returns the WAL's header.
func (w *Writer) Header() Header { return w.hdr }

// Close flushes and closes the underlying file (without an implicit fsync; call
// Sync first if durability of the tail is required). A failed Writer flushes
// nothing: what is in its buffer belongs to a refused append.
func (w *Writer) Close() error {
	if w.f == nil {
		return nil // NewFailedWriter: the file never opened
	}
	if w.err != nil {
		return w.f.Close()
	}
	if err := w.bw.Flush(); err != nil {
		w.f.Close()
		return fmt.Errorf("flush wal on close: %w", err)
	}
	return w.f.Close()
}

// ReplayResult is the outcome of reading a WAL file back.
type ReplayResult struct {
	Header     Header
	Records    []types.Record
	ValidBytes int64 // file offset just past the last good record (header + good frames)
	Truncated  bool  // true if a torn/corrupt tail was detected and dropped
}

// Replay reads a WAL file, returning every record up to the first short read or
// bad CRC. ValidBytes marks the end of the intact prefix so the caller can
// truncate a torn tail before resuming appends. A torn tail is expected (a crash
// mid-write) and is NOT an error — it is reported via Truncated.
func Replay(path string) (*ReplayResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open wal %s: %w", path, err)
	}
	defer f.Close()

	br := bufio.NewReader(f)
	hdr, err := ReadHeader(br)
	if err != nil {
		return nil, err
	}

	res := &ReplayResult{Header: hdr, ValidBytes: HeaderSize(hdr.Namespace)}
	var frame [8]byte
	for {
		if _, err := io.ReadFull(br, frame[:]); err != nil {
			if err == io.EOF {
				break // clean end
			}
			res.Truncated = true // short frame header → torn tail
			break
		}
		plen := binary.LittleEndian.Uint32(frame[0:])
		want := binary.LittleEndian.Uint32(frame[4:])
		if plen > maxRecord {
			res.Truncated = true
			break
		}
		payload := make([]byte, plen)
		if _, err := io.ReadFull(br, payload); err != nil {
			res.Truncated = true // short payload → torn tail
			break
		}
		if crc32.Checksum(payload, crcTable) != want {
			res.Truncated = true // bad CRC → torn/corrupt record
			break
		}
		rec, err := DecodeRecord(payload)
		if err != nil {
			// CRC matched but payload won't decode — treat as corruption and stop.
			res.Truncated = true
			break
		}
		res.Records = append(res.Records, rec)
		res.ValidBytes += int64(8 + len(payload))
	}
	return res, nil
}
