package callbacks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
)

func stamp(p Payload, seq int64) Payload {
	if e, ok := p.(*EdgeStarted); ok { // no per-call envelope, no sequence
		e.EventID, e.OccurredAt = NewEventID(), At(testEpoch.Add(1234567*time.Microsecond))
		return e
	}
	h := p.(CallPayload).Header()
	h.EventID = NewEventID()
	h.Sequence = seq
	h.OccurredAt = At(testEpoch.Add(1234567 * time.Microsecond))
	return p
}

func TestEncodeValidatesAgainstSchemas(t *testing.T) {
	stream, reject := ActionStream, ActionReject
	tests := []struct {
		name string
		p    Payload
	}{
		{"ringing 180", ringing(testCallA)},
		{"ringing 183 no client_ref", &Ringing{Envelope: Envelope{CallID: testCallA, Consumer: testConsumer}, Leg: testLeg(), SIPStatus: 183}},
		{"answer", answer(testCallA)},
		{"hangup busy", hangup(testCallA)},
		{"hangup completed, null reason/sip_status/q850", &Hangup{
			Envelope: Envelope{CallID: testCallA, Consumer: testConsumer, ClientRef: strPtr("x")},
			Leg:      testLeg(),
			Outcome: Outcome{
				Status: core.StatusCompleted, EndedBy: core.EndedByLocal, Answered: true, DurationS: 3, RingMS: 900, TalkMS: 2100,
				Timings:          Timings{CreatedAt: At(testEpoch), AnsweredAt: At(testEpoch.Add(900 * time.Millisecond)), EndedAt: At(testEpoch.Add(3 * time.Second))},
				RecordingPending: true,
			},
		}},
		{"hangup no_answer ring_timeout", &Hangup{
			Envelope: Envelope{CallID: testCallA, Consumer: testConsumer},
			Leg:      testLeg(),
			Outcome:  Outcome{Status: core.StatusNoAnswer, Reason: core.ReasonRingTimeout, SIPStatus: 487, EndedBy: core.EndedBySystem, RingMS: 45000, Timings: Timings{CreatedAt: At(testEpoch)}},
		}},
		{"recording defaults", &Recording{
			Envelope: Envelope{CallID: testCallA, Consumer: testConsumer, Direction: core.DirectionOutbound},
			Recording: RecordingInfo{
				Bucket: "agency-call-recordings", Key: "gossip/2026/12/08/" + testCallA + ".wav", Region: "ap-south-1",
				DurationMS: 122465, SizeBytes: 3918924, SHA256: strings.Repeat("ab", 32),
				StartedAt: At(testEpoch), EndedAt: At(testEpoch.Add(2 * time.Minute)),
			},
		}},
		{"recording failed", &Recording{
			Envelope: Envelope{CallID: testCallA, Consumer: testConsumer, Direction: core.DirectionInbound},
			Recording: RecordingInfo{
				Status: RecordingFailed, FailureReason: RecordingUploadGaveUp,
				Bucket: "agency-call-recordings", Key: "gossip/2026/12/08/" + testCallA + ".wav", Region: "ap-south-1",
				DurationMS: 5, SizeBytes: 3918924, SHA256: strings.Repeat("ab", 32), // not encoded
				StartedAt: At(testEpoch), EndedAt: At(testEpoch.Add(2 * time.Minute)),
			},
		}},
		{"inbound-status no answer", &InboundStatus{
			Envelope: Envelope{CallID: testCallB, Consumer: "voice-core"},
			DID:      "+918047112233", Leg: Leg{To: "+918047112233", From: "anonymous", TrunkID: "airtel-pri-1", SIPCallID: "a@b"},
			Outcome: Outcome{Status: core.StatusNoAnswer, Reason: core.ReasonOfferTimeout, SIPStatus: 480, EndedBy: core.EndedBySystem, RingMS: 4010, Timings: Timings{CreatedAt: At(testEpoch), EndedAt: At(testEpoch.Add(4 * time.Second))}},
			Offer:   OfferStats{}.Summary(nil),
		}},
		{"inbound-status streamed", &InboundStatus{
			Envelope: Envelope{CallID: testCallB, Consumer: "voice-core", ClientRef: strPtr("conv-1")},
			DID:      "+918047112233", Leg: Leg{To: "+918047112233", From: "+919900112233", TrunkID: "airtel-pri-1", SIPCallID: "a@b"},
			Outcome: Outcome{Status: core.StatusCompleted, EndedBy: core.EndedByRemote, Answered: true, DurationS: 1, TalkMS: 10, Q850: intPtr(16), Timings: Timings{CreatedAt: At(testEpoch)}},
			Offer:   OfferSummary{Action: &stream, HTTPStatus: intPtr(200), ResponseMS: new(int64)},
		}},
		{"inbound-status rejected", &InboundStatus{
			Envelope: Envelope{CallID: testCallB, Consumer: "voice-core"},
			DID:      "+918047112233", Leg: Leg{To: "+918047112233", From: "+919900112233", TrunkID: "airtel-pri-1", SIPCallID: "a@b"},
			Outcome: Outcome{Status: core.StatusCanceled, Reason: core.ReasonDeclined, SIPStatus: 603, EndedBy: core.EndedByLocal, Timings: Timings{CreatedAt: At(testEpoch)}},
			Offer:   OfferStats{HTTPStatus: 200, Responded: true, Elapsed: 35 * time.Millisecond}.Summary(&OfferAnswer{Action: reject}),
		}},
		{"inbound-offer", &InboundOffer{
			Envelope: Envelope{CallID: testCallB, Consumer: "voice-core"},
			DID:      "+918047112233", Leg: Leg{To: "+918047112233", From: "+919900112233", TrunkID: "airtel-pri-1", SIPCallID: "a@b"},
			OfferDeadlineAt: At(testEpoch.Add(4 * time.Second)),
		}},
		{"edge-started", &EdgeStarted{Consumer: testConsumer, BootID: testBoot}},
	}
	seen := map[EventName]bool{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := Encode(stamp(tt.p, 3))
			if err != nil {
				t.Fatal(err)
			}
			if err := contract.ValidateCallback(body); err != nil {
				t.Fatalf("schema: %v\n%s", err, body)
			}
			seen[tt.p.Name()] = true
			// Round trip: decode → encode gives the same bytes.
			back, err := Decode(body)
			if err != nil {
				t.Fatal(err)
			}
			again, err := Encode(back)
			if err != nil {
				t.Fatal(err)
			}
			if string(again) != string(body) {
				t.Fatalf("round trip differs:\n%s\n%s", body, again)
			}
		})
	}
	for _, ev := range []EventName{EventRinging, EventAnswer, EventHangup, EventRecording, EventInboundStatus, EventInboundOffer, EventEdgeStarted} {
		if !seen[ev] {
			t.Errorf("no encoder test for %s", ev)
		}
	}
}

