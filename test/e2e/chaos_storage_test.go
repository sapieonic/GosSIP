//go:build chaos

package e2e

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// recordingOutcome checks the recording half of the contract for one ended call: a hangup
// with recording_pending true is followed by exactly one recording callback (uploaded or
// failed), with a higher sequence; without it there is none. It returns the recording
// status ("" when none was pending).
func recordingOutcome(t *testing.T, fc *fakeconsumer.Consumer, callID string, d time.Duration) string {
	t.Helper()
	h := requireOneEnding(t, fc, callID, d)
	pending := h.Fields["recording_pending"] == true
	if !pending {
		time.Sleep(500 * time.Millisecond)
		for _, ev := range fc.Events(callID) {
			if ev.Event == "recording" {
				t.Errorf("call %s: recording callback without recording_pending: %s", callID, ev.Body)
			}
		}
		return ""
	}
	rec, err := fc.WaitEvent(ctxT(t, d), callID, "recording")
	if err != nil {
		t.Fatalf("call %s: recording_pending but no recording callback: %v (%v)", callID, err, fc.EventNames(callID))
	}
	if rec.Sequence <= h.Sequence {
		t.Errorf("call %s: recording sequence %d not after hangup %d", callID, rec.Sequence, h.Sequence)
	}
	n := 0
	for _, ev := range fc.Events(callID) {
		if ev.Event == "recording" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("call %s: %d recording callbacks", callID, n)
	}
	var body struct {
		Recording struct {
			Status        string `json:"status"`
			FailureReason string `json:"failure_reason"`
		} `json:"recording"`
	}
	_ = rec.Decode(&body)
	if body.Recording.Status == "failed" {
		t.Logf("call %s: recording failed (%s)", callID, body.Recording.FailureReason)
	}
	t.Logf("call %s: recording %s", callID, rec.Body)
	return body.Recording.Status
}

// recordedCall dials a recorded call to number that the trunk ends after talk.
func recordedCall(t *testing.T, e *edge, tr *simtrunk.Trunk, trunk, number string, talk time.Duration) string {
	t.Helper()
	tr.SetScript(number, answered(50*time.Millisecond, talk))
	req := dialReq(e.agency, trunk, number, number)
	req.Record = ptr(true)
	return mustDial(t, e.agencyCtl, req).Id
}

