// End-to-end integration test: append → read → compact (offload to S3) → read again.
// Run with: go test -tags=integration ./pkg/storage/ -v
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

	aws "github.com/aws/aws-sdk-go-v2/aws"
)

func newIntegrationEngine(t *testing.T) *Engine {
	t.Helper()

	accessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	secretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	endpoint := os.Getenv("AWS_ENDPOINT_URL")
	bucket := os.Getenv("AWS_BUCKET_NAME")

	if accessKey == "" || secretKey == "" || endpoint == "" || bucket == "" {
		t.Skip("Integration test requires AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_ENDPOINT_URL, AWS_BUCKET_NAME")
	}

	dir, err := os.MkdirTemp("", "statefs-integ-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.Compaction.MinBlocksToCompact = 3
	cfg.Compaction.OffloadToS3 = true
	cfg.Compaction.TombstoneTTL = 0 // Immediate cleanup for tests.

	engine, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	// Configure S3 tier.
	s3Client := s3.New(s3.Options{
		UsePathStyle: true, // path-style for MinIO / custom S3 endpoints
		Region:       "us-east-1",
		BaseEndpoint: &endpoint,
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
	})

	prefix := fmt.Sprintf("statefs-test/%d/", time.Now().UnixNano())
	s3Tier := tier.NewS3Storage(tier.S3Config{
		Client: s3Client,
		Bucket: bucket,
		Prefix: prefix,
	})

	engine.WithS3(s3Tier)

	// Cleanup S3 objects after test.
	t.Cleanup(func() {
		engine.Close()
		cleanupS3(s3Client, bucket, prefix)
	})

	return engine
}

func TestIntegrationAppendReadCompact(t *testing.T) {
	engine := newIntegrationEngine(t)
	ctx := context.Background()

	// Append 5 small blocks.
	for i := 0; i < 5; i++ {
		records := []types.Record{
			{"user": fmt.Sprintf("user_%d", i), "score": int64(i * 10)},
			{"user": fmt.Sprintf("user_%d_b", i), "score": int64(i*10 + 5)},
		}
		result, err := engine.Append(ctx, "scores", records)
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		t.Logf("appended block %s: rows [%d, %d]", result.BlockID, result.RowStart, result.RowEnd)
	}

	// Read all 10 records.
	readResult, err := engine.Read(ctx, "scores", 0, 100)
	if err != nil {
		t.Fatalf("read before compaction: %v", err)
	}
	if len(readResult.Records) != 10 {
		t.Fatalf("expected 10 records, got %d", len(readResult.Records))
	}
	t.Logf("read %d records before compaction", len(readResult.Records))

	// Verify first and last record.
	if readResult.Records[0]["user"] != "user_0" {
		t.Errorf("first record: expected 'user_0', got '%v'", readResult.Records[0]["user"])
	}
	if readResult.Records[9]["user"] != "user_4_b" {
		t.Errorf("last record: expected 'user_4_b', got '%v'", readResult.Records[9]["user"])
	}

	// Check schema.
	schema, err := engine.Schema(ctx, "scores")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	t.Logf("schema: %d columns", len(schema.Columns))
	for _, col := range schema.Columns {
		t.Logf("  %s (%s, nullable=%v)", col.Name, col.Type, col.Nullable)
	}

	// Compact — should merge local blocks and offload to S3.
	if err := engine.Compact(ctx, "scores"); err != nil {
		t.Fatalf("compact: %v", err)
	}
	t.Log("compaction complete (offloaded to S3)")

	// Read again — data should now come from S3 via cache/tier.
	readResult2, err := engine.Read(ctx, "scores", 0, 100)
	if err != nil {
		t.Fatalf("read after compaction: %v", err)
	}
	if len(readResult2.Records) != 10 {
		t.Fatalf("expected 10 records after compaction, got %d", len(readResult2.Records))
	}
	t.Logf("read %d records after compaction (from S3)", len(readResult2.Records))

	// Verify data integrity after compaction.
	if readResult2.Records[0]["user"] != "user_0" {
		t.Errorf("post-compact first record: expected 'user_0', got '%v'", readResult2.Records[0]["user"])
	}
	if readResult2.Records[9]["user"] != "user_4_b" {
		t.Errorf("post-compact last record: expected 'user_4_b', got '%v'", readResult2.Records[9]["user"])
	}

	// Test pagination after compaction.
	page1, err := engine.Read(ctx, "scores", 0, 3)
	if err != nil {
		t.Fatalf("paginated read: %v", err)
	}
	if len(page1.Records) != 3 {
		t.Fatalf("page 1: expected 3, got %d", len(page1.Records))
	}
	if !page1.HasMore {
		t.Error("page 1 should have more")
	}
	t.Logf("page 1: %d records, next_offset=%d", len(page1.Records), page1.NextOffset)

	page2, err := engine.Read(ctx, "scores", page1.NextOffset, 3)
	if err != nil {
		t.Fatalf("page 2 read: %v", err)
	}
	if len(page2.Records) != 3 {
		t.Fatalf("page 2: expected 3, got %d", len(page2.Records))
	}
	t.Logf("page 2: %d records, next_offset=%d", len(page2.Records), page2.NextOffset)
}

func TestIntegrationAppendAfterCompaction(t *testing.T) {
	engine := newIntegrationEngine(t)
	ctx := context.Background()

	// Append initial data.
	for i := 0; i < 4; i++ {
		engine.Append(ctx, "events", []types.Record{
			{"type": "click", "page": fmt.Sprintf("/page_%d", i)},
		})
	}

	// Compact to S3.
	if err := engine.Compact(ctx, "events"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// Append more data after compaction (goes to local disk).
	engine.Append(ctx, "events", []types.Record{
		{"type": "signup", "page": "/register", "plan": "pro"},
	})

	// Read all — should merge S3 compacted block + new local block.
	result, err := engine.Read(ctx, "events", 0, 100)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(result.Records) != 5 {
		t.Fatalf("expected 5 records, got %d", len(result.Records))
	}

	// Last record should be the post-compaction append.
	last := result.Records[4]
	if last["type"] != "signup" {
		t.Errorf("expected 'signup', got '%v'", last["type"])
	}
	if last["plan"] != "pro" {
		t.Errorf("expected 'pro', got '%v'", last["plan"])
	}
	t.Logf("successfully read %d records across S3 + local tiers", len(result.Records))
}

func cleanupS3(client *s3.Client, bucket, prefix string) {
	ctx := context.Background()
	resp, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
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
}
