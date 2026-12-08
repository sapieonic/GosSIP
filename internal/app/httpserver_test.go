package app

import (
	"net/http"
	"testing"
	"time"
)

// TestHTTPServersAreBounded: both listeners bound reading, writing and idle connections, and
// the control API's write timeout leaves room for a dial that waits the whole dial response
// timeout.
func TestHTTPServersAreBounded(t *testing.T) {
	cfg := testConfig(t)
	cfg.DialResponseTimeout = 8 * time.Second
	a, err := New(cfg, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop(t.Context()) })
	for name, s := range map[string]*http.Server{"control": a.controlSrv, "ops": a.opsSrv} {
		if s.ReadHeaderTimeout <= 0 || s.ReadTimeout <= 0 || s.WriteTimeout <= 0 || s.IdleTimeout <= 0 {
			t.Errorf("%s server: read header %s, read %s, write %s, idle %s", name,
				s.ReadHeaderTimeout, s.ReadTimeout, s.WriteTimeout, s.IdleTimeout)
		}
	}
	if w := a.controlSrv.WriteTimeout; w <= cfg.DialResponseTimeout+5*time.Second {
		t.Errorf("control write timeout %s does not cover a %s dial", w, cfg.DialResponseTimeout)
	}
}
