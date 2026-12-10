package register

import (
	"testing"
	"time"
)

func TestRefreshDelay(t *testing.T) {
	tests := []struct{ granted, want time.Duration }{
		{3600 * time.Second, 1800 * time.Second},
		{300 * time.Second, 150 * time.Second},
		{120 * time.Second, 60 * time.Second},
		{60 * time.Second, 30 * time.Second},
		{50 * time.Second, 20 * time.Second}, // granted − 30 s is earlier
		{40 * time.Second, 10 * time.Second},
		{30 * time.Second, 5 * time.Second}, // floor
		{10 * time.Second, 5 * time.Second},
		{8 * time.Second, 5 * time.Second}, // floor still lands before the expiry
		{5 * time.Second, 2500 * time.Millisecond},
		{2 * time.Second, time.Second},
		{time.Second, time.Second}, // MinShortRefresh
		{0, time.Second},
	}
	for _, tt := range tests {
		if got := RefreshDelay(tt.granted); got != tt.want {
			t.Errorf("RefreshDelay(%v) = %v, want %v", tt.granted, got, tt.want)
		}
	}
}

func TestBackoff(t *testing.T) {
	base, maxD := 5*time.Second, 5*time.Minute
	tests := []struct {
		failures int
		r        float64
		want     time.Duration
	}{
		{1, 0, 5 * time.Second},
		{2, 0, 10 * time.Second},
		{3, 0, 20 * time.Second},
		{6, 0, 160 * time.Second},
		{7, 0, 5 * time.Minute},
		{100, 0, 5 * time.Minute},
		{1, 0.5, 4500 * time.Millisecond},
		{100, 0.999999, 4 * time.Minute},
		{0, 0, 5 * time.Second},
	}
	for _, tt := range tests {
		got := Backoff(tt.failures, base, maxD, tt.r)
		if d := got - tt.want; d > time.Millisecond || d < -time.Millisecond {
			t.Errorf("Backoff(%d, r=%v) = %v, want %v", tt.failures, tt.r, got, tt.want)
		}
	}
}

func TestClampRetryAfter(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		0: time.Second, 42 * time.Second: 42 * time.Second, 5 * time.Hour: time.Hour,
	} {
		if got := clampRetryAfter(in); got != want {
			t.Errorf("clampRetryAfter(%v) = %v", in, got)
		}
	}
}
