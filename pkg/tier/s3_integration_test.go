// Integration tests for S3 tier storage against DigitalOcean Spaces.
// Requires environment variables: AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_ENDPOINT_URL, AWS_BUCKET_NAME.
// Run with: go test -tags=integration ./pkg/tier/ -v
//go:build integration

package tier

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func newS3TestClient(t *testing.T) (*S3Storage, string) {
	t.Helper()

	accessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	secretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	endpoint := os.Getenv("AWS_ENDPOINT_URL")
	bucket := os.Getenv("AWS_BUCKET_NAME")

	if accessKey == "" || secretKey == "" || endpoint == "" || bucket == "" {
		t.Skip("S3 integration test requires AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_ENDPOINT_URL, AWS_BUCKET_NAME")
	}

	client := s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: &endpoint,
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
	})

	// Use a unique prefix per test run to avoid collisions.
	prefix := fmt.Sprintf("statefs-test/%d/", time.Now().UnixNano())

	storage := NewS3Storage(S3Config{
		Client: client,
		Bucket: bucket,
		Prefix: prefix,
	})

	// Cleanup after test.
	t.Cleanup(func() {
		cleanupS3Prefix(client, bucket, prefix)
	})

	return storage, prefix
}

func TestS3RoundTrip(t *testing.T) {
	s3s, _ := newS3TestClient(t)
	ctx := context.Background()
	data := []byte("hello statefs from s3")

	// Write.
	n, err := s3s.Write(ctx, "test/block1.parquet", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if n != int64(len(data)) {
		t.Errorf("expected %d bytes, wrote %d", len(data), n)
	}

	// Exists.
	exists, err := s3s.Exists(ctx, "test/block1.parquet")
	if err != nil {
		t.Fatalf("exists: %v", err)
	}
	if !exists {
		t.Fatal("expected object to exist")
	}

	// Read.
	rc, err := s3s.Read(ctx, "test/block1.parquet")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	defer rc.Close()
	got, _ := io.ReadAll(rc)
	if !bytes.Equal(got, data) {
		t.Errorf("expected '%s', got '%s'", data, got)
	}

	// Delete.
	if err := s3s.Delete(ctx, "test/block1.parquet"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	exists, _ = s3s.Exists(ctx, "test/block1.parquet")
	if exists {
		t.Fatal("object should be deleted")
	}
}

func TestS3LargeBlock(t *testing.T) {
	s3s, _ := newS3TestClient(t)
	ctx := context.Background()

	// Write a 1MB block.
	data := make([]byte, 1<<20)
	for i := range data {
		data[i] = byte(i % 256)
	}

	n, err := s3s.Write(ctx, "large/block.parquet", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("write large: %v", err)
	}
	if n != int64(len(data)) {
		t.Errorf("expected %d bytes, wrote %d", len(data), n)
	}

	rc, err := s3s.Read(ctx, "large/block.parquet")
	if err != nil {
		t.Fatalf("read large: %v", err)
	}
	defer rc.Close()
	got, _ := io.ReadAll(rc)
	if !bytes.Equal(got, data) {
		t.Error("large block data mismatch")
	}
}

func TestS3NonExistent(t *testing.T) {
	s3s, _ := newS3TestClient(t)
	ctx := context.Background()

	exists, err := s3s.Exists(ctx, "does/not/exist.parquet")
	if err != nil {
		t.Fatalf("exists: %v", err)
	}
	if exists {
		t.Fatal("should not exist")
	}

	_, err = s3s.Read(ctx, "does/not/exist.parquet")
	if err == nil {
		t.Fatal("expected error reading non-existent object")
	}
}

func TestS3MultipleObjects(t *testing.T) {
	s3s, _ := newS3TestClient(t)
	ctx := context.Background()

	// Write several objects.
	for i := 0; i < 5; i++ {
		path := fmt.Sprintf("ns1/blocks/block_%d.parquet", i)
		data := []byte(fmt.Sprintf("block data %d", i))
		if _, err := s3s.Write(ctx, path, bytes.NewReader(data)); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	// Read them back.
	for i := 0; i < 5; i++ {
		path := fmt.Sprintf("ns1/blocks/block_%d.parquet", i)
		rc, err := s3s.Read(ctx, path)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		expected := fmt.Sprintf("block data %d", i)
		if string(got) != expected {
			t.Errorf("block %d: expected '%s', got '%s'", i, expected, got)
		}
	}

	// Delete them all.
	for i := 0; i < 5; i++ {
		path := fmt.Sprintf("ns1/blocks/block_%d.parquet", i)
		if err := s3s.Delete(ctx, path); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
	}
}

// cleanupS3Prefix removes all objects under a prefix (test cleanup).
func cleanupS3Prefix(client *s3.Client, bucket, prefix string) {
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
