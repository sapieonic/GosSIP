package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// rawHealth calls GET /v1/health with an optional bearer token.
func (e *edge) rawHealth(t testing.TB, token string) (int, http.Header, map[string]any) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, e.app.ControlURL()+"/v1/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	return res.StatusCode, res.Header, body
}

// trunkIDs lists "consumer/id" of the trunks in a health body.
func trunkIDs(body map[string]any) []string {
	list, _ := body["trunks"].([]any)
	out := []string{}
	for _, x := range list {
		m, _ := x.(map[string]any)
		out = append(out, m["consumer"].(string)+"/"+m["id"].(string))
	}
	return out
}

// TestHealthViews: without a token health shows boot id and drain state only; a consumer
// token adds that consumer's trunks; the admin token shows every trunk; a bad token is 401.
// A restarted edge has a new boot id and no trunks (consumers must re-push).
func TestHealthViews(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "a1", trunkSpec(tr, "udp"))
	e.putTrunk(e.voiceCtl, "v1", trunkSpec(tr, "udp"))

	code, hdr, pub := e.rawHealth(t, "")
	boot, _ := pub["boot_id"].(string)
	if code != http.StatusOK || !strings.HasPrefix(boot, "boot_") || hdr.Get("X-Gossip-Boot-Id") != boot ||
		pub["status"] != "ok" || pub["draining"] != false {
		t.Fatalf("public health %d %v %v", code, hdr, pub)
	}
	if _, ok := pub["trunks"]; ok {
		t.Errorf("public health lists trunks: %v", pub["trunks"])
	}
	for _, tc := range []struct {
		token string
		want  []string
	}{
		{e.agency.Token(), []string{"agency/a1"}},
		{e.voice.Token(), []string{"voice-core/v1"}},
		{adminTok, []string{"agency/a1", "voice-core/v1"}},
	} {
		code, _, body := e.rawHealth(t, tc.token)
		got := trunkIDs(body)
		if code != http.StatusOK || strings.Join(got, ",") != strings.Join(tc.want, ",") || body["boot_id"] != boot {
			t.Errorf("health trunks %d %v, want %v", code, got, tc.want)
		}
	}
	if code, _, _ := e.rawHealth(t, "gtk_not_a_real_token_0123456789abcdefghijk"); code != http.StatusUnauthorized {
		t.Errorf("bad token health %d", code)
	}

	// A new process: new boot id, empty trunk table.
	e2 := newEdge(t, edgeConfig{})
	_, _, pub2 := e2.rawHealth(t, e2.agency.Token())
	if pub2["boot_id"] == boot || len(trunkIDs(pub2)) != 0 {
		t.Errorf("second edge health %v", pub2)
	}
}

