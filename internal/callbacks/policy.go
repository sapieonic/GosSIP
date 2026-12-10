package callbacks

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// RetryPolicy controls callback redelivery.
type RetryPolicy struct {
	// Initial is the delay before the first retry (default 0.5 s).
	Initial time.Duration
	// Max caps the doubled delay before jitter (default 30 s).
	Max time.Duration
	// MaxElapsed bounds the time from the first attempt to the last retry (default 10 min).
	MaxElapsed time.Duration
	// Jitter adds up to this fraction of the delay at random (default 0.2).
	Jitter float64
}

// DefaultRetryPolicy returns the contract policy: 0.5 s doubling to 30 s plus up to 20 %
// jitter, for up to 10 minutes.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{Initial: 500 * time.Millisecond, Max: 30 * time.Second, MaxElapsed: 10 * time.Minute, Jitter: 0.2}
}

func (p RetryPolicy) withDefaults() RetryPolicy {
	d := DefaultRetryPolicy()
	if p.Initial <= 0 {
		p.Initial = d.Initial
	}
	if p.Max <= 0 {
		p.Max = d.Max
	}
	if p.MaxElapsed <= 0 {
		p.MaxElapsed = d.MaxElapsed
	}
	if p.Jitter < 0 {
		p.Jitter = 0
	}
	return p
}

// Delay returns the wait before retry number n (1-based), given a random value r in [0, 1).
func (p RetryPolicy) Delay(n int, r float64) time.Duration {
	d := p.Initial
	for i := 1; i < n && d < p.Max; i++ {
		d *= 2
	}
	d = min(d, p.Max)
	return d + time.Duration(float64(d)*p.Jitter*r)
}

// verdict is what to do after one delivery attempt.
type verdict int

const (
	verdictDelivered verdict = iota
	verdictRetry
	verdictDrop
)

// Retry reasons passed to Observer.Retried.
const (
	RetryHTTP408   = "http_408"
	RetryHTTP429   = "http_429"
	RetryHTTP5xx   = "http_5xx"
	RetryTimeout   = "timeout"
	RetryTransport = "connect"
)

// DropReason says why an event was abandoned.
type DropReason string

// Drop reasons passed to Observer.Dropped.
const (
	DropHTTP4xx         DropReason = "http_4xx"
	DropRedirect        DropReason = "redirect"
	DropHTTPOther       DropReason = "http_other"
	DropExpired         DropReason = "retries_exhausted"
	DropShutdown        DropReason = "shutdown"
	DropClosed          DropReason = "closed"
	DropQueueFull       DropReason = "queue_full"
	DropNoURL           DropReason = "no_url"
	DropInvalidURL      DropReason = "invalid_url"
	DropUnknownConsumer DropReason = "unknown_consumer"
	DropInvalidEvent    DropReason = "invalid_event"
	// DropInternalError: delivering the event panicked (a bug); retrying would panic again.
	DropInternalError DropReason = "internal_error"
)

// errBadRequest marks failures to build the request (bad URL): never retried.
var errBadRequest = errors.New("callbacks: cannot build request")

// classify maps one attempt's result to a verdict and a retry or drop reason.
func classify(status int, err error) (verdict, string) {
	if err != nil {
		if errors.Is(err, errBadRequest) {
			return verdictDrop, string(DropInvalidURL)
		}
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			return verdictRetry, RetryTimeout
		}
		return verdictRetry, RetryTransport
	}
	switch {
	case status >= 200 && status < 300:
		return verdictDelivered, ""
	case status == http.StatusRequestTimeout:
		return verdictRetry, RetryHTTP408
	case status == http.StatusTooManyRequests:
		return verdictRetry, RetryHTTP429
	case status >= 500 && status < 600:
		return verdictRetry, RetryHTTP5xx
	case status >= 300 && status < 400:
		return verdictDrop, string(DropRedirect)
	case status >= 400 && status < 500:
		return verdictDrop, string(DropHTTP4xx)
	default:
		return verdictDrop, string(DropHTTPOther)
	}
}

// Clock gives the dispatcher its time and its back-off sleeps; tests inject a fake one.
type Clock interface {
	Now() time.Time
	// Sleep waits for d or until ctx is done, returning ctx.Err() in that case.
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
