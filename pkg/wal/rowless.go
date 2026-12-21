package wal

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// HoldsNoRow says whether the file at path is proved to hold no complete row
// of namespace, so that recovery can remove it and lose nothing. It answers
// false when there is a doubt, and the caller must then keep the file.
//
// It is for a file from which Replay took no row. There are three proofs:
//
//   - The file ends inside its header, and what is there is the start of a
//     header, or zeros (a power loss can keep a file's length and lose its
//     bytes). Rows come after the header, so none was written. v0.7.5 and
//     before made the file first and wrote the header after that, so a crash
//     between the two left such a file.
//   - The header is complete, and nothing or only zeros follow it.
//   - The header is complete, and the first record says it is longer than the
//     rest of the file: a crash inside the first append.
//
// A header that cannot be read with bytes behind it, or a first record that
// is there in full and fails its check, is damage and not a crash. Rows may
// stand behind it.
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

	if info.Size() < HeaderSize(namespace) {
		head, err := io.ReadAll(f)
		return err == nil && startsLikeAHeader(head), err
	}

	br := bufio.NewReader(f)
	hdr, err := ReadHeader(br)
	if err != nil {
		return false, nil
	}

	return noWholeRecord(br, info.Size()-HeaderSize(hdr.Namespace))
}

// startsLikeAHeader says whether b, the whole of a file shorter than its
// header, is what a cut-off write of a header leaves.
func startsLikeAHeader(b []byte) bool {
	n := min(len(b), magicLen)
	return string(b[:n]) == magic[:n] || allZero(b)
}

// noWholeRecord says whether the left bytes after the header cannot hold a
// record.
func noWholeRecord(br *bufio.Reader, left int64) (bool, error) {
	if left < 8 {
		return true, nil // not even a record's frame
	}

	frame, err := br.Peek(8)
	if err != nil {
		return false, fmt.Errorf("read first wal record: %w", err)
	}

	length := binary.LittleEndian.Uint32(frame)
	if length > maxRecord {
		return false, nil // no writer makes this length
	}

	if 8+int64(length) > left {
		return true, nil
	}

	return onlyZeros(br)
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