// TestTrunkCheck: POST /v1/trunks/{id}/check sends one OPTIONS (or one REGISTER when the
// trunk registers), reports the result, and feeds the trunk state like scheduled probes.
func TestTrunkCheck(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	good := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	mute := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true, OptionsCode: simtrunk.OptionsNoAnswer})
	reg := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true, Registrar: &simtrunk.Registrar{
		Realm: "carrier.example", Users: map[string]string{"agency_chk": "chk-secret"}, MaxExpires: 300,
	}})
	e.putTrunk(e.agencyCtl, "good", trunkSpec(good, "udp"))
	e.putTrunk(e.agencyCtl, "mute", trunkSpec(mute, "udp"))
	rs := trunkSpec(reg, "udp")
	rs.Auth = api.TrunkAuthInput{Mode: "digest", Username: ptr("agency_chk"), Password: ptr("chk-secret")}
	rs.Register = &api.TrunkRegister{Enabled: true, ExpiresS: ptr(300)}
	e.putTrunk(e.agencyCtl, "reg", rs)
	rs.Auth.Password = ptr("wrong")
	e.putTrunk(e.agencyCtl, "reg-bad", rs)

	check := func(ctl *fakeconsumer.Control, id string) (int, *api.TrunkCheckResult) {
		res, err := ctl.CheckTrunk(ctxT(t, 10*time.Second), id)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode(), res.JSON200
	}

	t.Run("options_ok", func(t *testing.T) {
		code, r := check(e.agencyCtl, "good")
		if code != http.StatusOK || r == nil || r.Kind != api.Options || r.Result != api.ProbeResultOk ||
			intOr(r.SipStatus, 0) != 200 || r.RttMs == nil || r.TrunkState != api.Up || r.TrunkId != "good" {
			t.Fatalf("check %d %+v", code, r)
		}
		if len(simtrunk.Filter(good.Messages(), simtrunk.Received("OPTIONS"))) == 0 {
			t.Error("trunk got no OPTIONS")
		}
	})
	t.Run("options_timeout_three_times_is_down", func(t *testing.T) {
		for i := range 3 {
			code, r := check(e.agencyCtl, "mute")
			if code != http.StatusOK || r == nil || r.Result != api.ProbeResultTimeout || r.SipStatus != nil {
				t.Fatalf("check %d: %d %+v", i, code, r)
			}
			if want := map[bool]api.TrunkState{true: api.Down, false: api.Unknown}[i == 2]; r.TrunkState != want {
				t.Errorf("check %d state %s, want %s", i, r.TrunkState, want)
			}
		}
		r := dial(t, e.agencyCtl, dialReq(e.agency, "mute", "+919837000001", "m"), "")
		expectError(t, r, http.StatusServiceUnavailable, "trunk_down")
	})
	t.Run("register_ok", func(t *testing.T) {
		code, r := check(e.agencyCtl, "reg")
		if code != http.StatusOK || r == nil || r.Kind != api.Register || r.Result != api.ProbeResultOk {
			t.Fatalf("check %d %+v", code, r)
		}
	})
	t.Run("register_rejected", func(t *testing.T) {
		code, r := check(e.agencyCtl, "reg-bad")
		if code != http.StatusOK || r == nil || r.Kind != api.Register || r.Result != api.ProbeResultRejected {
			t.Fatalf("check %d %+v", code, r)
		}
	})
	t.Run("other_consumer_404", func(t *testing.T) {
		if code, _ := check(e.voiceCtl, "good"); code != http.StatusNotFound {
			t.Errorf("voice-core check of agency trunk: %d", code)
		}
	})
}

// pcmLevel reports whether most samples of s are near level (within G.711 quantisation).
func pcmLevel(s []int16, level int) bool {
	n := 0
	for _, v := range s {
		if sameLevel(int(v), level) {
			n++
		}
	}
	return len(s) > 0 && n*10 >= len(s)*9
}

// quiet reports whether every sample of s is near silence.
func quiet(s []int16) bool {
	for _, v := range s {
		if v > 64 || v < -64 {
			return false
		}
	}
	return true
}

