package sessionapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/app"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/session/sessionapi"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/test/simtrunk"
)

var lo = netip.MustParseAddr("127.0.0.1")

// edge starts a real edge (call manager on the real SIP stack) with a simulated trunk
// "sim" for consumer agency, and returns the adapters over its call manager.
func edge(t *testing.T) (sessionapi.Calls, sessionapi.Drainer, *simtrunk.Trunk) {
	t.Helper()
	cb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(cb.Close)
	cfg := config.Config{
		ExternalIP: lo, BindIP: lo,
		RTPPorts:    config.PortRange{Min: 39400, Max: 39499},
		ControlAddr: netip.AddrPortFrom(lo, 0), OpsAddr: netip.AddrPortFrom(lo, 0),
		AdminToken: "admin-token-0123456789abcdefghijklmnop", GlobalChannels: 10,
		DialResponseTimeout: time.Second, OfferBudget: time.Second, DrainDeadline: time.Second,
		NoRTPTimeout: 5 * time.Second, SpoolDir: t.TempDir(), RecordingPresignTTL: time.Minute,
		RecordingMaxSpoolAge: time.Hour, AllowInsecureURLs: true,
		Consumers: map[core.ConsumerID]config.Consumer{"agency": {
			ID: "agency", Tokens: []core.Secret{"agency-token-0123456789abcdefghijklmno"},
			CallbackSecrets: []core.Secret{"agency-secret-0123456789abcdefghijklmn"},
			CallbackURL:     cb.URL + "/cb", AllowedURLPrefixes: []string{cb.URL + "/", "ws://127.0.0.1:1/"},
			MaxChannels: 10, CPS: 50, RecordingBucket: "rec",
		}},
	}
	a, err := app.New(cfg, app.Options{
		ObjectStore: recording.NewMemStore(), TrunkGuard: trunks.PublicGuard{}.AllowLoopbackForTests(),
		AllowLoopbackEgress: true, AllowLoopbackMedia: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = a.Stop(ctx)
	})
	tr, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	enabled, port := false, int(tr.UDPAddr().Port())
	if _, _, err := a.Trunks().Put(context.Background(), "agency", "sim", trunks.Spec{
		Host: "127.0.0.1", Port: &port, Transport: "udp",
		Auth: trunks.AuthSpec{Mode: "ip"}, NumberFormat: "e164_plus", CallerIDHeader: "from",
		MaxChannels: 10, CPS: 100, Options: &trunks.OptionsSpec{Enabled: &enabled},
	}); err != nil {
		t.Fatal(err)
	}
	return sessionapi.Calls{M: a.Calls()}, sessionapi.Drainer{M: a.Calls()}, tr
}

func dialReq(to string) api.CallCreateRequest {
	return api.CallCreateRequest{To: to, From: "+918045671234", TrunkId: "sim", StreamUrl: "ws://127.0.0.1:1/s"}
}

func code(t *testing.T, err error) core.ErrorCode {
	t.Helper()
	var ce interface{ ErrorCode() core.ErrorCode }
	if !errors.As(err, &ce) {
		t.Fatalf("error %v (%T) carries no code", err, err)
	}
	return ce.ErrorCode()
}

