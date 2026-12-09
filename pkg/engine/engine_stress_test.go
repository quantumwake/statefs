// Stress test: tens of thousands of rows across multiple namespaces,
// multiple append batches, compaction cycles, cross-tier reads, and pagination.
// Run with: go test -tags=integration ./pkg/storage/ -run TestStress -v -timeout=5m
//go:build integration

package engine

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"

	aws "github.com/aws/aws-sdk-go-v2/aws"
)

func stressCSVPath() string {
	p := os.Getenv("BENCH_CSV")
	if p == "" {
		return "bench-results/stress.csv"
	}
	return p
}

func newStressEngine(t *testing.T) *Engine {
	t.Helper()

	accessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	secretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	endpoint := os.Getenv("AWS_ENDPOINT_URL")
	bucket := os.Getenv("AWS_BUCKET_NAME")

	if accessKey == "" || secretKey == "" || endpoint == "" || bucket == "" {
		t.Skip("Stress test requires AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_ENDPOINT_URL, AWS_BUCKET_NAME")
	}

	dir, err := os.MkdirTemp("", "statefs-stress-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.Compaction.MinBlocksToCompact = 5
	cfg.Compaction.MaxRowsPerFile = 5000
	cfg.Compaction.OffloadToS3 = true
	cfg.Compaction.TombstoneTTL = 0
	cfg.MemCacheMaxSize = 50

	engine, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	s3Client := s3.New(s3.Options{
		UsePathStyle: true, // path-style for MinIO / custom S3 endpoints
		Region:       "us-east-1",
		BaseEndpoint: &endpoint,
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
	})

	prefix := fmt.Sprintf("statefs-stress/%d/", time.Now().UnixNano())
	s3Tier := tier.NewS3Storage(tier.S3Config{
		Client: s3Client,
		Bucket: bucket,
		Prefix: prefix,
	})
	engine.WithS3(s3Tier)

	t.Cleanup(func() {
		engine.Close()
		cleanupS3Recursive(s3Client, bucket, prefix)
	})

	return engine
}

// TestStressMultiNamespaceBulkLoad writes 50,000 total rows across 5 namespaces,
// compacts, then verifies every single record is readable and correct.
func TestStressMultiNamespaceBulkLoad(t *testing.T) {
	engine := newStressEngine(t)
	ctx := context.Background()

	report := newBenchReport()

	namespaces := []string{"users", "events", "metrics", "logs", "transactions"}
	rowsPerNamespace := 10_000
	batchSize := 250

	// Track what we wrote so we can verify on read.
	type expectedRow struct {
		namespace string
		index     int
		id        string
	}
	expected := make(map[string][]expectedRow)

	t.Log("--- Phase 1: Bulk append ---")

	for _, ns := range namespaces {
		var rows []expectedRow
		totalAppended := 0
		window := 0

		for batch := 0; totalAppended < rowsPerNamespace; batch++ {
			remaining := rowsPerNamespace - totalAppended
			size := batchSize
			if size > remaining {
				size = remaining
			}

			records := make([]types.Record, size)
			for i := 0; i < size; i++ {
				idx := totalAppended + i
				id := fmt.Sprintf("%s_%06d", ns, idx)
				records[i] = types.Record{
					"id":        id,
					"namespace": ns,
					"index":     int64(idx),
					"value":     fmt.Sprintf("data_for_%s_%d", ns, idx),
					"score":     float64(idx) * 1.5,
					"active":    idx%2 == 0,
				}
				rows = append(rows, expectedRow{ns, idx, id})
			}

			windowStart := time.Now()
			result, err := engine.Append(ctx, ns, records)
			if err != nil {
				t.Fatalf("append %s batch %d: %v", ns, batch, err)
			}
			totalAppended += result.RowCount
			window++
			report.Record("TestStressMultiNamespaceBulkLoad", "write", ns, window, size, totalAppended, time.Since(windowStart))
		}

		expected[ns] = rows
		t.Logf("  %s: appended %d rows in %d batches", ns, totalAppended, (totalAppended+batchSize-1)/batchSize)
	}

	// Verify row counts before compaction.
	t.Log("--- Phase 2: Verify counts before compaction ---")
	for _, ns := range namespaces {
		result, err := engine.Read(ctx, ns, 0, 1)
		if err != nil {
			t.Fatalf("read %s: %v", ns, err)
		}
		if result.TotalRows != int64(rowsPerNamespace) {
			t.Fatalf("%s: expected %d total rows, got %d", ns, rowsPerNamespace, result.TotalRows)
		}
		t.Logf("  %s: %d total rows confirmed", ns, result.TotalRows)
	}

	// Compact all namespaces.
	t.Log("--- Phase 3: Compact all namespaces (offload to S3) ---")
	for _, ns := range namespaces {
		if err := engine.Compact(ctx, ns); err != nil {
			t.Fatalf("compact %s: %v", ns, err)
		}
		t.Logf("  %s: compacted", ns)
	}

	// Full scan every namespace and verify every record.
	t.Log("--- Phase 4: Full scan and verify after compaction ---")
	for _, ns := range namespaces {
		rows := expected[ns]
		pageSize := int64(500)
		offset := int64(0)
		verified := 0

		for {
			result, err := engine.Read(ctx, ns, offset, pageSize)
			if err != nil {
				t.Fatalf("read %s at offset %d: %v", ns, offset, err)
			}

			for _, rec := range result.Records {
				if verified >= len(rows) {
					t.Fatalf("%s: got more records than expected (%d)", ns, len(rows))
				}

				exp := rows[verified]
				if rec["id"] != exp.id {
					t.Fatalf("%s row %d: expected id '%s', got '%v'", ns, verified, exp.id, rec["id"])
				}
				if rec["index"] != int64(exp.index) {
					t.Fatalf("%s row %d: expected index %d, got '%v'", ns, verified, exp.index, rec["index"])
				}
				if rec["namespace"] != ns {
					t.Fatalf("%s row %d: expected namespace '%s', got '%v'", ns, verified, ns, rec["namespace"])
				}
				expectedScore := float64(exp.index) * 1.5
				if rec["score"] != expectedScore {
					t.Fatalf("%s row %d: expected score %f, got '%v'", ns, verified, expectedScore, rec["score"])
				}
				expectedActive := exp.index%2 == 0
				if rec["active"] != expectedActive {
					t.Fatalf("%s row %d: expected active=%v, got '%v'", ns, verified, expectedActive, rec["active"])
				}

				verified++
			}

			if !result.HasMore {
				break
			}
			offset = result.NextOffset
		}

		if verified != len(rows) {
			t.Fatalf("%s: verified %d rows, expected %d", ns, verified, len(rows))
		}
		t.Logf("  %s: all %d rows verified", ns, verified)
	}

	t.Logf("Total: %d rows across %d namespaces verified", rowsPerNamespace*len(namespaces), len(namespaces))

	report.WriteCSV(t, stressCSVPath())
}

// TestStressAppendCompactAppendCycle simulates a realistic consumer pattern:
// continuous appends with periodic compaction, then full verification.
func TestStressAppendCompactAppendCycle(t *testing.T) {
	engine := newStressEngine(t)
	ctx := context.Background()

	report := newBenchReport()

	ns := "streaming_events"
	totalRows := 15_000
	batchSize := 100
	compactEvery := 2000 // compact every N rows

	t.Log("--- Simulating streaming consumer with periodic compaction ---")

	appended := 0
	compactions := 0
	window := 0

	for appended < totalRows {
		remaining := totalRows - appended
		size := batchSize
		if size > remaining {
			size = remaining
		}

		records := make([]types.Record, size)
		for i := 0; i < size; i++ {
			idx := appended + i
			records[i] = types.Record{
				"event_id":  fmt.Sprintf("evt_%08d", idx),
				"timestamp": int64(1700000000 + idx),
				"type":      []string{"click", "view", "scroll", "submit", "hover"}[idx%5],
				"user_id":   fmt.Sprintf("user_%04d", idx%500),
				"page":      fmt.Sprintf("/page/%d", idx%50),
				"duration":  float64(idx%1000) * 0.1,
			}
		}

		windowStart := time.Now()
		_, err := engine.Append(ctx, ns, records)
		if err != nil {
			t.Fatalf("append at row %d: %v", appended, err)
		}
		appended += size
		window++
		report.Record("TestStressAppendCompactAppendCycle", "write", ns, window, size, appended, time.Since(windowStart))

		// Periodic compaction.
		if appended%compactEvery == 0 {
			if err := engine.Compact(ctx, ns); err != nil {
				t.Fatalf("compact at row %d: %v", appended, err)
			}
			compactions++
			t.Logf("  appended %d rows, compaction #%d done", appended, compactions)
		}
	}

	// Final compaction.
	if err := engine.Compact(ctx, ns); err != nil {
		t.Fatalf("final compact: %v", err)
	}
	compactions++
	t.Logf("  final compaction #%d done, total %d rows", compactions, appended)

	// Verify total count.
	result, err := engine.Read(ctx, ns, 0, 1)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if result.TotalRows != int64(totalRows) {
		t.Fatalf("expected %d total rows, got %d", totalRows, result.TotalRows)
	}

	// Full scan and verify ordering + data integrity.
	t.Log("--- Full scan verification ---")
	offset := int64(0)
	pageSize := int64(1000)
	verified := 0

	for {
		result, err := engine.Read(ctx, ns, offset, pageSize)
		if err != nil {
			t.Fatalf("read at offset %d: %v", offset, err)
		}

		for _, rec := range result.Records {
			expectedID := fmt.Sprintf("evt_%08d", verified)
			if rec["event_id"] != expectedID {
				t.Fatalf("row %d: expected event_id '%s', got '%v'", verified, expectedID, rec["event_id"])
			}

			expectedTS := int64(1700000000 + verified)
			if rec["timestamp"] != expectedTS {
				t.Fatalf("row %d: expected timestamp %d, got '%v'", verified, expectedTS, rec["timestamp"])
			}

			expectedTypes := []string{"click", "view", "scroll", "submit", "hover"}
			if rec["type"] != expectedTypes[verified%5] {
				t.Fatalf("row %d: expected type '%s', got '%v'", verified, expectedTypes[verified%5], rec["type"])
			}

			verified++
		}

		if !result.HasMore {
			break
		}
		offset = result.NextOffset
	}

	if verified != totalRows {
		t.Fatalf("verified %d rows, expected %d", verified, totalRows)
	}
	t.Logf("Verified all %d rows after %d compaction cycles", verified, compactions)

	report.WriteCSV(t, stressCSVPath())
}

// TestStressRandomPagination writes data, compacts, then does random offset/limit reads
// to stress the cross-block pagination logic.
func TestStressRandomPagination(t *testing.T) {
	engine := newStressEngine(t)
	ctx := context.Background()

	ns := "random_access"
	totalRows := 5000
	batchSize := 200

	// Write data.
	appended := 0
	for appended < totalRows {
		remaining := totalRows - appended
		size := batchSize
		if size > remaining {
			size = remaining
		}

		records := make([]types.Record, size)
		for i := 0; i < size; i++ {
			records[i] = types.Record{
				"seq": int64(appended + i),
			}
		}
		engine.Append(ctx, ns, records)
		appended += size
	}

	// Compact.
	engine.Compact(ctx, ns)
	t.Logf("Wrote and compacted %d rows", totalRows)

	// Random reads.
	rng := rand.New(rand.NewSource(42))
	iterations := 100

	for i := 0; i < iterations; i++ {
		offset := int64(rng.Intn(totalRows))
		limit := int64(rng.Intn(500) + 1)

		result, err := engine.Read(ctx, ns, offset, limit)
		if err != nil {
			t.Fatalf("read offset=%d limit=%d: %v", offset, limit, err)
		}

		expectedCount := int(limit)
		if int64(totalRows)-offset < limit {
			expectedCount = int(int64(totalRows) - offset)
		}

		if len(result.Records) != expectedCount {
			t.Fatalf("offset=%d limit=%d: expected %d records, got %d",
				offset, limit, expectedCount, len(result.Records))
		}

		// Verify first record has correct seq.
		if len(result.Records) > 0 {
			if result.Records[0]["seq"] != offset {
				t.Fatalf("offset=%d: expected seq=%d, got '%v'",
					offset, offset, result.Records[0]["seq"])
			}
		}

		// Verify last record.
		if len(result.Records) > 1 {
			lastIdx := len(result.Records) - 1
			expectedLast := offset + int64(lastIdx)
			if result.Records[lastIdx]["seq"] != expectedLast {
				t.Fatalf("offset=%d: last record expected seq=%d, got '%v'",
					offset, expectedLast, result.Records[lastIdx]["seq"])
			}
		}
	}

	t.Logf("Passed %d random pagination reads", iterations)
}

// TestStressConcurrentNamespaces writes to multiple namespaces concurrently,
// then verifies all data is intact.
func TestStressConcurrentNamespaces(t *testing.T) {
	engine := newStressEngine(t)
	ctx := context.Background()

	namespaces := 10
	rowsPerNamespace := 2000
	batchSize := 100

	t.Logf("--- Concurrent writes: %d namespaces x %d rows ---", namespaces, rowsPerNamespace)

	var wg sync.WaitGroup
	errors := make(chan error, namespaces)

	for n := 0; n < namespaces; n++ {
		wg.Add(1)
		go func(nsIdx int) {
			defer wg.Done()
			ns := fmt.Sprintf("concurrent_ns_%02d", nsIdx)
			appended := 0

			for appended < rowsPerNamespace {
				remaining := rowsPerNamespace - appended
				size := batchSize
				if size > remaining {
					size = remaining
				}

				records := make([]types.Record, size)
				for i := 0; i < size; i++ {
					records[i] = types.Record{
						"ns":  ns,
						"seq": int64(appended + i),
						"val": fmt.Sprintf("%s_%d", ns, appended+i),
					}
				}

				if _, err := engine.Append(ctx, ns, records); err != nil {
					errors <- fmt.Errorf("append %s at %d: %w", ns, appended, err)
					return
				}
				appended += size
			}
		}(n)
	}

	wg.Wait()
	close(errors)

	for err := range errors {
		t.Fatalf("concurrent write error: %v", err)
	}

	// Verify each namespace independently.
	t.Log("--- Verifying all namespaces ---")
	for n := 0; n < namespaces; n++ {
		ns := fmt.Sprintf("concurrent_ns_%02d", n)

		result, err := engine.Read(ctx, ns, 0, 1)
		if err != nil {
			t.Fatalf("read %s count: %v", ns, err)
		}
		if result.TotalRows != int64(rowsPerNamespace) {
			t.Fatalf("%s: expected %d rows, got %d", ns, rowsPerNamespace, result.TotalRows)
		}

		// Spot check: read first and last page.
		first, _ := engine.Read(ctx, ns, 0, 10)
		if first.Records[0]["seq"] != int64(0) {
			t.Fatalf("%s: first record seq should be 0, got %v", ns, first.Records[0]["seq"])
		}

		last, _ := engine.Read(ctx, ns, int64(rowsPerNamespace-10), 10)
		if last.Records[9]["seq"] != int64(rowsPerNamespace-1) {
			t.Fatalf("%s: last record seq should be %d, got %v", ns, rowsPerNamespace-1, last.Records[9]["seq"])
		}
	}

	// Compact all, then verify again.
	t.Log("--- Compact all and re-verify ---")
	for n := 0; n < namespaces; n++ {
		ns := fmt.Sprintf("concurrent_ns_%02d", n)
		if err := engine.Compact(ctx, ns); err != nil {
			t.Fatalf("compact %s: %v", ns, err)
		}
	}

	for n := 0; n < namespaces; n++ {
		ns := fmt.Sprintf("concurrent_ns_%02d", n)
		offset := int64(0)
		verified := 0

		for {
			result, err := engine.Read(ctx, ns, offset, 500)
			if err != nil {
				t.Fatalf("post-compact read %s: %v", ns, err)
			}
			for _, rec := range result.Records {
				if rec["seq"] != int64(verified) {
					t.Fatalf("%s post-compact row %d: expected seq=%d, got %v", ns, verified, verified, rec["seq"])
				}
				verified++
			}
			if !result.HasMore {
				break
			}
			offset = result.NextOffset
		}

		if verified != rowsPerNamespace {
			t.Fatalf("%s: verified %d, expected %d", ns, verified, rowsPerNamespace)
		}
	}

	t.Logf("All %d namespaces x %d rows = %d total rows verified (pre and post compaction)",
		namespaces, rowsPerNamespace, namespaces*rowsPerNamespace)
}

// TestStressSparseSchemaEvolution writes records with evolving schemas —
// new columns appear over time, old columns disappear.
func TestStressSparseSchemaEvolution(t *testing.T) {
	engine := newStressEngine(t)
	ctx := context.Background()

	ns := "schema_evolution"
	totalBatches := 50
	rowsPerBatch := 200

	t.Log("--- Writing records with evolving schema ---")

	totalRows := 0
	for batch := 0; batch < totalBatches; batch++ {
		records := make([]types.Record, rowsPerBatch)
		for i := 0; i < rowsPerBatch; i++ {
			idx := totalRows + i
			rec := types.Record{
				"id":    fmt.Sprintf("row_%06d", idx),
				"batch": int64(batch),
			}

			// Core columns always present.
			rec["timestamp"] = int64(1700000000 + idx)

			// Columns that appear in some batches only.
			if batch%2 == 0 {
				rec["even_batch_col"] = fmt.Sprintf("even_%d", idx)
			}
			if batch%3 == 0 {
				rec["triple_col"] = float64(idx) * 3.14
			}
			if batch >= 20 {
				rec["late_col"] = fmt.Sprintf("late_%d", idx)
			}
			if batch < 30 {
				rec["early_col"] = int64(idx * 2)
			}
			// Column that only appears in a narrow range.
			if batch >= 15 && batch < 25 {
				rec["narrow_col"] = true
			}

			records[i] = rec
		}

		if _, err := engine.Append(ctx, ns, records); err != nil {
			t.Fatalf("append batch %d: %v", batch, err)
		}
		totalRows += rowsPerBatch
	}

	t.Logf("Wrote %d rows in %d batches with evolving schema", totalRows, totalBatches)

	// Compact.
	engine.Compact(ctx, ns)
	t.Log("Compacted")

	// Read and verify a sample of records.
	// Check batch 0 (should have even_batch_col, triple_col, early_col, no late_col, no narrow_col).
	r, _ := engine.Read(ctx, ns, 0, 5)
	rec := r.Records[0]
	if rec["id"] != "row_000000" {
		t.Fatalf("expected row_000000, got %v", rec["id"])
	}
	if _, ok := rec["even_batch_col"]; !ok {
		t.Error("batch 0: should have even_batch_col")
	}
	if _, ok := rec["triple_col"]; !ok {
		t.Error("batch 0: should have triple_col")
	}
	if _, ok := rec["early_col"]; !ok {
		t.Error("batch 0: should have early_col")
	}
	if _, ok := rec["late_col"]; ok {
		t.Error("batch 0: should NOT have late_col")
	}

	// Check batch 25 (should have late_col, no narrow_col since batch 25 is outside [15,25)).
	offset25 := int64(25 * rowsPerBatch)
	r25, _ := engine.Read(ctx, ns, offset25, 5)
	rec25 := r25.Records[0]
	if _, ok := rec25["late_col"]; !ok {
		t.Error("batch 25: should have late_col")
	}
	if _, ok := rec25["narrow_col"]; ok {
		t.Error("batch 25: should NOT have narrow_col")
	}

	// Check batch 20 (should have narrow_col AND late_col).
	offset20 := int64(20 * rowsPerBatch)
	r20, _ := engine.Read(ctx, ns, offset20, 5)
	rec20 := r20.Records[0]
	if _, ok := rec20["narrow_col"]; !ok {
		t.Error("batch 20: should have narrow_col")
	}
	if _, ok := rec20["late_col"]; !ok {
		t.Error("batch 20: should have late_col")
	}

	// Verify total rows.
	rAll, _ := engine.Read(ctx, ns, 0, 1)
	if rAll.TotalRows != int64(totalRows) {
		t.Fatalf("expected %d total rows, got %d", totalRows, rAll.TotalRows)
	}

	// Schema should contain the union of all columns.
	schema, _ := engine.Schema(ctx, ns)
	t.Logf("Schema has %d columns:", len(schema.Columns))
	for _, col := range schema.Columns {
		t.Logf("  %s (%s)", col.Name, col.Type)
	}

	t.Logf("Schema evolution test passed: %d rows, sparse columns verified", totalRows)
}

func cleanupS3Recursive(client *s3.Client, bucket, prefix string) {
	ctx := context.Background()
	var continuationToken *string

	for {
		resp, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(bucket),
			Prefix:            aws.String(prefix),
			ContinuationToken: continuationToken,
		})
		if err != nil {
			return
		}
		for _, obj := range resp.Contents {
			client.DeleteObject(ctx, &s3.DeleteObjectInput{
				Bucket: aws.String(bucket),
				Key:    obj.Key,
			})
		}
		if !aws.ToBool(resp.IsTruncated) {
			break
		}
		continuationToken = resp.NextContinuationToken
	}
}
