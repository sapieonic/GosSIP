package recording

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// S3Options configure an S3Store. The zero value uses the default AWS credential chain
// (environment, shared config, instance or task role) and the regional AWS endpoints.
type S3Options struct {
	// Endpoint overrides the S3 endpoint (for example an S3-compatible test server);
	// empty uses AWS.
	Endpoint string
	// UsePathStyle addresses buckets as <endpoint>/<bucket>/<key>.
	UsePathStyle bool
	// Credentials overrides the default credential chain.
	Credentials aws.CredentialsProvider
	// HTTPClient overrides the SDK's HTTP client.
	HTTPClient s3.HTTPClient
	// MaxAttempts is the SDK's own retry count per Put (default 1: the Uploader retries
	// with its own back-off).
	MaxAttempts int
	// BucketOwners maps a bucket name to the AWS account id expected to own it. It is
	// only used for an Object whose BucketOwner is nil (a recording spooled before the
	// owner was stored with it): a Put to such a bucket sends the owner as
	// ExpectedBucketOwner, so S3 answers 403 instead of storing the recording when the name
	// now belongs to another account (deleted and re-created, or mistyped). Buckets not in
	// the map are sent without an expectation.
	BucketOwners map[string]string
}

// S3Store is the ObjectStore backed by Amazon S3 (AWS SDK v2). Each consumer's bucket
// has its own region; one client per region is created on first use. It is safe for
// concurrent use.
type S3Store struct {
	cfg  aws.Config
	opts S3Options

	mu      sync.Mutex
	clients map[string]*s3.Client
}

// NewS3Store loads the default AWS configuration once and returns a store.
func NewS3Store(ctx context.Context, opts S3Options) (*S3Store, error) {
	var lo []func(*awsconfig.LoadOptions) error
	if opts.Credentials != nil {
		lo = append(lo, awsconfig.WithCredentialsProvider(opts.Credentials))
	}
	if opts.HTTPClient != nil {
		lo = append(lo, awsconfig.WithHTTPClient(opts.HTTPClient))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, lo...)
	if err != nil {
		return nil, fmt.Errorf("recording: loading AWS configuration: %w", err)
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = 1
	}
	return &S3Store{cfg: cfg, opts: opts, clients: map[string]*s3.Client{}}, nil
}

// client returns the S3 client for a region.
func (s *S3Store) client(region string) *s3.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.clients[region]; ok {
		return c
	}
	c := s3.NewFromConfig(s.cfg, func(o *s3.Options) {
		o.Region = region
		o.UsePathStyle = s.opts.UsePathStyle
		o.RetryMaxAttempts = s.opts.MaxAttempts
		if s.opts.Endpoint != "" {
			o.BaseEndpoint = aws.String(s.opts.Endpoint)
		}
	})
	s.clients[region] = c
	return c
}

// putInput builds the PutObject request for obj.
func putInput(obj Object, body io.ReadSeeker) (*s3.PutObjectInput, error) {
	raw, err := hex.DecodeString(obj.SHA256)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("recording: object SHA-256 must be 64 hex digits")
	}
	return &s3.PutObjectInput{
		Bucket:            aws.String(obj.Bucket),
		Key:               aws.String(obj.Key),
		Body:              body,
		ContentLength:     aws.Int64(obj.Size),
		ContentType:       aws.String(obj.ContentType),
		ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
		ChecksumSHA256:    aws.String(base64.StdEncoding.EncodeToString(raw)),
	}, nil
}

// Put implements ObjectStore with a single PutObject; S3 rejects the object if its
// SHA-256 differs from obj.SHA256.
func (s *S3Store) Put(ctx context.Context, obj Object, body io.ReadSeeker) error {
	in, err := putInput(obj, body)
	if err != nil {
		return err
	}
	if owner := s.expectedOwner(obj); owner != "" {
		in.ExpectedBucketOwner = aws.String(owner)
	}
	if _, err := s.client(obj.Region).PutObject(ctx, in); err != nil {
		return fmt.Errorf("recording: S3 PutObject %s/%s: %w", obj.Bucket, obj.Key, err)
	}
	return nil
}

// expectedOwner returns the account id to send as ExpectedBucketOwner for obj: the owner
// stored with the recording when it started, so a recording spooled before its consumer's
// bucket changed is still checked against the account it was recorded for (audit COV-2).
// Only an object without a stored owner falls back to the owner table, which reflects the
// current configuration.
func (s *S3Store) expectedOwner(obj Object) string {
	if obj.BucketOwner != nil { // guard:M58
		return *obj.BucketOwner
	}
	return s.opts.BucketOwners[obj.Bucket]
}

// Presign implements ObjectStore with a SigV4 presigned GetObject URL.
func (s *S3Store) Presign(ctx context.Context, loc Location, ttl time.Duration) (string, error) {
	pc := s3.NewPresignClient(s.client(loc.Region))
	req, err := pc.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(loc.Bucket),
		Key:    aws.String(loc.Key),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("recording: presigning %s/%s: %w", loc.Bucket, loc.Key, err)
	}
	return req.URL, nil
}

var _ ObjectStore = (*S3Store)(nil)
