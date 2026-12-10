package limits

import (
	"testing"
	"time"
)

func TestBucket(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		rate  float64
		takes int
		after time.Duration
		want  time.Duration
	}{
		{"unlimited", 0, 100, 0, 0},
		{"full burst", 3, 2, 0, 0},
		{"empty after burst", 3, 3, 0, time.Second/3 + 1}, // rounded up to the next nanosecond
		{"half refilled", 2, 2, 250 * time.Millisecond, 250 * time.Millisecond},
		{"fractional rate burst 1", 0.5, 1, 0, 2 * time.Second},
		{"refilled", 1, 1, time.Second, 0},
		{"capped at burst", 1, 0, time.Hour, 0},
	}
	for _, tt := range tests {
		b := newBucket(tt.rate, t0)
		for range tt.takes {
			if b.wait(t0) != 0 {
				t.Fatalf("%s: no token while taking", tt.name)
			}
			b.take()
		}
		if got := b.wait(t0.Add(tt.after)); got != tt.want {
			t.Errorf("%s: wait = %v, want %v", tt.name, got, tt.want)
		}
	}
	// Capped at burst: after an hour at rate 1 only one token is available.
	b := newBucket(1, t0)
	b.take()
	now := t0.Add(time.Hour)
	_ = b.wait(now)
	b.take()
	if b.wait(now) == 0 {
		t.Error("bucket exceeded its burst")
	}
	// Time going backwards does not add tokens.
	if b.wait(t0) == 0 {
		t.Error("clock going back refilled")
	}
}
