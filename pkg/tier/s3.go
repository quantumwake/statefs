package tier

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// S3Storage implements types.TierStorage for S3-compatible object stores.
type S3Storage struct {
	client   *s3.Client
	uploader *manager.Uploader // multipart uploader for streaming Writes
	bucket   string
	prefix   string // optional prefix for all keys (e.g. "statefs/")
}

// S3Config holds configuration for the S3 tier.
type S3Config struct {
	Client *s3.Client // configured AWS SDK v2 client
	Bucket string     // bucket all objects live in
	Prefix string     // optional key prefix applied to every path
}

// NewS3Storage creates a new S3 tier storage.
func NewS3Storage(cfg S3Config) *S3Storage {
	return &S3Storage{
		client:   cfg.Client,
		uploader: manager.NewUploader(cfg.Client),
		bucket:   cfg.Bucket,
		prefix:   cfg.Prefix,
	}
}

// countingReader counts bytes read from the underlying reader so Write can
// report the object size without buffering the whole payload to measure it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// Write streams data to S3 via the multipart Uploader, which consumes the
// reader in bounded parts (default 5MB) rather than buffering the whole object
// in memory. This keeps compaction's offload footprint flat regardless of the
// merged block size — a non-seekable reader (e.g. a pipe from the streaming
// parquet writer) is uploaded part-by-part without an io.ReadAll.
func (s *S3Storage) Write(ctx context.Context, path string, data io.Reader) (int64, error) {
	key := s.fullKey(path)

	cr := &countingReader{r: data}
	_, err := s.uploader.Upload(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
		Body:   cr,
	})
	if err != nil {
		return cr.n, fmt.Errorf("upload object s3://%s/%s: %w", s.bucket, key, err)
	}

	return cr.n, nil
}

// Read opens the object at path via GetObject; the caller must Close the body.
func (s *S3Storage) Read(ctx context.Context, path string) (io.ReadCloser, error) {
	key := s.fullKey(path)

	resp, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("get object s3://%s/%s: %w", s.bucket, key, err)
	}

	return resp.Body, nil
}

// Delete removes the object at path via DeleteObject (deleting a missing key
// succeeds, per S3 semantics).
func (s *S3Storage) Delete(ctx context.Context, path string) error {
	key := s.fullKey(path)

	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("delete object s3://%s/%s: %w", s.bucket, key, err)
	}

	return nil
}

// Copy performs a server-side S3 CopyObject from srcPath to dstPath within the
// same bucket (no download/reupload). Both paths are tier-relative; the tier's
// prefix is applied to each. Implements types.TierCopier.
func (s *S3Storage) Copy(ctx context.Context, srcPath, dstPath string) error {
	srcKey := s.fullKey(srcPath)
	dstKey := s.fullKey(dstPath)

	// CopySource is "bucket/key"; the key portion must be URL-encoded so keys
	// containing special characters (e.g. spaces) are handled by S3, while the
	// path separators between segments stay literal.
	copySource := s.bucket + "/" + encodeS3Key(srcKey)

	_, err := s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String(s.bucket),
		Key:        aws.String(dstKey),
		CopySource: aws.String(copySource),
	})
	if err != nil {
		return fmt.Errorf("copy object s3://%s/%s -> s3://%s/%s: %w", s.bucket, srcKey, s.bucket, dstKey, err)
	}

	return nil
}

// Bucket returns the tier's S3 bucket. Exported so the engine can build a
// cross-tier server-side copy (snapshot) without a download/reupload.
func (s *S3Storage) Bucket() string { return s.bucket }

// FullKey returns the bucket-relative key for a tier-relative path (this tier's
// prefix applied). Exported for the same cross-tier copy.
func (s *S3Storage) FullKey(path string) string { return s.fullKey(path) }

// CopyObjectFrom server-side-copies srcBucket/srcKey (a full, already-prefixed
// key) into this tier at dstPath (this tier's prefix applied), via S3 CopyObject
// — no bytes pass through the client. srcKey is a full key (not tier-relative)
// so the source may live under a different prefix or bucket, which is exactly
// the snapshot case (block tier "statefs/" → snapshot tier "snapshot/").
func (s *S3Storage) CopyObjectFrom(ctx context.Context, srcBucket, srcKey, dstPath string) error {
	dstKey := s.fullKey(dstPath)
	copySource := srcBucket + "/" + encodeS3Key(srcKey)

	_, err := s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String(s.bucket),
		Key:        aws.String(dstKey),
		CopySource: aws.String(copySource),
	})
	if err != nil {
		return fmt.Errorf("copy object s3://%s/%s -> s3://%s/%s: %w", srcBucket, srcKey, s.bucket, dstKey, err)
	}
	return nil
}

// Exists reports whether an object is present at path via HeadObject.
func (s *S3Storage) Exists(ctx context.Context, path string) (bool, error) {
	key := s.fullKey(path)

	_, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		// HeadObject returns an error if the object doesn't exist.
		// We treat any error as "not found" for simplicity.
		return false, nil
	}

	return true, nil
}

// Size returns the object's ContentLength via HeadObject, without reading it.
func (s *S3Storage) Size(ctx context.Context, path string) (int64, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.fullKey(path)),
	})
	if err != nil {
		return 0, fmt.Errorf("head object: %w", err)
	}
	if out.ContentLength == nil {
		return 0, nil
	}
	return *out.ContentLength, nil
}

// fullKey resolves a tier-relative path to a bucket key (prefix applied).
func (s *S3Storage) fullKey(path string) string {
	if s.prefix == "" {
		return path
	}
	return s.prefix + path
}

// encodeS3Key URL-encodes each path segment of an S3 key while keeping the "/"
// separators literal, for use in a CopySource header value.
func encodeS3Key(key string) string {
	segments := strings.Split(key, "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	return strings.Join(segments, "/")
}
