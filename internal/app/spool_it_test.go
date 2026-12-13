package app

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/testutil"
)

// TestSpoolResumeReappliesCallbackURLRules (ADR 0042 item 11): a spool item outlives
// configuration changes as a journal entry does, and is trusted for its shape only. A
// per-call recording callback URL stored in an item that the consumer's current allowed
// prefixes no longer accept (narrowed across the restart, or written by someone else) is
// dropped when the item is resumed at start-up, and the recording callback goes to the
// consumer's configured callback URL. A stored URL that still passes is used as before.
func TestSpoolResumeReappliesCallbackURLRules(t *testing.T) {
	t.Parallel()
	voice := itConsumer(t, itVoice) // its URL is not under agency's prefixes
	spool := t.TempDir()
	refused, kept := "call_"+core.NewULID(), "call_"+core.NewULID()
	plantUploadedItem(t, spool, refused, callbacks.CallbackURLs{Recording: voice.CallbackURL()})

	logs := &testutil.Buffer{}
	edge := newITEdge(t, itConfig{
		cfg: func(c *config.Config) {
			c.SpoolDir = spool
			// The agency's own per-call URL, under its prefixes (labelled "per-call").
			perCall := strings.TrimSuffix(c.Consumers[itAgency].CallbackURL, "default") + "per-call"
			plantUploadedItem(t, spool, kept, callbacks.CallbackURLs{Recording: perCall})
		},
		opts: func(o *Options) { o.Logger = slog.New(slog.NewJSONHandler(logs, nil)) },
	})
	ev, err := edge.agency.WaitEvent(itCtx(t, 10*time.Second), refused, "recording")
	if err != nil {
		t.Fatalf("no recording callback at the consumer's configured URL: %v\n%s", err, logs.String())
	}
	if ev.Label != "default" {
		t.Errorf("recording callback arrived on %q, want the configured callback URL", ev.Label)
	}
	if len(voice.Events(refused)) != 0 {
		t.Error("the recording callback went to the stored URL outside agency's prefixes")
	}
	if !strings.Contains(logs.String(), "outside the consumer's allowed prefixes") {
		t.Errorf("dropping the stored URL was not logged:\n%s", logs.String())
	}
	ev, err = edge.agency.WaitEvent(itCtx(t, 10*time.Second), kept, "recording")
	if err != nil {
		t.Fatalf("no recording callback for the item whose URL is still allowed: %v", err)
	}
	if ev.Label != "per-call" {
		t.Errorf("recording callback arrived on %q, want the stored per-call URL", ev.Label)
	}
}

// plantUploadedItem writes the metadata of a recording that a previous run uploaded but
// whose callback it never settled: the start-up scan re-emits its recording callback.
func plantUploadedItem(t *testing.T, dir, callID string, urls callbacks.CallbackURLs) {
	t.Helper()
	t0 := time.Now().Add(-time.Minute).UTC().Truncate(time.Millisecond)
	owner := ""
	it := recording.SpoolItem{
		Version: 1, State: recording.StateUploaded, CallID: callID, Consumer: itAgency,
		Direction: core.DirectionOutbound, CallbackURLs: urls,
		Bucket: itAgency + "-recordings", Region: "ap-south-1", Prefix: "gossip/", BucketOwner: &owner,
		Key:     recording.ObjectKey("gossip/", callID, t0),
		EventID: "evt_" + core.NewULID(), NextSequence: 1,
		StartedAt: t0, EndedAt: t0.Add(10 * time.Second), DurationMS: 10_000, SizeBytes: 160_044,
		SHA256:    strings.Repeat("ab", 32),
		CreatedAt: t0, ClosedAt: t0.Add(10 * time.Second), UploadedAt: t0.Add(11 * time.Second),
	}
	b, err := json.Marshal(it)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, callID+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}
