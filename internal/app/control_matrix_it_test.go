package app

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// documentedErrors returns every (operationId, status, error code) the OpenAPI document
// promises: each error response's description names its codes ("a, b or c").
func documentedErrors(t *testing.T) map[string]bool {
	t.Helper()
	o, err := contract.ControlAPI()
	if err != nil {
		t.Fatal(err)
	}
	split := regexp.MustCompile(`,\s*|\s+or\s+`)
	out := map[string]bool{}
	for p := o.Model().Paths.PathItems.First(); p != nil; p = p.Next() {
		for m := p.Value().GetOperations().First(); m != nil; m = m.Next() {
			op := m.Value()
			if op.Responses == nil {
				continue
			}
			for r := op.Responses.Codes.First(); r != nil; r = r.Next() {
				status, err := strconv.Atoi(r.Key())
				if err != nil || status < 400 {
					continue
				}
				for _, code := range split.Split(strings.TrimSpace(r.Value().Description), -1) {
					out[fmt.Sprintf("%s %d %s", op.OperationId, status, code)] = true
				}
			}
		}
	}
	if len(out) < 40 {
		t.Fatalf("only %d documented error responses parsed: %v", len(out), out)
	}
	return out
}

// TestControlErrorMatrix drives every control API operation into every error code its
// OpenAPI responses document, against the real backends (call manager, trunk registry,
// DID table, limiter, drain) wired by New, with a simulated trunk. Each response is
// validated against the document by the fake consumer's client (an undocumented status
// or body fails the test). internal_error is the one code left out: no real backend
// returns it on purpose (the control package's unit tests cover it with failing fakes).
func TestControlErrorMatrix(t *testing.T) {
	e := newITEdge(t, itConfig{cfg: func(c *config.Config) {
		v := c.Consumers[itVoice]
		v.MaxChannels, v.ReservedChannels = 1, 0
		v.RecordingBucket = "" // voice-core cannot record
		c.Consumers[itVoice] = v
		a := c.Consumers[itAgency]
		a.DIDPrefixes = []string{"+918000000"} // ADR 0039
		c.Consumers[itAgency] = a
		c.DialResponseTimeout = 700 * time.Millisecond
	}})
	ctx := itCtx(t, 90*time.Second)
	want := documentedErrors(t)
	var mu sync.Mutex
	seen := map[string]bool{}
	ag, vc := e.agencyCtl, e.voiceCtl
	anon := e.agency.ControlWithToken(e.app.ControlURL(), "")
	bad := e.agency.ControlWithToken(e.app.ControlURL(), "gtk_wrong_token_0123456789abcdefghijklmnop")

	// expect sends a request and requires this status and error code.
	expect := func(t *testing.T, op string, ctl *fakeconsumer.Control, method, path string, body any, hdr http.Header, status int, code string) []byte {
		t.Helper()
		got, ec, b := raw(t, ctl, method, path, body, hdr)
		if got != status || ec != code {
			t.Errorf("%s %s %s: got %d %q, want %d %q: %s", op, method, path, got, ec, status, code, b)
			return b
		}
		mu.Lock()
		seen[fmt.Sprintf("%s %d %s", op, status, code)] = true
		mu.Unlock()
		return b
	}

	spec := e.trunkSpec()
	spec.AllowedPrefixes = &[]api.CommonE164Prefix{"+91"}
	e.putTrunk(ag, "sim", spec)
	one := e.trunkSpec()
	one.MaxChannels = 1
	e.putTrunk(ag, "one", one)
	e.putTrunk(vc, "vsim", e.trunkSpec())
	mute, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.1", DisableTCP: true, OptionsCode: simtrunk.OptionsNoAnswer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mute.Close() })
	muteSpec := e.trunkSpec()
	mport := int(mute.UDPAddr().Port())
	muteSpec.Port = &mport
	muteSpec.Options = &api.TrunkOptions{Enabled: itPtr(true), IntervalS: itPtr(10)}
	e.putTrunk(ag, "mute", muteSpec)

	dialBody := func(trunk, to, label string) api.CallCreateRequest {
		return itDialReq(e.agency, trunk, to, label)
	}
	const missingCall = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"

	// --- createCall ---
	expect(t, "createCall", ag, "POST", "/v1/calls", `{"to":"+919800000000"}`, nil, 400, "invalid_request")
	expect(t, "createCall", anon, "POST", "/v1/calls", dialBody("sim", "+919800000000", "x"), nil, 401, unauth)
	expect(t, "createCall", bad, "POST", "/v1/calls", dialBody("sim", "+919800000000", "x"), nil, 401, unauth)
	expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("sim", "+447700900123", "x"), nil, 403, "destination_not_allowed")
	expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("nope", "+919800000000", "x"), nil, 404, "not_found")
	badURL := dialBody("sim", "+919800000000", "x")
	badURL.StreamUrl = "wss://evil.example/stream"
	expect(t, "createCall", ag, "POST", "/v1/calls", badURL, nil, 422, "url_not_allowed")
	// Idempotency: a different body under a used key.
	e.tr.SetScript("+919800000001", simtrunk.RingForever())
	key := http.Header{"Idempotency-Key": {"matrix-key-1"}}
	b := expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("sim", "+919800000001", "ring"), key, 201, "")
	ringing := callID(t, b)
	expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("sim", "+919800000002", "ring"), key, 409, "idempotency_conflict")
	// Trunk answers before any 1xx.
	e.tr.SetScript("+919800000003", simtrunk.Script{NoTrying: true, Final: simtrunk.Final{Code: 403}})
	expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("sim", "+919800000003", "x"), nil, 502, "refused")
	e.tr.SetScript("+919800000004", simtrunk.Script{NoTrying: true, Challenge: &simtrunk.Challenge{Code: 407, AlwaysReject: true}, Final: simtrunk.Final{Code: 200}})
	expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("sim", "+919800000004", "x"), nil, 502, "auth_rejected")
	e.tr.SetScript("+919800000005", simtrunk.Script{NoTrying: true, Final: simtrunk.Final{Code: 429, RetryAfter: 7}})
	rb := expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("sim", "+919800000005", "x"), nil, 429, "rate_limited")
	if pe := parseItErr(rb); pe == nil || pe.RetryAfterS == nil || *pe.RetryAfterS != 7 {
		t.Errorf("rate_limited retry_after_s: %s", rb)
	}
	e.tr.SetScript("+919800000006", simtrunk.NoResponse())
	expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("sim", "+919800000006", "x"), nil, 504, "not_sent")
	// Capacity: the one-channel trunk is busy.
	e.tr.SetScript("+919800000007", simtrunk.RingForever())
	expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("one", "+919800000007", "one"), nil, 201, "")
	cb := expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("one", "+919800000007", "one2"), nil, 503, "capacity_exceeded")
	if pe := parseItErr(cb); pe == nil || pe.Details["limit"] != "trunk_channels" {
		t.Errorf("capacity details: %s", cb)
	}
	// Quota: voice-core may run one call.
	vb := itDialReq(e.voice, "vsim", "+919800000008", "v")
	e.tr.SetScript("+919800000008", simtrunk.RingForever())
	b = expect(t, "createCall", vc, "POST", "/v1/calls", vb, nil, 201, "")
	voiceCall := callID(t, b)
	qb := expect(t, "createCall", vc, "POST", "/v1/calls", itDialReq(e.voice, "vsim", "+919800000009", "v2"), nil, 429, "quota_exceeded")
	if pe := parseItErr(qb); pe == nil || pe.Details["limit"] != "consumer_channels" {
		t.Errorf("quota details: %s", qb)
	}
	// voice-core has no recording bucket: record at dial is invalid.
	rec := itDialReq(e.voice, "vsim", "+919800000009", "v2")
	rec.Record = itPtr(true)
	expect(t, "createCall", vc, "POST", "/v1/calls", rec, nil, 400, "invalid_request")
	// Trunk down after three failed probes.
	itEventually(t, 10*time.Second, "mute trunk down", func() bool {
		r, err := ag.GetTrunk(ctx, "mute")
		return err == nil && r.JSON200 != nil && r.JSON200.State == "down"
	})
	expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("mute", "+919800000010", "x"), nil, 503, "trunk_down")

	// --- getCall, hangUpCall ---
	for _, op := range []struct{ id, method, path string }{
		{"getCall", "GET", "/v1/calls/"},
		{"hangUpCall", "DELETE", "/v1/calls/"},
		{"startRecording", "POST", "/v1/calls/%s/recording"},
		{"getRecording", "GET", "/v1/calls/%s/recording"},
	} {
		path := op.path + missingCall
		if strings.Contains(op.path, "%s") {
			path = fmt.Sprintf(op.path, missingCall)
		}
		expect(t, op.id, anon, op.method, path, nil, nil, 401, unauth)
		expect(t, op.id, ag, op.method, path, nil, nil, 404, "not_found")
		// Another consumer's call is not found either.
		vpath := strings.Replace(path, missingCall, voiceCall, 1)
		expect(t, op.id, ag, op.method, vpath, nil, nil, 404, "not_found")
	}
	// startRecording on a call of a consumer without a bucket: conflict.
	cr := expect(t, "startRecording", vc, "POST", "/v1/calls/"+voiceCall+"/recording", nil, nil, 409, "conflict")
	if pe := parseItErr(cr); pe == nil || pe.Details["reason"] != "no_recording_bucket" {
		t.Errorf("startRecording conflict details: %s", cr)
	}
	// getRecording on a live call that records: conflict while recording.
	expect(t, "startRecording", ag, "POST", "/v1/calls/"+ringing+"/recording", nil, nil, 202, "")
	gr := expect(t, "getRecording", ag, "GET", "/v1/calls/"+ringing+"/recording", nil, nil, 409, "conflict")
	if pe := parseItErr(gr); pe == nil || pe.Details["recording_status"] == nil || pe.RetryAfterS == nil {
		t.Errorf("getRecording conflict: %s", gr)
	}

	// --- handoffCall ---
	hb := map[string]any{"target_consumer": itVoice, "stream_url": e.voice.StreamURL("h")}
	expect(t, "handoffCall", anon, "POST", "/v1/calls/"+ringing+"/handoff", hb, nil, 401, unauth)
	expect(t, "handoffCall", vc, "POST", "/v1/calls/"+ringing+"/handoff", hb, nil, 404, "not_found")
	expect(t, "handoffCall", ag, "POST", "/v1/calls/"+ringing+"/handoff", hb, nil, 501, "not_implemented")

	// --- trunks ---
	expect(t, "listTrunks", ag, "GET", "/v1/trunks?cursor=garbage", nil, nil, 400, "invalid_request")
	expect(t, "listTrunks", ag, "GET", "/v1/trunks?limit=0", nil, nil, 400, "invalid_request")
	expect(t, "listTrunks", anon, "GET", "/v1/trunks", nil, nil, 401, unauth)
	badPort := e.trunkSpec()
	badPort.Port = itPtr(70000)
	expect(t, "putTrunk", ag, "PUT", "/v1/trunks/bad", badPort, nil, 400, "invalid_request")
	expect(t, "putTrunk", anon, "PUT", "/v1/trunks/bad", e.trunkSpec(), nil, 401, unauth)
	for _, host := range []string{"10.1.2.3", "169.254.169.254", "0.0.0.0", "host.invalid"} {
		h := e.trunkSpec()
		h.Host = host
		expect(t, "putTrunk", ag, "PUT", "/v1/trunks/bad", h, nil, 422, "invalid_trunk_host")
	}
	expect(t, "getTrunk", anon, "GET", "/v1/trunks/sim", nil, nil, 401, unauth)
	expect(t, "getTrunk", vc, "GET", "/v1/trunks/sim", nil, nil, 404, "not_found")
	expect(t, "deleteTrunk", anon, "DELETE", "/v1/trunks/sim", nil, nil, 401, unauth)
	expect(t, "deleteTrunk", vc, "DELETE", "/v1/trunks/sim", nil, nil, 404, "not_found")
	expect(t, "checkTrunk", anon, "POST", "/v1/trunks/sim/check", nil, nil, 401, unauth)
	expect(t, "checkTrunk", vc, "POST", "/v1/trunks/sim/check", nil, nil, 404, "not_found")

	// --- DIDs ---
	offer := e.agency.OfferURL()
	did := api.DidPutRequest{TrunkId: "sim", OfferUrl: &offer}
	expect(t, "putDid", ag, "PUT", "/v1/dids/+918000000001", did, nil, 201, "")
	expect(t, "deleteTrunk", ag, "DELETE", "/v1/trunks/sim", nil, nil, 409, "conflict")
	expect(t, "putDid", ag, "PUT", "/v1/dids/+918000000002", map[string]any{"trunk_id": "sim", "offer_url": "not a url"}, nil, 400, "invalid_request")
	expect(t, "putDid", ag, "PUT", "/v1/dids/12345", did, nil, 400, "invalid_request")
	expect(t, "putDid", anon, "PUT", "/v1/dids/+918000000002", did, nil, 401, unauth)
	expect(t, "putDid", ag, "PUT", "/v1/dids/+918000000002", api.DidPutRequest{TrunkId: "nope", OfferUrl: &offer}, nil, 404, "not_found")
	expect(t, "putDid", ag, "PUT", "/v1/dids/+918100000001", did, nil, 403, "destination_not_allowed")
	voffer := e.voice.OfferURL()
	expect(t, "putDid", vc, "PUT", "/v1/dids/+918000000001", api.DidPutRequest{TrunkId: "vsim", OfferUrl: &voffer}, nil, 409, "did_owned_by_other_consumer")
	evil := "https://evil.example/offer"
	expect(t, "putDid", ag, "PUT", "/v1/dids/+918000000002", api.DidPutRequest{TrunkId: "sim", OfferUrl: &evil}, nil, 422, "url_not_allowed")
	expect(t, "getDid", anon, "GET", "/v1/dids/+918000000001", nil, nil, 401, unauth)
	expect(t, "getDid", vc, "GET", "/v1/dids/+918000000001", nil, nil, 404, "not_found")
	expect(t, "deleteDid", anon, "DELETE", "/v1/dids/+918000000001", nil, nil, 401, unauth)
	expect(t, "deleteDid", vc, "DELETE", "/v1/dids/+918000000001", nil, nil, 404, "not_found")
	expect(t, "listDids", ag, "GET", "/v1/dids?cursor=garbage", nil, nil, 400, "invalid_request")
	expect(t, "listDids", anon, "GET", "/v1/dids", nil, nil, 401, unauth)

	// --- health and drain ---
	expect(t, "getHealth", bad, "GET", "/v1/health", nil, nil, 401, unauth)
	expect(t, "startDrain", ag, "POST", "/v1/admin/drain", map[string]any{}, nil, 401, unauth)
	expect(t, "startDrain", anon, "POST", "/v1/admin/drain", map[string]any{}, nil, 401, unauth)
	expect(t, "startDrain", e.adminCtl, "POST", "/v1/admin/drain", map[string]any{"deadline_s": -1}, nil, 400, "invalid_request")
	expect(t, "startDrain", e.adminCtl, "POST", "/v1/admin/drain", map[string]any{"deadline_s": 30}, nil, 202, "")
	expect(t, "createCall", ag, "POST", "/v1/calls", dialBody("sim", "+919800000011", "x"), nil, 503, "draining")

	// --- failed-authentication throttle (ADR 0041), last: it holds this source address ---
	// Every operation answers a failing token with 429 rate_limited once the address has
	// used its failed-token budget; a valid token from the same address is still accepted.
	// Each try first spends one more failure, so a budget slot that refilled in between
	// cannot turn the bad token's answer into a 401.
	for range 25 {
		raw(t, bad, "GET", "/v1/trunks", nil, nil)
	}
	for _, op := range []struct {
		id, method, path string
		ctl              *fakeconsumer.Control
	}{
		{"createCall", "POST", "/v1/calls", ag}, {"getCall", "GET", "/v1/calls/" + missingCall, ag},
		{"hangUpCall", "DELETE", "/v1/calls/" + missingCall, ag},
		{"startRecording", "POST", "/v1/calls/" + missingCall + "/recording", ag},
		{"getRecording", "GET", "/v1/calls/" + missingCall + "/recording", ag},
		{"handoffCall", "POST", "/v1/calls/" + missingCall + "/handoff", ag},
		{"listTrunks", "GET", "/v1/trunks", ag}, {"putTrunk", "PUT", "/v1/trunks/sim", ag},
		{"getTrunk", "GET", "/v1/trunks/sim", ag}, {"deleteTrunk", "DELETE", "/v1/trunks/sim", ag},
		{"checkTrunk", "POST", "/v1/trunks/sim/check", ag}, {"listDids", "GET", "/v1/dids", ag},
		{"putDid", "PUT", "/v1/dids/+918000000003", ag}, {"getDid", "GET", "/v1/dids/+918000000001", ag},
		{"deleteDid", "DELETE", "/v1/dids/+918000000001", ag}, {"getHealth", "GET", "/v1/health", ag},
		{"startDrain", "POST", "/v1/admin/drain", e.adminCtl},
	} {
		var got int
		var ec string
		for range 3 {
			raw(t, bad, "GET", "/v1/trunks", nil, nil)
			if got, ec, _ = raw(t, bad, op.method, op.path, nil, nil); got == 429 {
				break
			}
		}
		if got != 429 || ec != "rate_limited" {
			t.Errorf("%s from a throttled address: %d %q, want 429 rate_limited", op.id, got, ec)
			continue
		}
		seen[op.id+" 429 rate_limited"] = true
		if op.method == "GET" {
			if got, ec, _ := raw(t, op.ctl, op.method, op.path, nil, nil); got == 429 {
				t.Errorf("%s with a valid token from a throttled address: %d %q", op.id, got, ec)
			}
		}
	}

	var missing []string
	for k := range want {
		if !seen[k] && !strings.HasSuffix(k, " 500 internal_error") {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	t.Logf("%d documented error responses, %d distinct responses produced", len(want), len(seen))
	if len(missing) > 0 {
		t.Errorf("documented error responses never produced by the real backends:\n%s", strings.Join(missing, "\n"))
	}
	for k := range seen {
		if strings.Contains(k, " 0 ") || strings.HasSuffix(k, " ") {
			continue
		}
		if !want[k] && !strings.Contains(k, " 20") {
			t.Errorf("produced but not documented: %s", k)
		}
	}
}

// unauth is the contract's 401 code (spelt as the contract spells it).
var unauth = string(core.ErrUnauthorized)

func callID(t *testing.T, body []byte) string {
	t.Helper()
	m := regexp.MustCompile(`"id":"(call_[0-9A-Z]+)"`).FindSubmatch(body)
	if m == nil {
		t.Fatalf("no call id in %s", body)
	}
	return string(m[1])
}
