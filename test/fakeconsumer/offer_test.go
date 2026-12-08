package fakeconsumer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/signing"
)

func TestOfferPolicies(t *testing.T) {
	yes, ref := true, "conv-1"
	tests := []struct {
		name   string
		set    func(c *Consumer)
		label  string
		status int
		check  func(t *testing.T, c *Consumer, body []byte)
	}{
		{"default streams to call id", nil, "default", 200, func(t *testing.T, c *Consumer, body []byte) {
			var a StreamAnswer
			mustJSON(t, body, &a)
			if a.Action != "stream" || a.StreamURL != c.StreamURL(callB) {
				t.Fatalf("answer %+v", a)
			}
		}},
		{"stream with options", func(c *Consumer) {
			c.SetOfferPolicy(c.Stream(StreamOptions{Label: "in-1", MaxDurationS: 60, Record: &yes, ClientRef: &ref,
				StreamParams: map[string]string{"agent": "a"}, CallbackURLs: map[string]string{"default": c.CallbackURLFor("in")}}))
		}, "default", 200, func(t *testing.T, c *Consumer, body []byte) {
			var a StreamAnswer
			mustJSON(t, body, &a)
			if a.StreamURL != c.StreamURL("in-1") || a.MaxDurationS != 60 || !*a.Record || a.StreamParams["agent"] != "a" {
				t.Fatalf("answer %+v", a)
			}
		}},
		{"reject", func(c *Consumer) { c.SetOfferPolicy(Reject(486)) }, "default", 200, func(t *testing.T, _ *Consumer, body []byte) {
			if string(body) != `{"action":"reject","sip_status":486}` {
				t.Fatalf("body %s", body)
			}
		}},
		{"per label", func(c *Consumer) { c.SetOfferPolicyFor("did-2", Reject(0)) }, "did-2", 200, func(t *testing.T, _ *Consumer, body []byte) {
			if string(body) != `{"action":"reject"}` {
				t.Fatalf("body %s", body)
			}
		}},
		{"invalid json", func(c *Consumer) { c.SetOfferPolicy(InvalidJSON()) }, "default", 200, func(t *testing.T, _ *Consumer, body []byte) {
			if json.Valid(body) {
				t.Fatalf("body %s is valid JSON", body)
			}
		}},
		{"raw 500", func(c *Consumer) { c.SetOfferPolicy(RawReply(500, nil)) }, "default", 500, nil},
		{"schema-invalid raw", func(c *Consumer) { c.SetOfferPolicy(RawReply(200, []byte(`{"action":"stream"}`))) }, "default", 200,
			func(t *testing.T, _ *Consumer, body []byte) {
				if contract.ValidateSchema("inbound-offer-response.json", body) == nil {
					t.Fatal("raw reply unexpectedly valid")
				}
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(t, Options{ConsumerID: "voice-core"})
			if tc.set != nil {
				tc.set(c)
			}
			code, body := newEdge(c).mustPost(t, c.OfferURLFor(tc.label), callback(c.ID(), callB, "inbound-offer", evtID(1), 1))
			if code != tc.status {
				t.Fatalf("status %d, want %d", code, tc.status)
			}
			if tc.check != nil {
				tc.check(t, c, body)
			}
			if tc.status != 200 {
				if len(c.Events("")) != 0 {
					t.Fatal("offer answered with an error recorded as accepted")
				}
				return
			}
			ev, err := c.WaitOffer(ctxT(t), nil)
			if err != nil || ev.CallID != callB || ev.Label != tc.label || ev.Event != "inbound-offer" {
				t.Fatalf("offer %+v, %v", ev, err)
			}
		})
	}
}

func TestOfferSlow(t *testing.T) {
	c := New(t, Options{ConsumerID: "voice-core"})
	c.SetOfferPolicy(Slow(150*time.Millisecond, Reject(486)))
	ed := newEdge(c)
	start := time.Now()
	code, _ := ed.mustPost(t, c.OfferURL(), callback(c.ID(), callB, "inbound-offer", evtID(1), 1))
	if code != 200 || time.Since(start) < 150*time.Millisecond {
		t.Fatalf("status %d after %v", code, time.Since(start))
	}

	// Beyond the edge's budget: the edge gives up and the offer is not recorded as accepted.
	c.SetOfferPolicy(Slow(5*time.Second, Reject(486)))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	const call2 = "call_01KBZ3W9ZZ8Y7X6W5V4T3S2R2Q"
	if _, _, err := ed.post(ctx, t, c.OfferURL(), callback(c.ID(), call2, "inbound-offer", evtID(2), 1)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v", err)
	}
	ds, err := c.WaitDeliveries(ctxT(t), call2, 1)
	if err != nil || ds[0].Status != 0 || !ds[0].Offer {
		t.Fatalf("deliveries %+v, %v", ds, err)
	}
	if len(c.Events(call2)) != 0 {
		t.Fatal("abandoned offer recorded")
	}
}

func TestOfferSignatureRequired(t *testing.T) {
	c := New(t, Options{ConsumerID: "voice-core"})
	code, _ := newEdge(c).mustPost(t, c.OfferURL(), callback(c.ID(), callB, "inbound-offer", evtID(1), 1), unsigned())
	if code != http.StatusUnauthorized {
		t.Fatalf("status %d", code)
	}
	if r := c.TakeRejections(); len(r) != 1 || r[0].Endpoint != "offer" || r[0].Kind != signing.KindMissingHeader {
		t.Fatalf("rejections %v", r)
	}
}

func TestOfferWrongEvent(t *testing.T) {
	c := New(t, Options{})
	code, _ := newEdge(c).mustPost(t, c.OfferURL(), callback(c.ID(), callA, "ringing", evtID(1), 1))
	if code != http.StatusBadRequest {
		t.Fatalf("status %d", code)
	}
	if v := c.TakeViolations(); len(v) != 1 || !strings.Contains(v[0].Msg, "sent to the offer endpoint") {
		t.Fatalf("violations %v", v)
	}
}

func TestOfferReplyBreakingContractIsFlagged(t *testing.T) {
	c := New(t, Options{ConsumerID: "voice-core"})
	c.SetOfferPolicy(func(Event) OfferReply { return OfferReply{Body: RejectAnswer{Action: "reject", SIPStatus: 487}} })
	newEdge(c).mustPost(t, c.OfferURL(), callback(c.ID(), callB, "inbound-offer", evtID(1), 1))
	if v := c.TakeViolations(); len(v) != 1 || !strings.Contains(v[0].Msg, "test bug") {
		t.Fatalf("violations %v", v)
	}
}

func mustJSON(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
}
