//go:build integration

// Network-bound performance benchmarks against a real S3 API (MinIO in CI / local
// docker; a real S3 cluster for the eventual live test). Run via `make perftest-s3`,
// which starts MinIO and sets AWS_*. These numbers are dominated by network RTT and
// bandwidth and so are ENVIRONMENT-specific — MinIO-on-localhost is not realistic
// wide-area latency; treat the serial-vs-parallel RATIO as the portable signal.

package engine

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	aws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"
)

// benchS3Engine builds an engine whose S3 tier points at the configured endpoint
// (MinIO), with the disk cache DISABLED so every MaterializeLocal re-fetches the
// blocks from S3 (always cold) — the condition this benchmark measures.
func benchS3Engine(b *testing.B, concurrency int) (*Engine, types.TierStorage, func()) {
	b.Helper()
	accessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	secretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	endpoint := os.Getenv("AWS_ENDPOINT_URL")
	bucket := os.Getenv("AWS_BUCKET_NAME")
	if accessKey == "" || secretKey == "" || endpoint == "" || bucket == "" {
		b.Skip("S3 benchmark requires AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_ENDPOINT_URL, AWS_BUCKET_NAME (see `make perftest-s3`)")
	}

	dir, err := os.MkdirTemp("", "statefs-s3bench-*")
	if err != nil {
		b.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.DiskCacheDisabled = true // force every materialize to re-fetch from S3 (cold)
	cfg.MaterializePrefetchConcurrency = concurrency

	e, err := NewEngine(cfg, testLogger())
	if err != nil {
		b.Fatal(err)
	}

	s3Client := s3.New(s3.Options{
		UsePathStyle: true,
		Region:       "us-east-1",
		BaseEndpoint: &endpoint,
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
	})
	prefix := fmt.Sprintf("statefs-bench/%d/", time.Now().UnixNano())
	s3Tier := tier.NewS3Storage(tier.S3Config{Client: s3Client, Bucket: bucket, Prefix: prefix})
	e.WithS3(s3Tier)
	_ = aws.String // keep the aws import referenced if unused elsewhere

	cleanup := func() {
		e.Close()
		os.RemoveAll(dir)
	}
	return e, s3Tier, cleanup
}

// BenchmarkS3ColdPrefetch measures MaterializeLocal staging N cold blocks from a
// real S3 endpoint, serial vs bounded-parallel. The parallel/serial ratio shows
// the prefetch win under real (not modeled) per-object GET latency. Block size is
// non-trivial so bandwidth participates alongside RTT.
func BenchmarkS3ColdPrefetch(b *testing.B) {
	const nBlocks = 8
	blockBytes := make([]byte, 256*1024) // 256 KiB/block
	for _, c := range []struct {
		name string
		conc int
	}{
		{"serial", 1},
		{"parallel", nBlocks},
	} {
		b.Run(c.name, func(b *testing.B) {
			e, s3Tier, cleanup := benchS3Engine(b, c.conc)
			defer cleanup()
			ctx := context.Background()
			for k := 0; k < nBlocks; k++ {
				seedS3Block(b, e, s3Tier, "ns", fmt.Sprintf("blk%02d", k), k, blockBytes)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, done, err := e.MaterializeLocal(ctx, "ns")
				if err != nil {
					b.Fatal(err)
				}
				_ = done()
			}
			b.StopTimer()
			b.ReportMetric(nBlocks, "blocks/op")
		})
	}
}