// TestChaosStorage covers storage faults during recording: the object store failing for a
// while then recovering, the spool directory becoming unusable mid-call, and (where the
// test may mount a tmpfs) the spool filling up. Calls are never held up or failed by their
// recording, every pending recording gets exactly one recording callback, and the spool
// drains once storage is back.
func TestChaosStorage(t *testing.T) {
	t.Parallel()

	t.Run("object_store_outage_then_recovery", func(t *testing.T) {
		t.Parallel()
		store := recording.NewMemStore()
		store.FailWith(func(recording.Object) error { return errors.New("s3: 503 SlowDown") })
		e := newEdge(t, edgeConfig{store: store})
		tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
		e.putTrunk(e.agencyCtl, "rec", trunkSpec(tr, "udp"))
		var ids []string
		for i := range 5 {
			ids = append(ids, recordedCall(t, e, tr, "rec", fmt.Sprintf("+91987600000%d", i), time.Second))
		}
		for _, id := range ids {
			if h := requireOneEnding(t, e.agency, id, 20*time.Second); h.Fields["recording_pending"] != true {
				t.Fatalf("hangup %s", h.Body)
			}
		}
		eventually(t, 10*time.Second, "failed uploads", func() bool { return store.Puts() >= 10 })
		if v := metricSum(e.metrics(t), "sip_recording_spool_files"); v != 5 {
			t.Errorf("spool holds %v recordings during the outage, want 5", v)
		}
		time.Sleep(outage(t) / 2)
		store.FailWith(nil)
		for _, id := range ids {
			if st := recordingOutcome(t, e.agency, id, 30*time.Second); st != "uploaded" {
				t.Errorf("call %s: recording %s after the store recovered", id, st)
			}
		}
		if store.Len() != 5 {
			t.Errorf("store holds %d objects", store.Len())
		}
		eventually(t, 10*time.Second, "empty spool", func() bool {
			return metricSum(e.metrics(t), "sip_recording_spool_files") == 0
		})
		e.waitSettled(t, 10*time.Second)
	})

	t.Run("spool_unusable_mid_call", func(t *testing.T) {
		t.Parallel()
		spool := t.TempDir()
		e := newEdge(t, edgeConfig{spoolDir: spool})
		tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
		e.putTrunk(e.agencyCtl, "rec", trunkSpec(tr, "udp"))
		// Call A starts recording while the spool is fine.
		a := recordedCall(t, e, tr, "rec", "+919876100001", 3*time.Second)
		if _, err := e.agency.WaitEvent(ctxT(t, 10*time.Second), a, "answer"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		// The spool disappears (as on an unmounted or read-only volume: every create and
		// rename in it fails; files already open still take writes). Works as root too,
		// unlike chmod.
		moved := spool + ".away"
		if err := os.Rename(spool, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(spool, []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Call B asks for a recording while the spool is unusable.
		b := recordedCall(t, e, tr, "rec", "+919876100002", time.Second)
		sa := ""
		hb := requireOneEnding(t, e.agency, b, 20*time.Second)
		ha := requireOneEnding(t, e.agency, a, 20*time.Second)
		t.Logf("A hangup %s\nB hangup %s", ha.Body, hb.Body)
		if ha.Status() != "completed" || hb.Status() != "completed" {
			t.Errorf("a storage fault changed the call outcome: A %s, B %s", ha.Status(), hb.Status())
		}
		// Storage comes back.
		if err := os.Remove(spool); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(moved, spool); err != nil {
			t.Fatal(err)
		}
		sa = recordingOutcome(t, e.agency, a, 30*time.Second)
		sb := recordingOutcome(t, e.agency, b, 30*time.Second)
		t.Logf("recording A %q, B %q", sa, sb)
		// A recorded call after recovery works.
		c := recordedCall(t, e, tr, "rec", "+919876100003", time.Second)
		if st := recordingOutcome(t, e.agency, c, 30*time.Second); st != "uploaded" {
			t.Errorf("recording after the spool came back: %q", st)
		}
		e.waitSettled(t, 10*time.Second)
		ents, _ := os.ReadDir(spool)
		for _, en := range ents {
			if !en.IsDir() {
				t.Errorf("spool left with %s", en.Name())
			}
		}
	})

	t.Run("spool_full", func(t *testing.T) {
		t.Parallel()
		spool := t.TempDir()
		// 200 KB holds about 12 s of stereo 8 kHz audio: two recorded calls fill it.
		if out, err := exec.Command("mount", "-t", "tmpfs", "-o", "size=200k", "tmpfs", spool).CombinedOutput(); err != nil {
			t.Skipf("cannot mount a small tmpfs for the spool (needs root): %v %s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("umount", "-l", spool).Run() })
		e := newEdge(t, edgeConfig{spoolDir: spool})
		tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
		e.putTrunk(e.agencyCtl, "rec", trunkSpec(tr, "udp"))
		var ids []string
		for i := range 3 {
			ids = append(ids, recordedCall(t, e, tr, "rec", fmt.Sprintf("+91987620000%d", i), 6*time.Second))
		}
		statuses := map[string]int{}
		for _, id := range ids {
			if h := requireOneEnding(t, e.agency, id, 30*time.Second); h.Status() != "completed" {
				t.Errorf("a full spool changed the call outcome: %s", h.Body)
			}
		}
		for _, id := range ids {
			statuses[recordingOutcome(t, e.agency, id, 30*time.Second)]++
		}
		t.Logf("recording outcomes with a full spool: %v", statuses)
		e.waitSettled(t, 10*time.Second)
		// Uploaded recordings leave the spool, failed ones go to failed/: space comes back
		// and a new recording works.
		c := recordedCall(t, e, tr, "rec", "+919876209999", time.Second)
		if st := recordingOutcome(t, e.agency, c, 30*time.Second); st != "uploaded" {
			ents, _ := os.ReadDir(spool)
			var names []string
			for _, en := range ents {
				names = append(names, en.Name())
			}
			fe, _ := os.ReadDir(filepath.Join(spool, recording.FailedDir))
			t.Errorf("recording after the spool drained: %q; spool %v, failed/ has %d", st, names, len(fe))
		}
	})
}