// TestAdaptersOnTheRealManager drives every method of Calls and Drainer through a real
// call manager and checks the contract shapes and coded errors they return.
func TestAdaptersOnTheRealManager(t *testing.T) {
	calls, drainer, tr := edge(t)
	ctx := context.Background()
	const c = core.ConsumerID("agency")

	tr.SetScript("+919800000001", simtrunk.RingForever())
	call, err := calls.Dial(ctx, c, dialReq("+919800000001"))
	if err != nil {
		t.Fatal(err)
	}
	if call.Consumer != "agency" || call.TrunkId != "sim" || call.Status != nil || call.Timings.EndedAt != nil || call.SipCallId == "" {
		t.Errorf("dialled call %+v", call)
	}
	got, err := calls.Get(ctx, c, call.Id)
	if err != nil || got.Id != call.Id {
		t.Fatalf("Get: %v %+v", err, got)
	}
	if _, err := calls.Get(ctx, "voice-core", call.Id); code(t, err) != core.ErrNotFound {
		t.Errorf("Get by another consumer: %v", err)
	}

	// Recording on demand: requested before answer, then already on.
	rec, started, err := calls.StartRecording(ctx, c, call.Id)
	if err != nil || !started || rec.CallId != call.Id {
		t.Fatalf("StartRecording: %v %v %+v", err, started, rec)
	}
	if _, started, err := calls.StartRecording(ctx, c, call.Id); err != nil || started {
		t.Errorf("second StartRecording: %v %v", err, started)
	}
	if _, _, err := calls.StartRecording(ctx, c, "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"); code(t, err) != core.ErrNotFound {
		t.Errorf("StartRecording unknown: %v", err)
	}
	if _, err := calls.RecordingURL(ctx, c, call.Id); code(t, err) != core.ErrConflict {
		t.Errorf("RecordingURL while recording: %v", err)
	}

	// Hang up: ending, then gone for DELETE.
	h, err := calls.Hangup(ctx, c, call.Id)
	if err != nil || h.State != "ending" {
		t.Fatalf("Hangup: %v %+v", err, h)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		v, err := calls.Get(ctx, c, call.Id)
		if err == nil && v.State == "ended" {
			if v.Status == nil || *v.Status != "canceled" || v.EndedBy == nil || v.Timings.EndedAt == nil {
				t.Errorf("ended call %+v", v)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("call never ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := calls.Hangup(ctx, c, call.Id); code(t, err) != core.ErrNotFound {
		t.Errorf("Hangup of an ended call: %v", err)
	}
	if err := calls.EndFailed(ctx, c, call.Id); code(t, err) != core.ErrNotFound {
		t.Errorf("EndFailed of an ended call: %v", err)
	}

	// A refusal before any 1xx is a typed control error with the call's classification.
	tr.SetScript("+919800000002", simtrunk.Script{NoTrying: true, Final: simtrunk.Final{Code: 486, Q850: 17}})
	_, err = calls.Dial(ctx, c, dialReq("+919800000002"))
	var ce *control.Error
	if !errors.As(err, &ce) || ce.Code != core.ErrRefused || ce.Details["call_id"] == nil ||
		ce.Details["call_status"] != "busy" || ce.Details["q850"] != 17 {
		t.Fatalf("pre-1xx refusal: %#v", err)
	}
	// Other dial errors pass through with their own code.
	if _, err := calls.Dial(ctx, c, api.CallCreateRequest{To: "+919800000003", From: "+918045671234", TrunkId: "nope", StreamUrl: "ws://127.0.0.1:1/s"}); code(t, err) != core.ErrNotFound {
		t.Errorf("unknown trunk: %v", err)
	}

	// Drain.
	if st := drainer.DrainStatus(); st != nil {
		t.Errorf("DrainStatus before drain: %+v", st)
	}
	dl := time.Now().Add(time.Minute)
	st, err := drainer.Drain(ctx, dl)
	if err != nil || !bool(st.Draining) || !st.DeadlineAt.Equal(dl) {
		t.Fatalf("Drain: %v %+v", err, st)
	}
	// Dial returns a refusal just before the call leaves the live count, so give it a moment.
	now := drainer.DrainStatus()
	for end := time.Now().Add(5 * time.Second); now != nil && now.ActiveCalls != 0 && time.Now().Before(end); now = drainer.DrainStatus() {
		time.Sleep(time.Millisecond)
	}
	if now == nil || !bool(now.Draining) || now.ActiveCalls != 0 {
		t.Errorf("DrainStatus: %+v", now)
	}
	if _, err := calls.Dial(ctx, c, dialReq("+919800000004")); code(t, err) != core.ErrDraining {
		t.Errorf("dial while draining: %v", err)
	}
}
