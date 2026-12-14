package recording

import (
	"context"
	"errors"
	"io"
	"time"
)

// DefaultPresignTTL is the validity of a presigned recording URL (ADR 0006).
const DefaultPresignTTL = 5 * time.Minute

// Location is where an object lives. Buckets are per consumer and so are regions.
type Location struct {
	Region, Bucket, Key string
}

// Object is an object to store.
type Object struct {
	Location
	ContentType string
	Size        int64
	// SHA256 is the lower-case hex SHA-256 of the body; the store has it checked by the
	// server.
	SHA256 string
	// BucketOwner is the AWS account id expected to own Bucket, as stored with the
	// recording ("": no expectation). nil: not known (an item spooled before owners were
	// stored); S3Store then uses its owner table for the bucket.
	BucketOwner *string
}

// ObjectStore stores recordings and presigns downloads. S3Store is the production
// implementation; MemStore is a fake for tests.
type ObjectStore interface {
	// Put stores body (Size bytes) under obj. It is idempotent: retrying a Put after an
	// ambiguous failure overwrites the same object with the same bytes.
	Put(ctx context.Context, obj Object, body io.ReadSeeker) error
	// Presign returns a URL that allows a GET of loc for ttl.
	Presign(ctx context.Context, loc Location, ttl time.Duration) (string, error)
}

// ErrNotUploaded is returned by PresignRecording for a location without a key.
var ErrNotUploaded = errors.New("recording: not uploaded")

// PresignRecording returns a presigned GET URL for an uploaded recording, for
// GET /v1/calls/{id}/recording. A ttl of zero or less means DefaultPresignTTL (pass the
// configured RecordingPresignTTL).
func PresignRecording(ctx context.Context, store ObjectStore, loc Location, ttl time.Duration) (string, error) {
	if loc.Bucket == "" || loc.Key == "" || loc.Region == "" {
		return "", ErrNotUploaded
	}
	if ttl <= 0 {
		ttl = DefaultPresignTTL
	}
	return store.Presign(ctx, loc, ttl)
}
