// append.go — the write path: Engine.Append and the non-WAL one-block-per-append
// implementation. The WAL-mode append body (appendWAL and friends) lives in
// wal_engine.go; the replica positional apply (AppendAt) in replica_apply.go.

package engine

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/quantumwake/statefs/pkg/types"
)

// Append writes a batch of records to the end of a namespace's log and returns
// the assigned global row range. With the WAL enabled the rows are durably
// logged and buffered in the active segment, sealing to a Parquet block
// asynchronously on rotation (see appendWAL in wal_engine.go); otherwise each
// call writes one immutable Parquet block. Takes the per-namespace write lock
// (single-writer semantics). Errors on an empty batch and on raw-binary record
// values (ErrBinaryUnsupported).
//
//	namespace the log to append to (created on first append).
//	records   the batch — appended atomically, assigned the next contiguous
//	          positions; the result reports RowStart..RowEnd (inclusive).
func (e *Engine) Append(
	ctx context.Context,
	namespace string,
	records []types.Record) (*types.AppendResult, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}

	done, err := e.enter()
	if err != nil {
		return nil, err
	}

	defer done()
	if len(records) == 0 {
		return nil, fmt.Errorf("no records to append")
	}
	if err := validateRecords(records); err != nil {
		return nil, err
	}

	// WAL mode: accumulate rows in the active segment (WAL + memtable) and seal to
	// a Parquet block on rotation, instead of one block per append.
	if e.config.WALEnabled {
		return e.appendWAL(ctx, namespace, records)
	}

	// Acquire per-namespace lock for single-writer semantics.
	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()

	if e.isFrozen(namespace) {
		return nil, ErrNamespaceFrozen
	}

	rowCount, err := e.manifest.GetNamespaceRowCount(ctx, namespace)
	if err != nil {
		return nil, fmt.Errorf("get row count: %w", err)
	}

	if err := e.indexValidate(ctx, namespace, records); err != nil {
		return nil, err
	}

	data, err := e.writer.WriteBlock(records)
	if err != nil {
		return nil, fmt.Errorf("write block: %w", err)
	}

	blockID := uuid.New().String()
	path := blockPath(namespace, blockID)

	written, err := e.local.Write(ctx, path, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("write local: %w", err)
	}

	// Cache the freshly written block for fast subsequent reads (in-memory hot
	// tier only; the block already lives on local disk as the authoritative copy).
	if e.cache != nil {
		e.cache.Put(path, data)
	}

	block := &types.Block{
		ID:        blockID,
		Namespace: namespace,
		Tier:      types.TierLocal,
		Path:      path,
		RowStart:  rowCount,
		RowEnd:    rowCount + int64(len(records)) - 1,
		RowCount:  len(records),
		Status:    types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
		ByteSize:  written, // PERF-6: the manifest records the size; planning asks the tier for nothing
	}
	if err := e.manifest.InsertBlock(ctx, block); err != nil {
		return nil, fmt.Errorf("register block: %w", err)
	}

	// The in-memory head (PERF-3) advances on every committed block.
	// The seal path did this from the start; this path did not, so on a
	// WAL-disabled engine the head seeded by the first read never moved and
	// every later read at that head answered no rows and has_more false
	// (found building RFC-0025's stream). Members run with the WAL on and
	// were not affected; the library's default configuration was.
	e.addSealedBlock(namespace, block.RowEnd, block.ByteSize)

	e.indexOnAppend(ctx, namespace, block.RowStart, records)
	e.indexOnSeal(ctx, namespace, block.RowStart, block.RowEnd)

	e.logger.Debug("appended block",
		"namespace", namespace,
		"block_id", blockID,
		"rows", len(records),
		"row_range", fmt.Sprintf("[%d, %d]", block.RowStart, block.RowEnd),
	)

	return &types.AppendResult{
		Namespace: namespace,
		RowStart:  block.RowStart,
		RowEnd:    block.RowEnd,
		RowCount:  len(records),
		BlockID:   blockID,
	}, nil
}