// TestRecordingOnDemand: POST /v1/calls/{id}/recording on an answered call starts a
// stereo recording from that moment: channel 0 holds the trunk, channel 1 the consumer,
// time-aligned, with no leakage between them.
func TestRecordingOnDemand(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	const trunkByte, consumerByte = 0x9b, 0x2a // A-law, about +1950 and -800
	n := "+919838000001"
	s := answered(50*time.Millisecond, 3*time.Second)
	s.Media = simtrunk.Media{Mode: simtrunk.MediaPattern, Pattern: []byte{trunkByte}}
	tr.SetScript(n, s)
	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
	st, err := e.agency.WaitStream(ctxT(t, 10*time.Second), n)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("start")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond) // a part of the call that must not be recorded

	path := "/v1/calls/" + c.Id + "/recording"
	code, body, err := e.agencyCtl.Do(context.Background(), http.MethodPost, path, nil, nil)
	if err != nil || code != http.StatusAccepted {
		t.Fatalf("POST recording %v %d %s", err, code, body)
	}
	if err := st.PlayAudio(ctxT(t, 5*time.Second), 1000, 160, consumerByte); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := e.agencyCtl.Do(context.Background(), http.MethodPost, path, nil, nil); code != http.StatusOK {
		t.Errorf("second POST %d, want 200", code)
	}
	if code, _, _ := e.voiceCtl.Do(context.Background(), http.MethodPost, path, nil, nil); code != http.StatusNotFound {
		t.Errorf("other consumer POST %d", code)
	}
	h := hangup(t, e.agency, c.Id, "completed", "", "remote")
	if code, _, _ := e.agencyCtl.Do(context.Background(), http.MethodPost, path, nil, nil); code != http.StatusConflict {
		t.Errorf("POST after end %d, want 409", code)
	}
	rec, err := e.agency.WaitEvent(ctxT(t, 15*time.Second), c.Id, "recording")
	if err != nil {
		t.Fatal(err)
	}
	r, _ := rec.Fields["recording"].(map[string]any)
	key, _ := r["key"].(string)
	obj, ok := e.store.Get(recording.Location{Bucket: "agency-recordings", Region: "ap-south-1", Key: key})
	if !ok {
		t.Fatalf("no object for %s", rec.Body)
	}
	w, err := recording.ParseWAV(bytes.NewReader(obj.Body))
	if err != nil {
		t.Fatal(err)
	}
	const perMs = 8
	dur := len(w.Trunk) / perMs
	talk, _ := h.Int("talk_ms")
	if dur < 1500 || int64(dur) > talk-300 {
		t.Errorf("recording %d ms of a %d ms call (started 500 ms in)", dur, talk)
	}
	// Channel 0: the trunk's level throughout (allow 200 ms of start-up).
	if !pcmLevel(w.Trunk[200*perMs:], alawDecode(trunkByte)) {
		t.Error("channel 0 is not the trunk's audio")
	}
	// Channel 1: the consumer's second of audio near the start, then silence.
	first, last := -1, -1
	for i, v := range w.Consumer {
		if sameLevel(int(v), alawDecode(consumerByte)) {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 {
		t.Fatal("channel 1 never carries the consumer's audio")
	}
	if first > 400*perMs {
		t.Errorf("consumer audio starts %d ms into the recording", first/perMs)
	}
	if span := (last - first) / perMs; span < 800 || span > 1200 {
		t.Errorf("consumer audio spans %d ms, want about 1000", span)
	}
	if !pcmLevel(w.Consumer[first:last], alawDecode(consumerByte)) {
		t.Error("consumer audio on channel 1 is broken up")
	}
	if last+300*perMs < len(w.Consumer) && !quiet(w.Consumer[last+100*perMs:]) {
		t.Error("channel 1 is not silent after the consumer stopped (trunk audio leaks?)")
	}
}

// TestControlAPIMisc: handoff is reserved (501 for the owner, 404 for anyone else) and
// leaves the call alone; idempotency keys are scoped to the consumer.
func TestControlAPIMisc(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	e.putTrunk(e.voiceCtl, "sim", trunkSpec(tr, "udp"))

	t.Run("handoff_501", func(t *testing.T) {
		t.Parallel()
		n := "+919839000001"
		tr.SetScript(n, answered(50*time.Millisecond, 0))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), c.Id, "answer"); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"target_consumer": voiceID, "stream_url": e.voice.StreamURL("handoff")})
		path := "/v1/calls/" + c.Id + "/handoff"
		hdr := http.Header{"Content-Type": {"application/json"}}
		code, resp, err := e.agencyCtl.Do(context.Background(), http.MethodPost, path, body, hdr)
		if er := parseError(resp); err != nil || code != http.StatusNotImplemented || er == nil || er.Code != "not_implemented" {
			t.Errorf("owner handoff %v %d %s", err, code, resp)
		}
		if code, _, _ := e.voiceCtl.Do(context.Background(), http.MethodPost, path, body, hdr); code != http.StatusNotFound {
			t.Errorf("other consumer handoff %d", code)
		}
		if code, _, _ := e.agencyCtl.Do(context.Background(), http.MethodPost, "/v1/calls/call_01M9AAJ498H9V6X26QANF0GZW1/handoff", body, hdr); code != http.StatusNotFound {
			t.Errorf("unknown call handoff %d", code)
		}
		if _, v := getCall(t, e.agencyCtl, c.Id); v == nil || v.State != "answered" {
			t.Errorf("call after handoff %+v", v)
		}
		_, _ = e.agencyCtl.Hangup(context.Background(), c.Id)
		hangup(t, e.agency, c.Id, "completed", "", "local")
	})

	t.Run("url_allowlist", func(t *testing.T) {
		t.Parallel()
		n := "+919839000004"
		tr.SetScript(n, simtrunk.Answer(0))
		for _, tc := range []struct {
			name string
			mod  func(*api.CallCreateRequest)
		}{
			// The other consumer's stream endpoint, and a host nobody allowed.
			{"stream_other_consumer", func(r *api.CallCreateRequest) { r.StreamUrl = e.voice.StreamURL("steal") }},
			{"stream_foreign_host", func(r *api.CallCreateRequest) { r.StreamUrl = "ws://203.0.113.9/media?token=secret" }},
			{"callback_foreign_host", func(r *api.CallCreateRequest) {
				r.CallbackUrls = &api.CommonCallbackUrls{Default: ptr("http://169.254.169.254/latest")}
			}},
		} {
			req := dialReq(e.agency, "sim", n, "url")
			tc.mod(&req)
			r := dial(t, e.agencyCtl, req, "")
			if r.status != http.StatusUnprocessableEntity || r.err == nil || r.err.Code != "url_not_allowed" {
				t.Errorf("%s: %d %s", tc.name, r.status, r.body)
			}
			if strings.Contains(string(r.body), "token=secret") {
				t.Errorf("%s: error echoes the URL query", tc.name)
			}
		}
		noInvite(t, tr, n)
		url := "http://203.0.113.9/offers"
		res, err := e.agencyCtl.PutDID(context.Background(), "+918000000301", api.DidPutRequest{TrunkId: "sim", OfferUrl: &url})
		if er := parseError(res.Body); err != nil || res.StatusCode() != http.StatusUnprocessableEntity || er == nil || er.Code != "url_not_allowed" {
			t.Errorf("DID offer_url: %v %d %s", err, res.StatusCode(), res.Body)
		}
	})

	t.Run("idempotency_key_per_consumer", func(t *testing.T) {
		t.Parallel()
		tr.SetScript("+919839000002", simtrunk.RingForever())
		tr.SetScript("+919839000003", simtrunk.RingForever())
		a := dial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919839000002", "i1"), "shared-key")
		v := dial(t, e.voiceCtl, dialReq(e.voice, "sim", "+919839000003", "i2"), "shared-key")
		if a.status != http.StatusCreated || v.status != http.StatusCreated || a.call.Id == v.call.Id ||
			v.header.Get("Idempotent-Replayed") == "true" {
			t.Fatalf("agency %d %s, voice-core %d %s", a.status, a.body, v.status, v.body)
		}
		if v.call.Consumer != voiceID || v.call.To != "+919839000003" {
			t.Errorf("voice-core got %+v", v.call)
		}
		// Each consumer's replay returns its own call.
		if again := dial(t, e.voiceCtl, dialReq(e.voice, "sim", "+919839000003", "i2"), "shared-key"); again.call == nil || again.call.Id != v.call.Id {
			t.Errorf("voice-core replay %d %s", again.status, again.body)
		}
		e.endAll(t, a.call.Id)
		_, _ = e.voiceCtl.Hangup(context.Background(), v.call.Id)
		hangup(t, e.voice, v.call.Id, "canceled", "", "local")
	})
}
