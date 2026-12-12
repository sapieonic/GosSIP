package offer

import (
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
	"time"

	apifiles "github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

const schema = "inbound-offer-response.json"

func fixtureOffer(t *testing.T) api.CallbackInboundOffer {
	t.Helper()
	raw, err := fs.ReadFile(apifiles.Files, "fixtures/callback-inbound-offer.json")
	if err != nil {
		t.Fatal(err)
	}
	var o api.CallbackInboundOffer
	if err := json.Unmarshal(raw, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestDecide(t *testing.T) {
	o := fixtureOffer(t)
	now := o.OfferDeadlineAt.Add(-3 * time.Second)
	const url = "wss://portal.test/gossip/media/0123456789abcdef0123456789abcdef"
	cases := []struct {
		name     string
		p        model.DIDPolicy
		body     string // "" for a hold
		valid    bool
		stream   bool
		wantMode model.MediaMode
		note     string
	}{
		{"stream echo", model.DIDPolicy{Action: model.PolicyStream, Mode: model.ModeEcho},
			`{"action":"stream","stream_url":"` + url + `","record":false,"client_ref":"tp-+918047112233"}`, true, true, model.ModeEcho, "stream, mode echo"},
		{"stream clip recorded", model.DIDPolicy{Action: model.PolicyStream, Mode: model.ModeClip, ClipID: "hello", Record: true, MaxDurationS: 120},
			`{"action":"stream","stream_url":"` + url + `","record":true,"max_duration_s":120,"client_ref":"tp-+918047112233"}`, true, true, model.ModeClip, "stream, mode clip"},
		{"stream duration clamped", model.DIDPolicy{Action: model.PolicyStream, Mode: model.ModeTone, MaxDurationS: 5},
			`{"action":"stream","stream_url":"` + url + `","record":false,"max_duration_s":10,"client_ref":"tp-+918047112233"}`, true, true, model.ModeTone, "stream, mode tone"},
		{"stream unknown mode is echo", model.DIDPolicy{Action: model.PolicyStream, Mode: "loud", MaxDurationS: 99999},
			`{"action":"stream","stream_url":"` + url + `","record":false,"max_duration_s":14400,"client_ref":"tp-+918047112233"}`, true, true, model.ModeEcho, "stream, mode echo"},
		{"reject 486", model.DIDPolicy{Action: model.PolicyReject, RejectStatus: 486}, `{"action":"reject","sip_status":486}`, true, false, "", "reject 486"},
		{"reject 403", model.DIDPolicy{Action: model.PolicyReject, RejectStatus: 403}, `{"action":"reject","sip_status":403}`, true, false, "", "reject 403"},
		{"reject 503", model.DIDPolicy{Action: model.PolicyReject, RejectStatus: 503}, `{"action":"reject","sip_status":503}`, true, false, "", "reject 503"},
		{"reject bad status", model.DIDPolicy{Action: model.PolicyReject, RejectStatus: 500}, `{"action":"reject","sip_status":603}`, true, false, "", "not allowed"},
		{"no answer", model.DIDPolicy{Action: model.PolicyNoAnswer}, "", false, false, "", "holding until the offer deadline"},
		{"invalid", model.DIDPolicy{Action: model.PolicyInvalid}, `{"action":"stream"}`, false, false, "", "invalid answer"},
		{"no policy", model.DIDPolicy{}, `{"action":"reject","sip_status":480}`, true, false, "", "no policy for DID"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var gotMode model.MediaMode
			var gotClip string
			calls := 0
			d := Decide(o, c.p, now, func(m model.MediaMode, clip string) string {
				calls++
				gotMode, gotClip = m, clip
				return url
			})
			if c.body == "" {
				if !d.Hold || d.Status != 0 || d.Body != nil {
					t.Fatalf("want a hold, got %+v", d)
				}
			} else if d.Hold || d.Status != 200 || string(d.Body) != c.body {
				t.Fatalf("got %d %s hold=%v, want 200 %s", d.Status, d.Body, d.Hold, c.body)
			}
			if !strings.Contains(d.Note, c.note) {
				t.Fatalf("note %q, want %q", d.Note, c.note)
			}
			if c.stream != (calls == 1) || (c.stream && (gotMode != c.wantMode || gotClip != c.p.ClipID)) {
				t.Fatalf("newStream called %d times with %q %q", calls, gotMode, gotClip)
			}
			if c.body != "" {
				err := contract.ValidateSchema(schema, d.Body)
				if c.valid && err != nil {
					t.Fatalf("answer fails %s: %v", schema, err)
				}
				if !c.valid && err == nil {
					t.Fatalf("the invalid answer passes %s", schema)
				}
			}
		})
	}
}

func TestDecideHoldAfterDeadline(t *testing.T) {
	o := fixtureOffer(t)
	p := model.DIDPolicy{Action: model.PolicyNoAnswer}
	never := func(model.MediaMode, string) string { t.Fatal("newStream called"); return "" }
	if d := Decide(o, p, o.OfferDeadlineAt.Add(-time.Millisecond), never); !d.Hold || strings.Contains(d.Note, "passed") {
		t.Fatalf("before the deadline: %+v", d)
	}
	if d := Decide(o, p, o.OfferDeadlineAt, never); !d.Hold || !strings.Contains(d.Note, "already passed") {
		t.Fatalf("at the deadline: %+v", d)
	}
}
