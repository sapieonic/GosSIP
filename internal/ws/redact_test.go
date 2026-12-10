package ws

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// No error from Dial, nor anything it logs, may carry the stream URL's token (query,
// fragment or userinfo), whatever the failure.
func TestDialErrorsNeverCarryURLSecrets(t *testing.T) {
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer refuse.Close()
	refuseURL := "ws" + strings.TrimPrefix(refuse.URL, "http")

	for _, tc := range []struct {
		name, url string
		insecure  bool
	}{
		{"unreachable", "ws://127.0.0.1:1/api/v1/x/pstn-stream?token=SECRET123", true},
		{"unreachable escaped", "ws://127.0.0.1:1/x?token=SECRET%2B123&b=SECRET456", true},
		{"fragment", "ws://127.0.0.1:1/x?a=1#SECRET123", true},
		{"refused upgrade", refuseURL + "/x?token=SECRET123", true},
		{"insecure not allowed", "ws://127.0.0.1:1/x?token=SECRET123", false},
		{"bad scheme", "http://127.0.0.1:1/x?token=SECRET123", true},
		{"userinfo", "ws://user:SECRET123@127.0.0.1:1/x", true},
		{"unparseable", "ws://127.0.0.1:1/%zz?token=SECRET123", true},
		{"unresolvable host", "ws://no-such-host.invalid/x?token=SECRET123", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			opts := testOptions()
			opts.AllowInsecureURLs = tc.insecure
			opts.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			opts.DialTimeout = 2 * time.Second
			_, err := Dial(context.Background(), tc.url, opts)
			if err == nil {
				t.Fatal("dial succeeded")
			}
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("error %v does not wrap ErrUnavailable", err)
			}
			for _, s := range []string{"SECRET123", "SECRET+123", "SECRET%2B123", "SECRET456"} {
				if strings.Contains(err.Error(), s) {
					t.Fatalf("error carries %q: %v", s, err)
				}
				if strings.Contains(logs.String(), s) {
					t.Fatalf("logs carry %q: %s", s, logs.String())
				}
			}
		})
	}
}

func TestScrubErrorKeepsChain(t *testing.T) {
	base := errors.New("boom ?token=abc")
	err := scrubError(base, "wss://h/x?token=abc")
	if strings.Contains(err.Error(), "token=abc") || !errors.Is(err, base) {
		t.Fatalf("%v", err)
	}
	if got := scrubError(base, "wss://h/x"); got != base { //nolint:errorlint // identity is the point
		t.Fatalf("unchanged error rewrapped: %v", got)
	}
}
