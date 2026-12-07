package tier

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// S3Options is the plain-values shape of an S3 tier — what a deployment
// hands a member (env / chart values) rather than a built SDK client.
// Endpoint empty = AWS proper; set for MinIO, DigitalOcean Spaces, R2…
// Static keys empty = the SDK's default credential chain (IAM role, env).
type S3Options struct {
	Bucket    string
	Prefix    string // key prefix for every object this tier writes
	Endpoint  string // https://<region>.digitaloceanspaces.com, http://minio:9000
	Region    string // default us-east-1 (what S3-compatibles expect)
	AccessKey string
	SecretKey string
	PathStyle bool // bucket in the path, not the host (MinIO; most compatibles)
}

// OpenS3 builds the tier and PROVES the bucket is reachable (HeadBucket),
// so a member with a wrong endpoint or key fails at boot, not at its
// first compaction an hour later.
func OpenS3(ctx context.Context, o S3Options) (*S3Storage, error) {
	if o.Bucket == "" {
		return nil, fmt.Errorf("s3: bucket is required")
	}

	region := o.Region
	if region == "" {
		region = "us-east-1"
	}

	opts := s3.Options{Region: region, UsePathStyle: o.PathStyle}
	if o.Endpoint != "" {
		opts.BaseEndpoint = aws.String(strings.TrimRight(o.Endpoint, "/"))
	}

	if o.AccessKey != "" || o.SecretKey != "" {
		opts.Credentials = credentials.NewStaticCredentialsProvider(o.AccessKey, o.SecretKey, "")
	}

	client := s3.New(opts)
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(o.Bucket)}); err != nil {
		// Diagnostics name what was used, never the secret itself.
		return nil, fmt.Errorf("s3: bucket %q not reachable at %q (region %q, path-style %v, access key len %d, secret len %d): %w",
			o.Bucket, o.Endpoint, region, o.PathStyle, len(o.AccessKey), len(o.SecretKey), err)
	}

	return NewS3Storage(S3Config{Client: client, Bucket: o.Bucket, Prefix: o.Prefix}), nil
}
