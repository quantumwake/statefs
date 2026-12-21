package wal

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"

	"github.com/quantumwake/statefs/pkg/internal/durable"
)

// HoldsNoRow says whether the file at path is proved to hold no complete row
// of namespace, so that recovery can remove it and lose nothing. It answers
// false when there is a doubt, and the caller must then keep the file.
//
// It is for a file from which Replay took no row. There are three proofs:
//
//   - The file ends inside its header or with it, and what is there is the
//     start of a header, or zeros (a power loss can keep a file's length and
//     lose its bytes). Rows come after the header, so none was written. v0.7.5
//     and before made the file first and wrote the header after that, so a
//     crash between the two left such a file.
//   - The header is complete, and nothing or only zeros follow it.
//   - The header is complete, the first record says it is longer than the
//     rest of the file, and no whole record stands in that rest: a crash
//     inside the first append. With a whole record there, the length is
//     damaged.
//
// A header that cannot be read with bytes behind it, or a first record that
// is there in full and fails its check, is damage and not a crash. Rows may
// stand behind it. A file of only zeros that is longer than its header is
// also kept: the length says that rows were written, and the file does not
// say if they were acknowledged.
func HoldsNoRow(path, namespace string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open wal %s: %w", path, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("stat wal %s: %w", path, err)
	}

	if info.Size() <= HeaderSize(namespace) {
		head, err := io.ReadAll(f)
		return err == nil && startsLikeAHeader(head), err
	}

	br := bufio.NewReader(f)
	hdr, err := ReadHeader(br)
	if err != nil {
		return false, nil
	}

	start := HeaderSize(hdr.Namespace)
	cutOff, err := firstRecordCutOff(br, info.Size()-start)
	if err != nil {
		return false, err
	}

	if cutOff {
		behind, err := RowBehind(path, start)
		return err == nil && !behind, err
	}

	return onlyZeros(br)
}

// startsLikeAHeader says whether b, the whole of a file shorter than its
// header, is what a cut-off write of a header leaves.
func startsLikeAHeader(b []byte) bool {
	n := min(len(b), magicLen)
	return string(b[:n]) == magic[:n] || allZero(b)
}

// firstRecordCutOff says whether the first record is longer than the left
// bytes after the header, by its own word. It leaves br where it was.
func firstRecordCutOff(br *bufio.Reader, left int64) (bool, error) {
	if left < 8 {
		return true, nil // not even a record's frame
	}

	frame, err := br.Peek(8)
	if err != nil {
		return false, fmt.Errorf("read first wal record: %w", err)
	}

	length := int64(binary.LittleEndian.Uint32(frame))
	return length <= maxRecord && 8+length > left, nil // no writer makes a longer one
}

// maxScan is how many bytes RowBehind checks before it gives up. Bytes that
// look like many long records would take too long at the start of a member.
const maxScan = 1 << 30

// RowBehind says whether a whole record stands in the file at path at or after
// the offset from, where a read stopped. It is for the end of a file: a crash
// inside a write leaves a part of a batch there, and that part has no whole
// record at its start. So a whole one behind it says that the record between is
// damaged. It answers true also when there is too much to check.
func RowBehind(path string, from int64) (bool, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf("read wal %s: %w", path, err)
	}

	tail := content[min(from, int64(len(content))):]
	if len(tail) < 8 {
		return false, nil
	}

	// Only the length of the last record is damaged: its check still fits.
	if crc32.Checksum(tail[8:], crcTable) == binary.LittleEndian.Uint32(tail[4:]) && looksLikeARecord(tail[8:]) {
		return true, nil
	}

	checked := 0
	for ; len(tail) >= 8; tail = tail[1:] {
		length := int(binary.LittleEndian.Uint32(tail))
		if length > len(tail)-8 || !looksLikeARecord(tail[8:8+length]) {
			continue
		}

		checked += length
		if checked > maxScan || crc32.Checksum(tail[8:8+length], crcTable) == binary.LittleEndian.Uint32(tail[4:]) {
			return true, nil
		}
	}

	return false, nil
}

// looksLikeARecord is a quick test before a checksum: the count of fields and
// the length of the first key fit into the payload.
func looksLikeARecord(payload []byte) bool {
	if len(payload) < 4 {
		return false
	}

	fields := int64(binary.LittleEndian.Uint32(payload))
	if fields == 0 {
		return len(payload) == 4
	}

	if len(payload) < 9 || 5*fields > int64(len(payload)-4) {
		return false
	}

	return int64(binary.LittleEndian.Uint32(payload[4:])) <= int64(len(payload)-9)
}

// Keep copies the file at path to a free name beside it and makes the copy
// durable. Recovery does not read that name.
func Keep(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	var kept *os.File
	for i := 1; ; i++ {
		kept, err = os.OpenFile(fmt.Sprintf("%s.kept-%d", path, i), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if !errors.Is(err, os.ErrExist) {
			break
		}
	}
	if err != nil {
		return "", err
	}

	_, err = kept.Write(content)
	err = errors.Join(err, kept.Sync(), kept.Close())
	if err == nil {
		err = durable.SyncDir(filepath.Dir(path))
	}
	if err != nil {
		os.Remove(kept.Name())
		return "", err
	}

	return kept.Name(), nil
}

// onlyZeros reads br to its end and says whether each byte is zero.
func onlyZeros(br *bufio.Reader) (bool, error) {
	buf := make([]byte, 64<<10)
	for {
		n, err := br.Read(buf)
		if !allZero(buf[:n]) {
			return false, nil
		}
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}

	return true
}
