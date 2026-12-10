package recording

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPresignRecording(t *testing.T) {
	store := NewMemStore()
	loc := Location{Region: "ap-south-1", Bucket: "agency-call-recordings", Key: "gossip/2026/12/08/" + testCallA + ".wav"}
	u, err := PresignRecording(context.Background(), store, loc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u, "X-Amz-Expires=300") || !strings.Contains(u, loc.Key) {
		t.Errorf("url = %s", u)
	}
	u, _ = PresignRecording(context.Background(), store, loc, 10*time.Minute)
	if !strings.Contains(u, "X-Amz-Expires=600") {
		t.Errorf("url = %s", u)
	}
	if _, err := PresignRecording(context.Background(), store, Location{}, 0); !errors.Is(err, ErrNotUploaded) {
		t.Errorf("empty location: %v", err)
	}
}

func TestObjectKey(t *testing.T) {
	at := time.Date(2026, 1, 2, 23, 30, 0, 0, time.FixedZone("IST", 5*3600+1800)) // 18:00 UTC
	tests := map[string]string{
		"":         "2026/01/02/" + testCallA + ".wav",
		"gossip/":  "gossip/2026/01/02/" + testCallA + ".wav",
		"a/b":      "a/b/2026/01/02/" + testCallA + ".wav",
		"calls-x/": "calls-x/2026/01/02/" + testCallA + ".wav",
	}
	for prefix, want := range tests {
		if got := ObjectKey(prefix, testCallA, at); got != want {
			t.Errorf("ObjectKey(%q) = %q, want %q", prefix, got, want)
		}
	}
	if got := ObjectKey("", testCallA, time.Date(2026, 1, 3, 1, 0, 0, 0, time.FixedZone("X", 5*3600))); !strings.HasPrefix(got, "2026/01/02/") {
		t.Errorf("key not in UTC: %s", got)
	}
}

func TestMemStoreChecksAndFailures(t *testing.T) {
	m := NewMemStore()
	obj := Object{Location: Location{Region: "r", Bucket: "bkt", Key: "k"}, Size: 3,
		SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"} // "abc"
	m.FailNext(1, nil)
	if err := m.Put(context.Background(), obj, strings.NewReader("abc")); !errors.Is(err, ErrInjected) {
		t.Errorf("injected: %v", err)
	}
	if err := m.Put(context.Background(), obj, strings.NewReader("abd")); !errors.Is(err, ErrChecksumMismatch) {
		t.Errorf("bad digest: %v", err)
	}
	if err := m.Put(context.Background(), obj, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	if o, ok := m.Get(obj.Location); !ok || string(o.Body) != "abc" || m.Len() != 1 || m.Puts() != 3 {
		t.Errorf("stored = %+v %v", o, ok)
	}
}
