package parquet

import (
	"fmt"
	"io"

	goparquet "github.com/parquet-go/parquet-go"
	"github.com/quantumwake/statefs/pkg/types"
)

// BlockBatchReader streams a sealed block's rows, start to finish, in
// bounded batches — the compaction-merge counterpart of ReadBlockAt: it
// opens parquet on an io.ReaderAt (an *os.File in production, never a
// byte slice of the whole block) and decodes only as many rows at a time
// as Next is asked for, so peak memory for a full-block scan is one
// batch's worth of decoded records, never the block's row count or byte
// size. See RFC-0022 D-M10: this is what fixed compaction's twin of the
// 2026-09-18 read-path incident (ReadBlockAt's doc comment), where
// streamMerge read a whole source block whole, one block at a time, purely
// to re-encode it into a merged file.
type BlockBatchReader struct {
	reader        *goparquet.Reader
	fields        []goparquet.Field
	vectorColumns map[string]bool
	cur           int64
	numRows       int64
}

// NewBlockBatchReader opens source (an *os.File on a sealed block's path, or
// a *bytes.Reader for an already in-memory copy) as parquet and positions a
// reader at row 0. Compaction always reads a source block start to finish,
// so — unlike ReadBlockAt — there is no offset to seek to.
func NewBlockBatchReader(source io.ReaderAt, size int64) (*BlockBatchReader, error) {
	file, err := goparquet.OpenFile(source, size)
	if err != nil {
		return nil, fmt.Errorf("open parquet: %w", err)
	}

	return &BlockBatchReader{
		reader:        goparquet.NewReader(file),
		fields:        file.Schema().Fields(),
		vectorColumns: vectorColumnsOf(file),
		numRows:       file.NumRows(),
	}, nil
}

// NumRows returns the block's total row count, as recorded in its footer.
func (b *BlockBatchReader) NumRows() int64 {
	return b.numRows
}

// Next decodes up to maxRows records, stopping earlier once the estimated
// byte size of the rows decoded SO FAR in this call reaches maxBytes
// (<= 0 disables the byte bound) — whichever limit is reached first, whole
// rows only: a row that pushes the batch over maxBytes is still included,
// never truncated, and the byte check runs after it (mirrors D-M7's
// "never cut off rows" flush rule, StreamingWriter.WriteRecords). Returns
// an empty, non-nil-error slice once the block is exhausted; the caller
// stops calling Next when len(batch) == 0.
func (b *BlockBatchReader) Next(maxRows int, maxBytes int64) ([]types.Record, error) {
	if maxRows <= 0 || b.cur >= b.numRows {
		return nil, nil
	}

	records := make([]types.Record, 0, maxRows)
	rowBuf := make([]goparquet.Row, 1)
	var batchBytes int64

	for len(records) < maxRows && b.cur < b.numRows {
		n, err := b.reader.ReadRows(rowBuf)
		if n == 0 {
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("read row: %w", err)
			}
			break
		}

		rec := rowToRecord(rowBuf[0], b.fields, b.vectorColumns)
		records = append(records, rec)
		b.cur++

		if maxBytes > 0 {
			batchBytes += estimateRowBytes(rec)
			if batchBytes >= maxBytes {
				break
			}
		}
	}

	return records, nil
}

// Close releases the underlying parquet reader. It does not close source —
// the caller opened it and owns its lifetime.
func (b *BlockBatchReader) Close() error {
	return b.reader.Close()
}
