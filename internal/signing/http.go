package signing

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultMaxBody is the largest body VerifyRequest reads when Verifier.MaxBody is not set.
const DefaultMaxBody = 1 << 20

// ErrBodyTooLarge is returned by VerifyRequest when the body exceeds the limit.
var ErrBodyTooLarge = errors.New("signing: request body too large")

// SignRequest signs an outgoing request: it reads the body (restoring it, and GetBody, so the
// request can still be sent) and sets the four signing headers with a new nonce and the
// timestamp now. rawURL must be the exact URL string the request is sent to, as configured
// or given by the consumer; if it is empty, req.URL.String() is used, which may differ from
// the configured string (for example in percent-encoding).
func SignRequest(req *http.Request, rawURL, consumer string, secrets []string, now time.Time) error {
	if rawURL == "" {
		rawURL = req.URL.String()
	}
	body, err := readAndRestore(req, -1)
	if err != nil {
		return fmt.Errorf("signing: reading request body: %w", err)
	}
	if req.Header == nil {
		req.Header = http.Header{}
	}
	SetHeaders(req.Header, secrets, strings.ToUpper(req.Method), rawURL, consumer, now, body)
	return nil
}

// VerifyRequest verifies a received request. It reads the body (at most MaxBody bytes, see
// Verifier.MaxBody) and puts it back so the handler can read it again, and returns the raw
// body bytes. The URL that is verified is RequestURL(r) unless rawURL is non-empty; pass the
// URL you handed to the edge when a proxy rewrites scheme, host or path.
func (v *Verifier) VerifyRequest(r *http.Request, rawURL string) ([]byte, error) {
	limit := v.MaxBody
	if limit <= 0 {
		limit = DefaultMaxBody
	}
	body, err := readAndRestore(r, limit)
	if err != nil {
		return nil, err
	}
	if rawURL == "" {
		rawURL = RequestURL(r)
	}
	return body, v.Verify(r.Header, r.Method, rawURL, body)
}

// RequestURL rebuilds the full URL of a server-side request: scheme, Host header and the raw
// request target, byte for byte as received. The scheme is https (wss for a WebSocket
// upgrade) when the connection is TLS, else http (ws).
func RequestURL(r *http.Request) string {
	upgrade := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	scheme := "http"
	switch {
	case upgrade && r.TLS != nil:
		scheme = "wss"
	case upgrade:
		scheme = "ws"
	case r.TLS != nil:
		scheme = "https"
	}
	target := r.RequestURI
	if target == "" || target == "*" || !strings.HasPrefix(target, "/") {
		target = r.URL.RequestURI()
	}
	return scheme + "://" + r.Host + target
}

// RejectFunc answers a request that failed verification.
type RejectFunc func(w http.ResponseWriter, r *http.Request, err error)

// Middleware verifies every request before passing it to next, which can read the body
// again. Rejected requests are answered by onReject, or with 401 (413 for a body over the
// limit) when onReject is nil. The verified URL is RequestURL(r).
func (v *Verifier) Middleware(onReject RejectFunc) func(http.Handler) http.Handler {
	if onReject == nil {
		onReject = defaultReject
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := v.VerifyRequest(r, ""); err != nil {
				onReject(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func defaultReject(w http.ResponseWriter, _ *http.Request, err error) {
	switch {
	case errors.Is(err, ErrBodyTooLarge):
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
	case KindOf(err) != "":
		http.Error(w, "signature rejected: "+string(KindOf(err)), http.StatusUnauthorized)
	default:
		http.Error(w, "signature check failed", http.StatusInternalServerError)
	}
}

// readAndRestore reads the whole body (limit < 0: no limit) and replaces it with a reader over
// the same bytes. A nil or http.NoBody body reads as empty.
func readAndRestore(r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	src := io.Reader(r.Body)
	if limit >= 0 {
		src = io.LimitReader(r.Body, limit+1)
	}
	body, err := io.ReadAll(src)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	if limit >= 0 && int64(len(body)) > limit {
		return nil, ErrBodyTooLarge
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	r.ContentLength = int64(len(body))
	return body, nil
}
