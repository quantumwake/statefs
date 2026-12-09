package wal

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"

	"github.com/quantumwake/statefs/pkg/types"
)

// defaultIndexStride is the sparse offset-index density when unset: one byte-offset
// checkpoint per this many records.
const defaultIndexStride = 1024

// Reader provides positional, pread-based access to a WAL file's records WITHOUT
// holding them in memory — the basis for WAL-floor reads (RFC §6.13). It is built
// for a frozen (immutable) WAL file: OpenReader scans once to build a sparse
// row→byte index (one checkpoint per `stride` records); ReadAt then seeks to the
// nearest checkpoint and decodes forward. Concurrent ReadAt calls are safe (each
// uses pread via *os.File.ReadAt, with no shared file offset).
//
// Memory: the index is []int64, one 8-byte entry per `stride` records — e.g. ~8 KB
// per million rows at stride 1024 (RFC §6.13 offset-index sizing).
type Reader struct {
	f       *os.File
	hdr     Header
	stride  int64
	offsets []int64 // offsets[i] = byte offset of record i*stride; offsets[0]=HeaderSize
	count   int64   // number of intact records
}

// OpenReader opens path for positional reads and scans it once to build the sparse
// offset index and count intact records, stopping at the first torn/short frame
// (as a recovered WAL's tail was already truncated, this counts the durable rows).
// The scan reads only 8-byte frame headers (not payloads), so it is cheap.
func OpenReader(path string, stride int) (*Reader, error) {
	if stride <= 0 {
		stride = defaultIndexStride
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open wal reader %s: %w", path, err)
	}
	hdr, err := ReadHeader(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat wal %s: %w", path, err)
	}
	size := fi.Size()

	r := &Reader{f: f, hdr: hdr, stride: int64(stride)}
	off := HeaderSize(hdr.Namespace)
	var frame [8]byte
	var rec int64
	for {
		if off+8 > size {
			break // no room for a frame header → end / torn tail
		}
		if _, err := f.ReadAt(frame[:], off); err != nil {
			break
		}
		plen := int64(binary.LittleEndian.Uint32(frame[0:]))
		if plen > maxRecord || off+8+plen > size {
			break // implausible length or payload runs past EOF → torn tail
		}
		if rec%r.stride == 0 {
			r.offsets = append(r.offsets, off)
		}
		off += 8 + plen
		rec++
	}
	r.count = rec
	return r, nil
}

// Count returns the number of intact records.
func (r *Reader) Count() int64 { return r.count }

// Header returns the WAL header.
func (r *Reader) Header() Header { return r.hdr }

// Close releases the file handle.
func (r *Reader) Close() error { return r.f.Close() }

// ReadAt returns up to n records starting at local row index `from` (0-based within
// the segment), decoded from the WAL via pread. It seeks to the nearest checkpoint
// at or before `from`, decodes forward (skipping at most `stride` records), then
// CRC-verifies + TLV-decodes the requested records. Returns fewer than n at EOF.
func (r *Reader) ReadAt(from, n int64) ([]types.Record, error) {
	if from < 0 || from >= r.count || n <= 0 {
		return nil, nil
	}
	if from+n > r.count {
		n = r.count - from
	}
	cp := from / r.stride
	off := r.offsets[cp]
	skip := from - cp*r.stride

	out := make([]types.Record, 0, n)
	var frame [8]byte
	for i := int64(0); int64(len(out)) < n; i++ {
		if _, err := r.f.ReadAt(frame[:], off); err != nil {
			break // EOF
		}
		plen := int64(binary.LittleEndian.Uint32(frame[0:]))
		if plen > maxRecord {
			return out, fmt.Errorf("wal reader: implausible record length %d", plen)
		}
		payload := make([]byte, plen)
		if _, err := r.f.ReadAt(payload, off+8); err != nil {
			break
		}
		off += 8 + plen
		if i < skip {
			continue // skip from the checkpoint up to `from`
		}
		if crc32.Checksum(payload, crcTable) != binary.LittleEndian.Uint32(frame[4:]) {
			return out, fmt.Errorf("wal reader: bad crc at local row %d", from+int64(len(out)))
		}
		rec, err := DecodeRecord(payload)
		if err != nil {
			return out, fmt.Errorf("wal reader: decode at local row %d: %w", from+int64(len(out)), err)
		}
		out = append(out, rec)
	}
	return out, nil
}
