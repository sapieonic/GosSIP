package recording

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/credentials"
)

// TestS3StorePutExpectedBucketOwner: a PutObject to a bucket with a configured owner
// account carries x-amz-expected-bucket-owner, so S3 refuses the upload (403) if the bucket
// name now belongs to another account (deleted and re-created, or mistyped); a bucket
// without an owner is sent as before.
func TestS3StorePutExpectedBucketOwner(t *testing.T) {
	fs := &fakeS3{}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent/credentials")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	s, err := NewS3Store(context.Background(), S3Options{
		Endpoint: srv.URL, UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
		BucketOwners: map[string]string{"agency-call-recordings": "111122223333"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(nil)
	for _, bucket := range []string{"agency-call-recordings", "voice-core-recordings"} {
		obj := Object{Location: Location{Region: "ap-south-1", Bucket: bucket, Key: "k.wav"},
			ContentType: ContentType, SHA256: hex.EncodeToString(sum[:])}
		if err := s.Put(context.Background(), obj, strings.NewReader("")); err != nil {
			t.Fatal(err)
		}
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if got := fs.reqs[0].Header.Get("X-Amz-Expected-Bucket-Owner"); got != "111122223333" {
		t.Errorf("owned bucket: x-amz-expected-bucket-owner %q", got)
	}
	if !strings.Contains(strings.ToLower(fs.reqs[0].Header.Get("Authorization")), "x-amz-expected-bucket-owner") {
		t.Errorf("x-amz-expected-bucket-owner is not signed: %q", fs.reqs[0].Header.Get("Authorization"))
	}
	if got := fs.reqs[1].Header.Get("X-Amz-Expected-Bucket-Owner"); got != "" {
		t.Errorf("bucket without an owner: x-amz-expected-bucket-owner %q", got)
	}
}
