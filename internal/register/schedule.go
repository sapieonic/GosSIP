package register

import "time"

// Scheduling limits (PA-8).
const (
	// MinRefresh is the shortest wait before a refresh.
	MinRefresh = 5 * time.Second
	// RefreshMargin is the most a refresh waits before the binding expires.
	RefreshMargin = 30 * time.Second
	// DefaultBackoffBase is the first retry delay after a failure.
	DefaultBackoffBase = 5 * time.Second
	// DefaultBackoffMax caps the exponential back-off.
	DefaultBackoffMax = 5 * time.Minute
	// DefaultAuthRetry is the retry delay after an auth failure.
	DefaultAuthRetry = 10 * time.Minute
	// MaxRetryAfter caps a registrar's Retry-After.
	MaxRetryAfter = time.Hour
	// MaxExpires is the largest expiry we ask for (TrunkRegister.expires_s).
	MaxExpires = 86400 * time.Second
)

// RefreshDelay returns how long after a 2xx granting granted to send the
// refresh: half the granted expiry, at most granted − RefreshMargin (so
// whichever is earlier), and never less than MinRefresh.
func RefreshDelay(granted time.Duration) time.Duration {
	return max(MinRefresh, min(granted/2, granted-RefreshMargin))
}

// Backoff returns the delay before retry number failures (1 for the first
// failure): base doubling per failure up to maxDelay, then reduced by up to
// 20 % with r (uniform in [0, 1)) so trunks failing together spread out.
func Backoff(failures int, base, maxDelay time.Duration, r float64) time.Duration {
	d := base
	for i := 1; i < failures && d < maxDelay; i++ {
		d *= 2
	}
	d = min(d, maxDelay)
	return d - time.Duration(float64(d)*0.2*r)
}

// clampRetryAfter bounds a registrar's Retry-After to [1 s, MaxRetryAfter].
func clampRetryAfter(d time.Duration) time.Duration {
	return min(max(d, time.Second), MaxRetryAfter)
}
