package app

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
)

// syncBuf is a bytes.Buffer safe for concurrent writers and readers.
type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type nopObserver struct{ dropped int }

func (*nopObserver) Delivered(callbacks.Delivery)                       {}
func (*nopObserver) Retried(callbacks.Delivery, string)                 {}
func (o *nopObserver) Dropped(callbacks.Delivery, callbacks.DropReason) { o.dropped++ }

func TestShutdownDropsReport(t *testing.T) {
	next := &nopObserver{}
	o := &shutdownDrops{next: next}
	drop := func(c string, ev callbacks.EventName, r callbacks.DropReason) {
		o.Dropped(callbacks.Delivery{Consumer: core.ConsumerID(c), Event: ev}, r)
	}
	drop("agency", callbacks.EventHangup, callbacks.DropShutdown)
	drop("agency", callbacks.EventHangup, callbacks.DropShutdown)
	drop("agency", callbacks.EventInboundStatus, callbacks.DropClosed)
	drop("agency", callbacks.EventRecording, callbacks.DropShutdown)
	drop("voice-core", callbacks.EventHangup, callbacks.DropExpired) // not a shutdown drop
	drop("voice-core", callbacks.EventRecording, callbacks.DropShutdown)
	if next.dropped != 6 {
		t.Errorf("next observer saw %d drops", next.dropped)
	}
	if got := o.counts(); got["agency"] != 4 || got["voice-core"] != 1 {
		t.Errorf("counts %v", got)
	}

	var buf bytes.Buffer
	o.report(slog.New(slog.NewTextHandler(&buf, nil)))
	out := buf.String()
	want := `level=ERROR msg="callbacks dropped at shutdown; they are not persisted and will not be retried" consumer=agency dropped=3 events="hangup=2,inbound-status=1"`
	if !strings.Contains(out, want) {
		t.Errorf("log lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "level=ERROR msg=\"callbacks dropped at shutdown; they are not persisted and will not be retried\" consumer=voice-core") {
		t.Errorf("voice-core has no lost callback:\n%s", out)
	}
	if !strings.Contains(out, "consumer=voice-core count=1") {
		t.Errorf("recording drop not noted:\n%s", out)
	}
}

func TestStopTimeout(t *testing.T) {
	cfg := config.Config{DrainDeadline: 600 * time.Second}
	want := 600*time.Second + CallEndGrace + ForceEndGrace + UploaderStopTimeout + DefaultCallbackFlush + HTTPShutdownTimeout
	if got := StopTimeout(cfg); got != want {
		t.Errorf("StopTimeout = %s, want %s", got, want)
	}
	cfg.ShutdownCallbackFlush = time.Minute
	if got := StopTimeout(cfg); got != want-DefaultCallbackFlush+time.Minute {
		t.Errorf("StopTimeout with flush 1m = %s", got)
	}
	cfg.DrainDeadline = config.MaxDrainDeadline
	if got := StopTimeout(cfg); got <= config.MaxDrainDeadline {
		t.Errorf("StopTimeout at the cap = %s", got)
	}
}

// The development-only settings are announced at start-up.
func TestStartWarnsDevSettings(t *testing.T) {
	var buf syncBuf
	cfg := testConfig(t)
	cfg.AllowPrivateExternalIP = true
	opts := testOptions()
	opts.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	a, err := New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Stop(context.Background()) }()
	for _, w := range []string{
		`level=WARN msg="GOSSIP_ALLOW_INSECURE_URLS is set`,
		`level=WARN msg="GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is set`,
	} {
		if !strings.Contains(buf.String(), w) {
			t.Errorf("log lacks %s:\n%s", w, buf.String())
		}
	}
}