// The recording schema ties the fields to the status: an uploaded recording has no
// failure_reason and all object fields; a failed one has a failure_reason and none.
func TestRecordingSchemaStatusFields(t *testing.T) {
	edit := func(raw []byte, f func(r map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		f(m["recording"].(map[string]any))
		b, _ := json.Marshal(m)
		return b
	}
	up := fixture(t, "callback-recording.json")
	failed := fixture(t, "callback-recording-failed.json")
	truncated := fixture(t, "callback-recording-truncated.json")
	noFlag := edit(up, func(r map[string]any) { delete(r, "truncated") }) // edges before the field
	for _, ok := range [][]byte{up, failed, truncated, noFlag} {
		if err := contract.ValidateCallback(ok); err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	bad := map[string][]byte{
		"uploaded with failure_reason": edit(up, func(r map[string]any) { r["failure_reason"] = "audio_lost" }),
		"uploaded without sha256":      edit(up, func(r map[string]any) { delete(r, "sha256") }),
		"failed without reason":        edit(failed, func(r map[string]any) { delete(r, "failure_reason") }),
		"failed with size_bytes":       edit(failed, func(r map[string]any) { r["size_bytes"] = 44 }),
		"unknown failure_reason":       edit(failed, func(r map[string]any) { r["failure_reason"] = "oops" }),
		"failed with truncated":        edit(failed, func(r map[string]any) { r["truncated"] = true }),
		"truncated not a boolean":      edit(up, func(r map[string]any) { r["truncated"] = "yes" }),
	}
	for name, b := range bad {
		if contract.ValidateCallback(b) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ev, err := Decode(failed)
	if err != nil {
		t.Fatal(err)
	}
	if r := ev.(*Recording).Recording; r.Status != RecordingFailed || r.FailureReason != RecordingUploadGaveUp {
		t.Fatalf("decoded %+v", r)
	}
}

func TestEncodeNullables(t *testing.T) {
	h := hangup(testCallA)
	h.Reason, h.SIPStatus, h.Q850 = core.ReasonNone, 0, nil
	body, err := Encode(stamp(h, 1))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"reason", "sip_status", "q850", "client_ref"} {
		if v, ok := m[k]; !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null", k, v, ok)
		}
	}
	if m["timings"].(map[string]any)["answered_at"] != nil {
		t.Error("timings.answered_at should be null")
	}
	if m["direction"] != "outbound" || m["event"] != "hangup" {
		t.Errorf("direction/event not normalised: %v %v", m["direction"], m["event"])
	}
}

func TestEncodeInvalidEventFailsSchema(t *testing.T) {
	r := ringing(testCallA)
	r.SIPStatus = 100
	body, err := Encode(stamp(r, 1))
	if err != nil {
		t.Fatal(err)
	}
	if contract.ValidateCallback(body) == nil {
		t.Fatal("sip_status 100 accepted")
	}
}

// TestFixturesRoundTrip decodes every callback fixture into the Go types and encodes it
// again: the JSON must be equal up to key order.
func TestFixturesRoundTrip(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "api", "fixtures", "callback-*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			p, err := Decode(raw)
			if err != nil {
				t.Fatal(err)
			}
			out, err := Encode(p)
			if err != nil {
				t.Fatal(err)
			}
			var want, got any
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("round trip differs:\nwant %s\ngot  %s", raw, out)
			}
		})
	}
}

