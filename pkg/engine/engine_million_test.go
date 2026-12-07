// 1 million row stress test. Does NOT clean up S3 files so you can inspect them.
// Run with: go test -tags=integration ./pkg/storage/ -run TestMillionRows -v -timeout=30m
//go:build integration

package engine

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"
)

func TestMillionRows(t *testing.T) {
	accessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	secretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	endpoint := os.Getenv("AWS_ENDPOINT_URL")
	bucket := os.Getenv("AWS_BUCKET_NAME")

	if accessKey == "" || secretKey == "" || endpoint == "" || bucket == "" {
		t.Skip("Requires AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_ENDPOINT_URL, AWS_BUCKET_NAME")
	}

	csvPath := os.Getenv("BENCH_CSV")
	if csvPath == "" {
		csvPath = "bench-results/million.csv"
	}

	dir, err := os.MkdirTemp("", "statefs-million-*")
	if err != nil {
		t.Fatal(err)
	}
	// Keep local files too.
	t.Logf("Local data dir: %s", dir)

	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.Compaction.MinBlocksToCompact = 10
	cfg.Compaction.MaxRowsPerFile = 50_000
	cfg.Compaction.OffloadToS3 = true
	cfg.Compaction.TombstoneTTL = 0
	cfg.MemCacheMaxSize = 20

	engine, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer engine.Close()

	s3Client := s3.New(s3.Options{
		UsePathStyle: true, // path-style for MinIO / custom S3 endpoints
		Region:       "us-east-1",
		BaseEndpoint: &endpoint,
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
	})

	// Fixed prefix so you can find it in the bucket.
	s3Prefix := "statefs-million/"
	s3Tier := tier.NewS3Storage(tier.S3Config{
		Client: s3Client,
		Bucket: bucket,
		Prefix: s3Prefix,
	})
	engine.WithS3(s3Tier)

	t.Logf("S3 path: s3://%s/%s", bucket, s3Prefix)
	t.Log("NOTE: S3 files will NOT be deleted after this test")

	ctx := context.Background()
	totalTarget := 20_000_000
	batchSize := 1000
	compactEvery := 50_000
	measureEvery := 10_000 // record a sample every N rows
	namespaces := []string{"state_alpha", "state_beta"}
	rowsPerNS := totalTarget / len(namespaces) // 500K each

	report := newBenchReport()
	start := time.Now()

	// --- Phase 1: Write ---
	t.Logf("--- Phase 1: Writing %d rows per namespace (%d total) ---", rowsPerNS, totalTarget)

	for _, ns := range namespaces {
		nsStart := time.Now()
		appended := 0
		compactions := 0
		window := 0
		windowStart := time.Now()
		windowRows := 0

		for appended < rowsPerNS {
			remaining := rowsPerNS - appended
			size := batchSize
			if size > remaining {
				size = remaining
			}

			records := make([]types.Record, size)
			for i := 0; i < size; i++ {
				idx := appended + i
				records[i] = types.Record{
					"id":         fmt.Sprintf("%s_%07d", ns, idx),
					"seq":        int64(idx),
					"timestamp":  int64(1700000000 + idx),
					"category":   fmt.Sprintf("cat_%03d", idx%100),
					"region":     []string{"us-east", "us-west", "eu-west", "ap-south", "ap-east"}[idx%5],
					"score":      float64(idx%10000) * 0.01,
					"is_active":  idx%3 != 0,
					"user_id":    fmt.Sprintf("user_%05d", idx%10000),
					"session_id": fmt.Sprintf("sess_%06d", idx%50000),
					"payload":    fmt.Sprintf("data_%s_%d_value", ns, idx),
				}
			}

			if _, err := engine.Append(ctx, ns, records); err != nil {
				t.Fatalf("append %s at %d: %v", ns, appended, err)
			}
			appended += size
			windowRows += size

			// Record a sample every measureEvery rows.
			if appended%measureEvery == 0 {
				window++
				report.Record("TestMillionRows", "write", ns, window, windowRows, appended, time.Since(windowStart))
				windowRows = 0
				windowStart = time.Now()
			}

			if appended%compactEvery == 0 {
				if err := engine.Compact(ctx, ns); err != nil {
					t.Fatalf("compact %s at %d: %v", ns, appended, err)
				}
				compactions++
				elapsed := time.Since(nsStart)
				rate := float64(appended) / elapsed.Seconds()
				t.Logf("  %s: %dk rows, compaction #%d, %.0f rows/sec",
					ns, appended/1000, compactions, rate)
			}
		}

		// Final compaction.
		if err := engine.Compact(ctx, ns); err != nil {
			t.Fatalf("final compact %s: %v", ns, err)
		}
		compactions++

		elapsed := time.Since(nsStart)
		rate := float64(appended) / elapsed.Seconds()
		t.Logf("  %s: DONE — %dk rows, %d compactions, %.1fs, %.0f rows/sec",
			ns, appended/1000, compactions, elapsed.Seconds(), rate)
	}

	writeElapsed := time.Since(start)
	t.Logf("Write phase: %d total rows in %.1fs (%.0f rows/sec)",
		totalTarget, writeElapsed.Seconds(), float64(totalTarget)/writeElapsed.Seconds())

	// --- Phase 2: Verify counts ---
	t.Log("--- Phase 2: Verify row counts ---")
	for _, ns := range namespaces {
		r, err := engine.Read(ctx, ns, 0, 1)
		if err != nil {
			t.Fatalf("read %s: %v", ns, err)
		}
		if r.TotalRows != int64(rowsPerNS) {
			t.Fatalf("%s: expected %d rows, got %d", ns, rowsPerNS, r.TotalRows)
		}
		t.Logf("  %s: %d rows confirmed", ns, r.TotalRows)
	}

	// --- Phase 3: Full scan verification ---
	t.Log("--- Phase 3: Full scan and verify every record ---")

	for _, ns := range namespaces {
		scanStart := time.Now()
		offset := int64(0)
		pageSize := int64(5000)
		verified := 0
		window := 0
		windowStart := time.Now()
		windowRows := 0

		for {
			result, err := engine.Read(ctx, ns, offset, pageSize)
			if err != nil {
				t.Fatalf("read %s at offset %d: %v", ns, offset, err)
			}

			for _, rec := range result.Records {
				expectedID := fmt.Sprintf("%s_%07d", ns, verified)
				if rec["id"] != expectedID {
					t.Fatalf("%s row %d: expected id '%s', got '%v'", ns, verified, expectedID, rec["id"])
				}
				if rec["seq"] != int64(verified) {
					t.Fatalf("%s row %d: expected seq=%d, got '%v'", ns, verified, verified, rec["seq"])
				}

				expectedRegion := []string{"us-east", "us-west", "eu-west", "ap-south", "ap-east"}[verified%5]
				if rec["region"] != expectedRegion {
					t.Fatalf("%s row %d: expected region '%s', got '%v'", ns, verified, expectedRegion, rec["region"])
				}

				expectedActive := verified%3 != 0
				if rec["is_active"] != expectedActive {
					t.Fatalf("%s row %d: expected is_active=%v, got '%v'", ns, verified, expectedActive, rec["is_active"])
				}

				verified++
				windowRows++
			}

			// Record a sample every measureEvery rows.
			if verified%measureEvery == 0 && verified > 0 {
				window++
				report.Record("TestMillionRows", "scan", ns, window, windowRows, verified, time.Since(windowStart))
				windowRows = 0
				windowStart = time.Now()
			}

			if verified%100_000 == 0 && verified > 0 {
				elapsed := time.Since(scanStart)
				rate := float64(verified) / elapsed.Seconds()
				t.Logf("  %s: verified %dk rows, %.0f rows/sec", ns, verified/1000, rate)
			}

			if !result.HasMore {
				break
			}
			offset = result.NextOffset
		}

		if verified != rowsPerNS {
			t.Fatalf("%s: verified %d, expected %d", ns, verified, rowsPerNS)
		}

		scanElapsed := time.Since(scanStart)
		scanRate := float64(verified) / scanElapsed.Seconds()
		t.Logf("  %s: all %dk rows verified in %.1fs (%.0f rows/sec)",
			ns, verified/1000, scanElapsed.Seconds(), scanRate)
	}

	// --- Phase 4: Schema ---
	t.Log("--- Phase 4: Schema ---")
	for _, ns := range namespaces {
		schema, _ := engine.Schema(ctx, ns)
		t.Logf("  %s: %d columns", ns, len(schema.Columns))
		for _, col := range schema.Columns {
			t.Logf("    %s (%s)", col.Name, col.Type)
		}
	}

	totalElapsed := time.Since(start)
	t.Logf("=== DONE: %d rows written, compacted to S3, and verified in %.1fs ===",
		totalTarget, totalElapsed.Seconds())
	t.Logf("S3 files preserved at: s3://%s/%s", bucket, s3Prefix)

	// Write CSV report.
	report.WriteCSV(t, csvPath)
}
