package recording

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"
)

// fakeS3 speaks just enough of the S3 PutObject API (path style) for the store.
type fakeS3 struct {
	mu      sync.Mutex
	status  int
	reqs    []*http.Request
	bodies  [][]byte
	objects map[string][]byte
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, r)
	f.bodies = append(f.bodies, body)
	if f.status != 0 {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>boom</Message></Error>`)
		return
	}
	if r.Method != http.MethodPut {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if f.objects == nil {
		f.objects = map[string][]byte{}
	}
	f.objects[r.URL.Path] = body
	w.Header().Set("ETag", `"etag"`)
	w.WriteHeader(http.StatusOK)
}

func newTestS3Store(t *testing.T, endpoint string) *S3Store {
	t.Helper()
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent/credentials")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	s, err := NewS3Store(context.Background(), S3Options{
		Endpoint: endpoint, UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestS3StorePut(t *testing.T) {
	fs := &fakeS3{}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	s := newTestS3Store(t, srv.URL)

	body := []byte("RIFF-not-really-a-wav")
	sum := sha256.Sum256(body)
	obj := Object{
		Location:    Location{Region: "ap-south-1", Bucket: "agency-call-recordings", Key: "gossip/2026/12/08/" + testCallA + ".wav"},
		ContentType: ContentType, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]),
	}
	if err := s.Put(context.Background(), obj, strings.NewReader(string(body))); err != nil {
		t.Fatal(err)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.reqs) != 1 {
		t.Fatalf("requests = %d", len(fs.reqs))
	}
	r := fs.reqs[0]
	if r.Method != http.MethodPut || r.URL.Path != "/agency-call-recordings/"+obj.Key {
		t.Errorf("request %s %s", r.Method, r.URL.Path)
	}
	if ct := r.Header.Get("Content-Type"); ct != "audio/wav" {
		t.Errorf("content-type %q", ct)
	}
	if got, want := r.Header.Get("X-Amz-Checksum-Sha256"), base64.StdEncoding.EncodeToString(sum[:]); got != want {
		t.Errorf("checksum header %q, want %q (headers %v)", got, want, r.Header)
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256") || !strings.Contains(auth, "/ap-south-1/s3/aws4_request") {
		t.Errorf("authorization %q", auth)
	}
	if string(fs.bodies[0]) != string(body) {
		t.Errorf("body %q", fs.bodies[0])
	}
}

func TestS3StorePutError(t *testing.T) {
	fs := &fakeS3{status: http.StatusInternalServerError}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	s := newTestS3Store(t, srv.URL)
	sum := sha256.Sum256(nil)
	err := s.Put(context.Background(), Object{Location: Location{Region: "eu-west-1", Bucket: "bkt", Key: "k"},
		ContentType: ContentType, SHA256: hex.EncodeToString(sum[:])}, strings.NewReader(""))
	if err == nil {
		t.Fatal("no error on 500")
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.reqs) != 1 {
		t.Errorf("SDK retried itself: %d requests", len(fs.reqs))
	}
	if err := s.Put(context.Background(), Object{SHA256: "zz"}, strings.NewReader("")); err == nil {
		t.Error("accepted a bad checksum")
	}
}

func TestS3StorePresign(t *testing.T) {
	s := newTestS3Store(t, "https://s3.example.test")
	loc := Location{Region: "ap-south-1", Bucket: "agency-call-recordings", Key: "gossip/2026/12/08/" + testCallA + ".wav"}
	raw, err := PresignRecording(context.Background(), s, loc, 0)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != "s3.example.test" || u.Path != "/agency-call-recordings/"+loc.Key {
		t.Errorf("url %s", raw)
	}
	if q.Get("X-Amz-Expires") != "300" || !strings.Contains(q.Get("X-Amz-Credential"), "/ap-south-1/s3/") ||
		q.Get("X-Amz-Signature") == "" {
		t.Errorf("query %v", q)
	}
	raw, _ = s.Presign(context.Background(), loc, time.Hour)
	if !strings.Contains(raw, "X-Amz-Expires=3600") {
		t.Errorf("ttl not applied: %s", raw)
	}
}