func TestDecodeErrors(t *testing.T) {
	for _, in := range []string{`{`, `{"event":"nope"}`, `{"event":"hangup","sequence":"x"}`, `{"event":"hangup","timings":{"created_at":"yesterday"}}`} {
		if _, err := Decode([]byte(in)); err == nil {
			t.Errorf("Decode(%s) succeeded", in)
		}
	}
}

func TestTimestamp(t *testing.T) {
	ts := At(time.Date(2026, 12, 8, 15, 45, 30, 123456789, time.FixedZone("IST", 5*3600+1800)))
	if got := ts.String(); got != "2026-12-08T10:15:30.123Z" {
		t.Fatalf("String = %q", got)
	}
	if (Timestamp{}).String() != "" {
		t.Fatal("zero String not empty")
	}
}

func TestResolveURL(t *testing.T) {
	urls := CallbackURLs{Default: "d", Hangup: "h", InboundStatus: "is"}
	tests := []struct {
		ev       EventName
		urls     CallbackURLs
		consumer string
		want     string
	}{
		{EventHangup, urls, "c", "h"},
		{EventInboundStatus, urls, "c", "is"},
		{EventRinging, urls, "c", "d"},
		{EventRecording, CallbackURLs{Recording: "r"}, "c", "r"},
		{EventAnswer, CallbackURLs{Ringing: "r"}, "c", "c"},
		{EventAnswer, CallbackURLs{}, "", ""},
	}
	for _, tt := range tests {
		if got := ResolveURL(tt.ev, tt.urls, tt.consumer); got != tt.want {
			t.Errorf("ResolveURL(%s, %+v, %q) = %q, want %q", tt.ev, tt.urls, tt.consumer, got, tt.want)
		}
	}
}

func TestCallbackURLsJSONMatchesContract(t *testing.T) {
	raw := `{"default":"https://a/x","ringing":"https://a/r","answer":"https://a/a","hangup":"https://a/h","recording":"https://a/rec","inbound-status":"https://a/is"}`
	var u CallbackURLs
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&u); err != nil {
		t.Fatal(err)
	}
	if u.InboundStatus != "https://a/is" || u.Recording != "https://a/rec" {
		t.Fatalf("decoded %+v", u)
	}
}
