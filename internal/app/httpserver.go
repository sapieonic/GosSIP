package app

import (
	"log"
	"net/http"
	"time"
)

// Timeouts of the control and ops HTTP servers. Every phase of a request is bounded, so a
// slow or stalled client cannot hold a connection (and its goroutine) open indefinitely.
const (
	httpReadHeaderTimeout = 10 * time.Second
	// httpReadTimeout covers headers and the body (at most 1 MiB on the control API).
	httpReadTimeout = 30 * time.Second
	httpIdleTimeout = 120 * time.Second
	// controlWriteMargin is added to the dial response timeout: POST /v1/calls blocks until
	// the first SIP response or that timeout, and POST …/check for up to 5 s.
	controlWriteMargin = 30 * time.Second
	opsWriteTimeout    = 30 * time.Second
	// httpMaxHeaderBytes bounds the request line and headers. The largest legitimate
	// header is a bearer token, an Idempotency-Key (255 bytes) or a traceparent, so 64 KiB
	// is far above any real use and far below net/http's default of 1 MiB.
	httpMaxHeaderBytes = 64 << 10
)

// controlWriteTimeout bounds the time from the end of the request headers to the end of
// the response on the control API.
func controlWriteTimeout(dialResponse time.Duration) time.Duration {
	const most = time.Duration(1<<63 - 1)
	d := max(dialResponse, 0)
	if d > most-controlWriteMargin {
		return most // saturate: a wrapped (negative) timeout would mean none at all
	}
	return d + controlWriteMargin
}

func newHTTPServer(h http.Handler, write time.Duration, errLog *log.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      write,
		IdleTimeout:       httpIdleTimeout,
		MaxHeaderBytes:    httpMaxHeaderBytes,
		ErrorLog:          errLog,
	}
}
