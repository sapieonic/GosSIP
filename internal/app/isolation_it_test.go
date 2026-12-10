package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestConsumerIsolationEveryEndpoint: voice-core can neither see nor change anything of
// agency's through any endpoint (calls live and ended, recordings, handoff, trunks, DIDs,
// health), a trunk id both use is two trunks, and agency's callbacks, offers and media
// never reach voice-core.
func TestConsumerIsolationEveryEndpoint(t *testing.T) {
	e := newITEdge(t, itConfig{})
	ctx := itCtx(t, 60*time.Second)
	ag, vc := e.agencyCtl, e.voiceCtl
	var (
		putMu sync.Mutex
		puts  []string
	)
	e.store.FailWith(func(o recording.Object) error {
		putMu.Lock()
		defer putMu.Unlock()
		puts = append(puts, o.Bucket+"/"+o.Key)
		return nil
	})
	// The same trunk id for both consumers: two independent trunks.
	e.putTrunk(ag, "shared", e.trunkSpec())
	vspec := e.trunkSpec()
	vspec.MaxChannels = 7
	e.putTrunk(vc, "shared", vspec)
	e.putTrunk(ag, "agency-only", e.trunkSpec())
	offer := e.agency.OfferURLFor("in")
	if code, _, b := raw(t, ag, "PUT", "/v1/dids/+918000000001", api.DidPutRequest{TrunkId: "shared", OfferUrl: &offer}, nil); code != 201 {
		t.Fatalf("PUT DID: %d %s", code, b)
	}

	// A live recorded call and an ended one, both agency's.
	e.tr.SetScript("+919800000001", simtrunk.Answer(0))
	live := itDialReq(e.agency, "shared", "+919800000001", "live")
	live.Record = itPtr(true)
	code, _, b := raw(t, ag, "POST", "/v1/calls", live, nil)
	if code != 201 {
		t.Fatalf("dial: %d %s", code, b)
	}
	liveID := callID(t, b)
	if _, err := e.agency.WaitStream(ctx, "live"); err != nil {
		t.Fatal(err)
	}
	e.tr.SetScript("+919800000002", simtrunk.Reject(486, 17))
	code, _, b = raw(t, ag, "POST", "/v1/calls", itDialReq(e.agency, "shared", "+919800000002", "x"), nil)
	endedID := ""
	if code == 201 {
		endedID = callID(t, b)
	} else if pe := parseItErr(b); pe != nil {
		endedID, _ = pe.Details["call_id"].(string)
	}
	if endedID == "" {
		t.Fatalf("no call id for the ended call: %d %s", code, b)
	}

	// voice-core's view of agency's calls: not found everywhere.
	for _, id := range []string{liveID, endedID} {
		for _, r := range []struct{ method, path string }{
			{"GET", "/v1/calls/" + id},
			{"DELETE", "/v1/calls/" + id},
			{"POST", "/v1/calls/" + id + "/recording"},
			{"GET", "/v1/calls/" + id + "/recording"},
		} {
			if code, ec, b := raw(t, vc, r.method, r.path, nil, nil); code != 404 || ec != "not_found" {
				t.Errorf("voice-core %s %s: %d %s", r.method, r.path, code, b)
			}
		}
		hb := map[string]any{"target_consumer": itVoice, "stream_url": e.voice.StreamURL("h")}
		if code, _, b := raw(t, vc, "POST", "/v1/calls/"+id+"/handoff", hb, nil); code != 404 {
			t.Errorf("voice-core handoff of %s: %d %s", id, code, b)
		}
		// An Idempotency-Key agency used means nothing to voice-core.
	}
	// The live call is untouched: still answered, still streaming, recording on.
	r, err := ag.GetCall(ctx, liveID)
	if err != nil || r.JSON200 == nil || r.JSON200.State != "answered" || r.JSON200.Recording == nil {
		t.Fatalf("agency's live call after voice-core's attempts: %v %s", err, r.Body)
	}

	// Trunks: each consumer sees its own "shared"; voice-core cannot reach agency-only.
	tr, _ := vc.GetTrunk(ctx, "shared")
	if tr == nil || tr.JSON200 == nil || tr.JSON200.MaxChannels != 7 {
		t.Errorf("voice-core's shared trunk: %v", tr)
	}
	tr, _ = ag.GetTrunk(ctx, "shared")
	if tr == nil || tr.JSON200 == nil || tr.JSON200.MaxChannels != 100 || tr.JSON200.ActiveChannels != 1 {
		t.Errorf("agency's shared trunk: %s", tr.Body)
	}
	for _, rq := range []struct{ method, path string }{
		{"GET", "/v1/trunks/agency-only"},
		{"DELETE", "/v1/trunks/agency-only"},
		{"POST", "/v1/trunks/agency-only/check"},
		{"GET", "/v1/dids/+918000000001"},
		{"DELETE", "/v1/dids/+918000000001"},
	} {
		if code, _, b := raw(t, vc, rq.method, rq.path, nil, nil); code != 404 {
			t.Errorf("voice-core %s %s: %d %s", rq.method, rq.path, code, b)
		}
	}
	voffer := e.voice.OfferURL()
	if code, ec, _ := raw(t, vc, "PUT", "/v1/dids/+918000000001", api.DidPutRequest{TrunkId: "shared", OfferUrl: &voffer}, nil); code != 409 || ec != "did_owned_by_other_consumer" {
		t.Errorf("voice-core PUT of agency's DID: %d %s", code, ec)
	}
	// Deleting voice-core's own "shared" leaves agency's trunk and its DID alone.
	if code, _, b := raw(t, vc, "DELETE", "/v1/trunks/shared", nil, nil); code != 204 {
		t.Errorf("voice-core DELETE own shared: %d %s", code, b)
	}
	if tr, _ := ag.GetTrunk(ctx, "shared"); tr == nil || tr.StatusCode() != 200 {
		t.Error("agency's trunk went with voice-core's delete")
	}
	if d, _ := ag.GetDID(ctx, "+918000000001"); d == nil || d.StatusCode() != 200 {
		t.Error("agency's DID went with voice-core's trunk delete")
	}
	// Lists and health views.
	_, _, b = raw(t, vc, "GET", "/v1/trunks", nil, nil)
	_, _, db := raw(t, vc, "GET", "/v1/dids", nil, nil)
	_, _, hb := raw(t, vc, "GET", "/v1/health", nil, nil)
	for what, body := range map[string][]byte{"trunks": b, "dids": db, "health": hb} {
		if strings.Contains(string(body), "agency") || strings.Contains(string(body), "+918000000001") {
			t.Errorf("voice-core's %s shows agency's resources: %s", what, body)
		}
	}
	var health struct {
		Trunks []struct {
			Consumer string `json:"consumer"`
		} `json:"trunks"`
	}
	_, _, ab := raw(t, e.adminCtl, "GET", "/v1/health", nil, nil)
	if err := json.Unmarshal(ab, &health); err != nil || len(health.Trunks) < 2 {
		t.Errorf("admin health view: %s", ab)
	}

	// Inbound to agency's DID: offered to agency only.
	e.agency.SetOfferPolicyFor("in", fakeconsumer.Reject(486))
	ic, err := e.tr.Dial(ctx, simtrunk.DialOptions{Target: e.sipTarget(), To: "+918000000001", From: "+919812300000"})
	if err != nil {
		t.Fatal(err)
	}
	if st, err := ic.WaitState(ctx, func(s simtrunk.CallState) bool { return s.FinalCode != 0 }); err != nil || st.FinalCode != 486 {
		t.Fatalf("inbound: %v %+v", err, st)
	}
	offerEv, err := e.agency.WaitOffer(ctx, func(ev fakeconsumer.Event) bool { return ev.String("did") == "+918000000001" })
	if err != nil {
		t.Fatal(err)
	}

	// Hang up the live call; its callbacks and recording reach agency only.
	if code, _, _ := raw(t, ag, "DELETE", "/v1/calls/"+liveID, nil, nil); code != 202 {
		t.Fatal("hangup")
	}
	if _, err := e.agency.WaitEvent(ctx, liveID, "recording"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{liveID, endedID, offerEv.CallID} {
		if evs := e.voice.Events(id); len(evs) != 0 {
			t.Errorf("voice-core received %d events of agency's call %s", len(evs), id)
		}
		for _, ev := range e.agency.Events(id) {
			if ev.String("consumer") != itAgency {
				t.Errorf("agency event with consumer %q: %s", ev.String("consumer"), ev.Body)
			}
		}
	}
	// The recording landed in agency's bucket only.
	putMu.Lock()
	defer putMu.Unlock()
	if len(puts) == 0 {
		t.Error("no recording stored")
	}
	for _, o := range puts {
		if !strings.HasPrefix(o, "agency-recordings/") {
			t.Errorf("recording object outside agency's bucket: %s", o)
		}
	}
	if code, _, _ := raw(t, vc, "GET", "/v1/calls/"+liveID+"/recording", nil, nil); code != 404 {
		t.Errorf("voice-core GET recording after upload: %d", code)
	}
	if code, _, _ := raw(t, ag, "GET", "/v1/calls/"+liveID+"/recording", nil, nil); code != http.StatusFound {
		t.Errorf("agency GET recording after upload: %d", code)
	}
}

// TestConcurrentIdempotentDialSendsOneInvite: many identical POST /v1/calls with one
// Idempotency-Key at once produce exactly one INVITE; every answer is the same call (201,
// replayed) or 409 in_progress, never a second call. The same key from another consumer is
// another call.
func TestConcurrentIdempotentDialSendsOneInvite(t *testing.T) {
	e := newITEdge(t, itConfig{})
	e.putTrunk(e.agencyCtl, "sim", e.trunkSpec())
	e.putTrunk(e.voiceCtl, "sim", e.trunkSpec())
	e.tr.SetScript("+919800000001", simtrunk.Script{
		Provisionals: []simtrunk.Provisional{{Code: 180, After: 300 * time.Millisecond}},
	})
	hdr := http.Header{"Idempotency-Key": {"same-key"}}
	areq := itDialReq(e.agency, "sim", "+919800000001", "s")
	vreq := itDialReq(e.voice, "sim", "+919800000001", "s")
	const n = 16
	type out struct {
		consumer, code, ec, id string
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		outs []out
	)
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ctl, req, who := e.agencyCtl, areq, itAgency
			if i%4 == 3 {
				ctl, req, who = e.voiceCtl, vreq, itVoice
			}
			code, ec, b := raw(t, ctl, "POST", "/v1/calls", req, hdr)
			o := out{consumer: who, code: http.StatusText(code), ec: ec}
			if code == 201 {
				o.id = callID(t, b)
			} else if code != 409 || ec != "idempotency_conflict" || parseItErr(b).Details["reason"] != "in_progress" {
				t.Errorf("%s: %d %s", who, code, b)
			}
			mu.Lock()
			outs = append(outs, o)
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	ids := map[string]map[string]bool{}
	for _, o := range outs {
		if o.id == "" {
			continue
		}
		if ids[o.consumer] == nil {
			ids[o.consumer] = map[string]bool{}
		}
		ids[o.consumer][o.id] = true
	}
	if len(ids[itAgency]) != 1 || len(ids[itVoice]) != 1 {
		t.Fatalf("call ids per consumer %v, want one each: %v", ids, outs)
	}
	// Retrying now replays the same call.
	for _, c := range []struct {
		ctl  *fakeconsumer.Control
		req  api.CallCreateRequest
		who  string
		repl string
	}{{e.agencyCtl, areq, itAgency, ""}, {e.voiceCtl, vreq, itVoice, ""}} {
		code, _, b := raw(t, c.ctl, "POST", "/v1/calls", c.req, hdr)
		if code != 201 || !ids[c.who][callID(t, b)] {
			t.Errorf("%s replay: %d %s", c.who, code, b)
		}
	}
	time.Sleep(300 * time.Millisecond)
	invites := 0
	for _, c := range e.tr.Calls() {
		if c.State().To == "+919800000001" {
			invites++
		}
	}
	if invites != 2 {
		t.Errorf("trunk saw %d INVITEs, want 2 (one per consumer)", invites)
	}
}
