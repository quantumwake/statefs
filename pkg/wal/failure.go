package wal

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// File is what a Writer needs of its file. *os.File is the only one outside
// tests; a test puts a failing one in its place with WrapFile.
type File interface {
	io.Writer
	Sync() error
	Close() error
}

// ErrFailed is every call on a Writer after a write or a sync of its file
// failed. The error also wraps the first failure.
//
// A failed Writer never writes again. Its file can hold rows of the refused
// append, whole or cut, so a row written after them would get their position
// when the file is read back. And a later good sync would prove nothing: the
// kernel can drop the pages a failed fsync could not write, report the error
// one time, and answer the next fsync with success.
var ErrFailed = errors.New("wal: a write or a sync of this file failed before; it takes no more rows")

// fail records the failure and answers it. There is only one: each method
// asks refused before it touches the file.
func (w *Writer) fail(err error) error {
	w.err = err
	return err
}

// refused answers ErrFailed once the writer has failed.
func (w *Writer) refused() error {
	if w.err == nil {
		return nil
	}

	return fmt.Errorf("%w: %w", ErrFailed, w.err)
}

// NewFailedWriter is a Writer that has failed from its start: the file at
// path could be read, and could not be opened again for appends. Its owner
// has the rows in memory.
func NewFailedWriter(path string, hdr Header, cause error) *Writer {
	return &Writer{path: path, hdr: hdr, err: cause}
}

// WrapFile puts wrap's answer between the Writer and its file. For tests
// that make a write, a sync or a close fail. Call it before the first Append.
func (w *Writer) WrapFile(wrap func(File) File) {
	w.f = wrap(w.f)
	w.bw.Reset(w.f)
}

// reopened is what OpenForAppend needs of an existing file.
type reopened interface {
	File
	io.ReadSeeker
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
}

// openAgain opens an existing WAL file. Tests put a file with faults in its
// place.
var openAgain = func(path string) (reopened, error) { return os.OpenFile(path, os.O_RDWR, 0o644) }

// rewrite writes the first n bytes of f over themselves. A file that a
// stopped process left can hold pages that are in memory and not on the disk,
// and that the kernel calls clean, because their fsync failed. An fsync skips
// them. After a rewrite they are dirty again, and the next fsync writes them
// or fails. A crash in the middle does no harm: the old bytes and the new ones
// are the same.
func rewrite(f reopened, n int64) error {
	copied, err := io.Copy(io.NewOffsetWriter(f, 0), io.NewSectionReader(f, 0, n))
	if err != nil {
		return err
	}

	if copied != n {
		return fmt.Errorf("%d bytes of %d: %w", copied, n, io.ErrUnexpectedEOF)
	}

	return nil
}
