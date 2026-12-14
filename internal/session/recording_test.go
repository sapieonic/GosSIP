package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
)

type countingObserver struct{ uploaded, failed, gaveUp, sizes int }

func (o *countingObserver) Uploaded(recording.SpoolItem, int, time.Duration) { o.uploaded++ }
func (o *countingObserver) UploadFailed(recording.SpoolItem, error)          { o.failed++ }
func (o *countingObserver) GaveUp(recording.SpoolItem, error)                { o.gaveUp++ }
func (o *countingObserver) SpoolSize(int, int64)                             { o.sizes++ }

func TestRecordAtDial(t *testing.T) {
	r := newRig(t)
	req := baseReq()
	req.Record = true
	id, d := r.connect(req)
	v, _ := r.m.Get(agency, id)
	if !v.Record || v.Recording == nil || v.Recording.Status != RecordingRequested {
		t.Fatalf("recording before answer %+v", v.Recording)
	}
	if _, err := r.m.RecordingURL(context.Background(), agency, id); codeOf(err) != core.ErrConflict {
		t.Fatalf("recording URL while requested: %v", err)
	}
	b := r.answer(d)
	recs := r.recs.all()
	if len(recs) != 1 {
		t.Fatalf("%d recorders", len(recs))
	}
	m := recs[0].meta
	if m.CallID != id || m.Bucket != "agency-rec" || m.Prefix != "gossip/" || m.Region != "ap-south-1" ||
		m.BucketOwner != "111122223333" || m.NextSequence != 3 || m.Direction != core.DirectionOutbound || *m.ClientRef != "lead-1" {
		t.Fatalf("meta %+v (ringing and answer emitted: next sequence 3)", m)
	}
	if b.tap != recs[0] || !b.cfg.Start.Record {
		t.Fatalf("bridge tap %v start.record %v", b.tap, b.cfg.Start.Record)
	}
	v, _ = r.m.Get(agency, id)
	if v.Recording.Status != RecordingRecording || v.Recording.StartedAt.IsZero() {
		t.Fatalf("recording %+v", v.Recording)
	}
	r.clock.Advance(5 * time.Second)
	d.push(dialog.RemoteBye{})
	v = r.waitEnded(id)
	if recs[0].closed.Load() != 1 {
		t.Fatal("recorder not closed")
	}
	h := r.oneHangup(id)
	if !h.RecordingPending {
		t.Fatal("recording_pending false")
	}
	items := r.ups.all()
	if len(items) != 1 || items[0].NextSequence != 4 || items[0].CallID != id {
		t.Fatalf("enqueued %+v (hangup was sequence 3, so the recording callback is 4)", items)
	}
	if v.Recording.Status != RecordingUploading || !v.Recording.HasDuration || v.Recording.DurationMS != 5000 || v.Recording.Bucket != "" {
		t.Fatalf("recording after end %+v", v.Recording)
	}
	_, err := r.m.RecordingURL(context.Background(), agency, id)
	var e *Error
	if !errors.As(err, &e) || e.Code != core.ErrConflict || e.RetryAfterS != 10 || e.Details["recording_status"] != "uploading" {
		t.Fatalf("recording URL while uploading: %v", err)
	}

	next := &countingObserver{}
	obs := r.m.RecordingObserver(next)
	obs.UploadFailed(items[0], errors.New("boom"))
	obs.Uploaded(items[0], 2, time.Second)
	obs.SpoolSize(0, 0)
	if next.uploaded != 1 || next.failed != 1 || next.sizes != 1 {
		t.Fatalf("observer chain %+v", next)
	}
	v, _ = r.m.Get(agency, id)
	if v.Recording.Status != RecordingUploaded || v.Recording.Bucket != "agency-rec" || v.Recording.Key == "" {
		t.Fatalf("recording after upload %+v", v.Recording)
	}
	u, err := r.m.RecordingURL(context.Background(), agency, id)
	if err != nil || !strings.Contains(u, "agency-rec/gossip/") {
		t.Fatalf("url %q %v", u, err)
	}
	obs.GaveUp(items[0], errors.New("late")) // never moves back from uploaded
	v, _ = r.m.Get(agency, id)
	if v.Recording.Status != RecordingUploaded {
		t.Fatalf("status regressed to %s", v.Recording.Status)
	}
	r.checkReleased()
}

