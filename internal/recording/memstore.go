package recording

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// ErrInjected is the default failure MemStore returns when told to fail.
var ErrInjected = errors.New("recording: injected store failure")

// ErrChecksumMismatch is returned by MemStore when the body does not match Object.SHA256,
// as S3 does (BadDigest).
var ErrChecksumMismatch = errors.New("recording: checksum mismatch")

// StoredObject is an object held by MemStore.
type StoredObject struct {
	Object
	Body []byte
}

// MemStore is an in-memory ObjectStore with failure injection, for tests in this and
// other packages. It verifies sizes and checksums like S3. It is safe for concurrent use.
type MemStore struct {
	mu       sync.Mutex
	objects  map[Location]StoredObject
	failN    int
	failErr  error
	failFunc func(Object) error
	puts     int
}

// NewMemStore returns an empty MemStore.
func NewMemStore() *MemStore { return &MemStore{objects: map[Location]StoredObject{}} }

// FailNext makes the next n Put calls fail with err (ErrInjected when nil).
func (m *MemStore) FailNext(n int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		err = ErrInjected
	}
	m.failN, m.failErr = n, err
}

// FailWith installs a function deciding the outcome of every Put (nil error: proceed).
// Pass nil to remove it.
func (m *MemStore) FailWith(f func(Object) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failFunc = f
}

// Puts returns the number of Put calls made, failed ones included.
func (m *MemStore) Puts() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.puts
}

// Get returns a stored object.
func (m *MemStore) Get(loc Location) (StoredObject, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[loc]
	return o, ok
}

// Len returns the number of stored objects.
func (m *MemStore) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.objects)
}

// Put implements ObjectStore.
func (m *MemStore) Put(ctx context.Context, obj Object, body io.ReadSeeker) error {
	m.mu.Lock()
	m.puts++
	if m.failN > 0 {
		m.failN--
		err := m.failErr
		m.mu.Unlock()
		return err
	}
	f := m.failFunc
	m.mu.Unlock()
	if f != nil {
		if err := f(obj); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return err
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(b)) != obj.Size {
		return fmt.Errorf("recording: body is %d bytes, object says %d", len(b), obj.Size)
	}
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != obj.SHA256 {
		return ErrChecksumMismatch
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[obj.Location] = StoredObject{Object: obj, Body: bytes.Clone(b)}
	return nil
}

// Presign implements ObjectStore with a fake https URL that encodes the location and ttl.
func (m *MemStore) Presign(_ context.Context, loc Location, ttl time.Duration) (string, error) {
	u := url.URL{
		Scheme:   "https",
		Host:     loc.Bucket + ".s3." + loc.Region + ".fake.invalid",
		Path:     "/" + loc.Key,
		RawQuery: "X-Amz-Expires=" + strconv.Itoa(int(ttl/time.Second)),
	}
	return u.String(), nil
}

var _ ObjectStore = (*MemStore)(nil)