func TestStartRecordingMidCall(t *testing.T) {
	r := newRig(t)
	id, d := r.connect(baseReq())
	b := r.answer(d)
	rec, started, err := r.m.StartRecording(agency, id)
	if err != nil || !started || rec.Status != RecordingRecording || rec.CallID != id {
		t.Fatalf("%+v %v %v", rec, started, err)
	}
	if taps := b.tapList(); len(taps) != 1 || taps[0] == nil {
		t.Fatalf("taps %v", taps)
	}
	rec, started, err = r.m.StartRecording(agency, id)
	if err != nil || started || rec.Status != RecordingRecording {
		t.Fatalf("second request %+v %v %v", rec, started, err)
	}
	if len(r.recs.all()) != 1 {
		t.Fatal("second recorder started")
	}
	v, _ := r.m.Get(agency, id)
	if !v.Record {
		t.Fatal("record false")
	}
	if _, err := r.m.Hangup(agency, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.m.StartRecording(agency, id); codeOf(err) != core.ErrConflict {
		t.Fatalf("record while ending: %v", err)
	}
	d.push(dialog.ByeCompleted{Code: 200})
	r.waitEnded(id)
	if !r.oneHangup(id).RecordingPending || len(r.ups.all()) != 1 {
		t.Fatal("recording not handed to the uploader")
	}
	r.m.RecordingObserver(nil).GaveUp(r.ups.all()[0], errors.New("too old"))
	v, _ = r.m.Get(agency, id)
	if v.Recording.Status != RecordingFailed {
		t.Fatalf("status %s", v.Recording.Status)
	}
	if _, err := r.m.RecordingURL(context.Background(), agency, id); codeOf(err) != core.ErrConflict {
		t.Fatalf("recording URL after failure: %v", err)
	}
}

func TestRecordingNeverStarted(t *testing.T) {
	t.Run("asked before answer, call not answered", func(t *testing.T) {
		r := newRig(t)
		id, d := r.connect(baseReq())
		rec, started, err := r.m.StartRecording(agency, id)
		if err != nil || !started || rec.Status != RecordingRequested {
			t.Fatalf("%+v %v %v", rec, started, err)
		}
		d.push(dialog.Failed{Code: 486})
		v := r.waitEnded(id)
		if !v.Record || v.Recording != nil {
			t.Fatalf("record %v recording %+v", v.Record, v.Recording)
		}
		if r.oneHangup(id).RecordingPending {
			t.Fatal("recording_pending for a call that was never recorded")
		}
		if _, err := r.m.RecordingURL(context.Background(), agency, id); codeOf(err) != core.ErrNotFound {
			t.Fatalf("recording URL: %v", err)
		}
	})
	t.Run("call never recorded", func(t *testing.T) {
		r := newRig(t)
		id, d := r.connect(baseReq())
		if _, err := r.m.RecordingURL(context.Background(), agency, id); codeOf(err) != core.ErrNotFound {
			t.Fatalf("recording URL: %v", err)
		}
		d.push(dialog.Failed{Code: 486})
		r.waitEnded(id)
	})
	t.Run("consumer without bucket", func(t *testing.T) {
		r := newRig(t)
		c := r.m.cfg.Consumers[agency]
		c.RecordingBucket = ""
		r.m.cfg.Consumers[agency] = c
		id, d := r.connect(baseReq())
		_, _, err := r.m.StartRecording(agency, id)
		var e *Error
		if !errors.As(err, &e) || e.Code != core.ErrConflict || e.Details["reason"] != "no_recording_bucket" {
			t.Fatalf("error %v", err)
		}
		d.push(dialog.Failed{Code: 486})
		r.waitEnded(id)
	})
	t.Run("recorder fails to start", func(t *testing.T) {
		r := newRig(t)
		r.recs.err = errors.New("disk full")
		req := baseReq()
		req.Record = true
		id, d := r.connect(req)
		r.answer(d)
		v, _ := r.m.Get(agency, id)
		if v.Recording.Status != RecordingFailed {
			t.Fatalf("status %s", v.Recording.Status)
		}
		d.push(dialog.RemoteBye{})
		r.waitEnded(id)
		if r.oneHangup(id).RecordingPending || len(r.ups.all()) != 0 {
			t.Fatal("failed recording enqueued")
		}
	})
	t.Run("enqueue fails", func(t *testing.T) {
		r := newRig(t)
		r.ups.err = errors.New("disk")
		req := baseReq()
		req.Record = true
		id, d := r.connect(req)
		r.answer(d)
		d.push(dialog.RemoteBye{})
		v := r.waitEnded(id)
		eventually(t, "failed", func() bool {
			v, _ = r.m.Get(agency, id)
			return v.Recording.Status == RecordingFailed
		})
	})
}

// D1: the hangup announced recording_pending, so when the uploader cannot take the
// recording (Enqueue fails, or there is no uploader) the recording callback still
// follows, with status failed, after the hangup and with the next sequence.
func TestRecordingNotQueuedSendsFailedCallback(t *testing.T) {
	for _, tt := range []struct {
		name string
		mod  func(*Config, *Deps)
	}{
		{"enqueue fails", func(_ *Config, d *Deps) { d.Uploads.(*fakeUploads).err = errors.New("disk full") }},
		{"no uploader", func(_ *Config, d *Deps) { d.Uploads = nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var mt *telemetry.Metrics
			r := newRig(t, withMetrics(t, &mt), tt.mod)
			req := baseReq()
			req.Record = true
			id, d := r.connect(req)
			r.answer(d)
			r.clock.Advance(2 * time.Second)
			d.push(dialog.RemoteBye{})
			v := r.waitEnded(id)
			if !r.oneHangup(id).RecordingPending {
				t.Fatal("recording_pending false")
			}
			evs := r.cbs.forCall(id)
			last, ok := evs[len(evs)-1].(*callbacks.Recording)
			if !ok || evs[len(evs)-2].Name() != callbacks.EventHangup {
				t.Fatalf("events %v", r.cbs.names(id))
			}
			if rec := last.Recording; rec.Status != callbacks.RecordingFailed || rec.FailureReason != callbacks.RecordingSpoolError ||
				rec.Bucket != "agency-rec" || last.Direction != core.DirectionOutbound {
				t.Fatalf("recording callback %+v", last)
			}
			if cfg := r.cbs.begun[id]; cfg.NextSequence != 4 {
				t.Fatalf("recording callback next sequence %d, want 4 (after ringing, answer, hangup)", cfg.NextSequence)
			}
			validateEvents(t, evs)
			if v, _ = r.m.Get(agency, id); v.Recording.Status != RecordingFailed {
				t.Fatalf("recording status %s", v.Recording.Status)
			}
			if n := counterSum(t, mt, "sip_recording_give_ups_total", map[string]string{"consumer": "agency"}); n != 1 {
				t.Fatalf("sip_recording_give_ups_total = %v", n)
			}
		})
	}
}

// TestRecordingConflictsMatchErrorSchema: every 409 of POST /v1/calls/{id}/recording and
// GET /v1/calls/{id}/recording, as the control API renders it, validates against
// api/schemas/error.json, whose conflict branch admits only the documented details keys.
func TestRecordingConflictsMatchErrorSchema(t *testing.T) {
	check := func(t *testing.T, what string, err error, wantKey string) {
		t.Helper()
		var e *Error
		if !errors.As(err, &e) || e.Code != core.ErrConflict {
			t.Fatalf("%s: %v, want conflict", what, err)
		}
		if _, ok := e.Details[wantKey]; !ok {
			t.Errorf("%s: details %v lack %s", what, e.Details, wantKey)
		}
		var retry *int
		if e.RetryAfterS > 0 {
			retry = &e.RetryAfterS
		}
		body, jerr := json.Marshal(map[string]any{"error": map[string]any{
			"code": e.Code, "message": e.Message, "sip_status": nil, "retry_after_s": retry, "details": e.Details}})
		if jerr != nil {
			t.Fatal(jerr)
		}
		if verr := contract.ValidateSchema("error.json", body); verr != nil {
			t.Errorf("%s: %s does not match error.json: %v", what, body, verr)
		}
	}

	r := newRig(t)
	c := r.m.cfg.Consumers[agency]
	c.RecordingBucket = ""
	r.m.cfg.Consumers[agency] = c
	id, d := r.connect(baseReq())
	_, _, err := r.m.StartRecording(agency, id)
	check(t, "no bucket", err, "reason")
	d.push(dialog.Failed{Code: 486})
	r.waitEnded(id)
	_, _, err = r.m.StartRecording(agency, id)
	check(t, "ended", err, "state")

	r = newRig(t)
	id, d = r.connect(baseReq())
	r.answer(d)
	if _, _, err := r.m.StartRecording(agency, id); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.Hangup(agency, id); err != nil {
		t.Fatal(err)
	}
	_, _, err = r.m.StartRecording(agency, id)
	check(t, "ending", err, "state")
	_, err = r.m.RecordingURL(context.Background(), agency, id)
	check(t, "not uploaded", err, "recording_status")
	d.push(dialog.ByeCompleted{Code: 200})
	r.waitEnded(id)
}
