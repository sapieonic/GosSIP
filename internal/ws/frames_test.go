package ws

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"testing"

	apifiles "github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
)

func ptr[T any](v T) *T { return &v }

func testStart() *Start {
	return &Start{
		StreamID: "str_01KBZ3VVYVHHHHHHHHHHHHHHHH", CallID: "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7",
		Consumer: "agency", Direction: core.DirectionOutbound, From: "+918045671234", To: "+919812345678",
		TrunkID: "vobiz-mumbai-1", ClientRef: ptr("lead-48213"), Codec: CodecPCMA,
		StreamParams: map[string]string{"campaign": "diwali-2026"}, Record: true,
	}
}

func silence(n int) []byte { return bytes.Repeat([]byte{0xD5}, n) }

func validateEdge(t *testing.T, b []byte) {
	t.Helper()
	if err := contract.ValidateFrame(contract.EdgeToConsumer, b); err != nil {
		t.Fatalf("frame %s does not match its schema: %v", b, err)
	}
}

func TestEncodeEdgeFrameMatchesSchema(t *testing.T) {
	inbound := testStart()
	inbound.Direction = core.DirectionInbound
	inbound.DID = ptr("+919812345678")
	inbound.ClientRef = nil
	inbound.StreamParams = nil
	inbound.Codec = CodecPCMU
	tests := []struct {
		name string
		f    OutFrame
		seq  int64
		ts   int64
	}{
		{"start outbound", testStart(), 1, 0},
		{"start inbound nulls", inbound, 1, 0},
		{"start value", *testStart(), 7, 99}, // seq/ts forced to 1/0
		{"start resumed", resumedStart(48260), 7, 99},
		{"start resumed at 0", resumedStart(0), 1, 0},
		{"media", &Media{Payload: silence(FrameBytes)}, 2, 0},
		{"media value", Media{Payload: silence(FrameBytes)}, 9, 140},
		{"dtmf", &DTMF{Digit: "#", DurationMS: 160}, 3, 20},
		{"dtmf max", &DTMF{Digit: "D", DurationMS: MaxDTMFDuration}, 3, 20},
		{"mark played", &MarkEcho{Name: "utterance-17"}, 4, 40},
		{"mark cleared", &MarkEcho{Name: strings.Repeat("é", MaxMarkName), Cleared: true}, 5, 60},
		{"stop", &Stop{Reason: StopRemoteHangup}, 6, 60},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := EncodeEdgeFrame(tc.f, tc.seq, tc.ts)
			if err != nil {
				t.Fatal(err)
			}
			validateEdge(t, b)
		})
	}
	for _, r := range stopReasons {
		b, err := EncodeEdgeFrame(&Stop{Reason: r}, 2, 0)
		if err != nil {
			t.Fatal(err)
		}
		validateEdge(t, b)
	}
}

// TestStopReasonsMatchSchema: the stop reasons the edge sends are exactly the enum of
// ws-stop.json, so a new ending reason cannot be sent without a contract change.
func TestStopReasonsMatchSchema(t *testing.T) {
	b, err := fs.ReadFile(apifiles.Files, "schemas/ws-stop.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties struct {
			Reason struct {
				Enum []StopReason `json:"enum"`
			} `json:"reason"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(b, &schema); err != nil {
		t.Fatal(err)
	}
	got, want := slices.Sorted(slices.Values(stopReasons)), slices.Sorted(slices.Values(schema.Properties.Reason.Enum))
	if !slices.Equal(got, want) {
		t.Fatalf("stop reasons %v, schema enum %v", got, want)
	}
}

func TestStartForcesSequenceOne(t *testing.T) {
	b, err := EncodeEdgeFrame(testStart(), 42, 1000)
	if err != nil {
		t.Fatal(err)
	}
	ef, err := DecodeEdgeFrame(b)
	if err != nil {
		t.Fatal(err)
	}
	if ef.Sequence != 1 || ef.Timestamp != 0 {
		t.Fatalf("start got sequence %d timestamp %d", ef.Sequence, ef.Timestamp)
	}
	if !strings.Contains(string(b), `"did":null`) || !strings.Contains(string(b), `"media_format":{"encoding":"audio/x-alaw","sample_rate":8000,"channels":1,"frame_ms":20}`) {
		t.Fatalf("unexpected start encoding %s", b)
	}
}

func resumedStart(ms int64) *Start {
	s := testStart()
	s.StreamID = "str_01KBZ3S8EWHHHHHHHHHHHHHHHH"
	s.Resumed, s.PreviousStreamID, s.MediaTimeMS = true, "str_01KBZ3VVYVHHHHHHHHHHHHHHHH", ms
	return s
}

func TestResumedStartEncoding(t *testing.T) {
	b, err := EncodeEdgeFrame(resumedStart(48260), 42, 7)
	if err != nil {
		t.Fatal(err)
	}
	validateEdge(t, b)
	ef, err := DecodeEdgeFrame(b)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := ef.Frame.(*Start)
	if !ok || ef.Sequence != 1 || ef.Timestamp != 48260 || !st.Resumed ||
		st.PreviousStreamID != "str_01KBZ3VVYVHHHHHHHHHHHHHHHH" || st.MediaTimeMS != 48260 {
		t.Fatalf("decoded %+v %+v", ef, st)
	}
	first, err := EncodeEdgeFrame(testStart(), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(first), "resumed") || strings.Contains(string(first), "previous_stream_id") {
		t.Fatalf("first start carries resume fields: %s", first)
	}
}

func TestCheckOutFrameRejects(t *testing.T) {
	noPrev := resumedStart(20)
	noPrev.PreviousStreamID = ""
	prevOnly := testStart()
	prevOnly.PreviousStreamID = "str_01KBZ3VVYVHHHHHHHHHHHHHHHH"
	timeNotResumed := testStart()
	timeNotResumed.MediaTimeMS = 20
	negTime := resumedStart(-20)
	bad := testStart()
	bad.Codec = "opus"
	badDir := testStart()
	badDir.Direction = "sideways"
	tests := []struct {
		name string
		f    OutFrame
	}{
		{"start codec", bad},
		{"start direction", badDir},
		{"resumed without previous", noPrev},
		{"previous without resumed", prevOnly},
		{"media time when not resumed", timeNotResumed},
		{"negative media time", negTime},
		{"media short", &Media{Payload: silence(159)}},
		{"media long", &Media{Payload: silence(161)}},
		{"dtmf digit", &DTMF{Digit: "E"}},
		{"dtmf two digits", &DTMF{Digit: "12"}},
		{"dtmf duration", &DTMF{Digit: "1", DurationMS: MaxDTMFDuration + 1}},
		{"dtmf negative duration", &DTMF{Digit: "1", DurationMS: -1}},
		{"dtmf negative began", &DTMF{Digit: "1", BeganAt: ptr(int64(-1))}},
		{"mark empty", &MarkEcho{}},
		{"mark too long", &MarkEcho{Name: strings.Repeat("x", MaxMarkName+1)}},
		{"mark negative at", &MarkEcho{Name: "a", At: ptr(int64(-5))}},
		{"stop reason", &Stop{Reason: "bored"}},
		{"nil start", (*Start)(nil)},
		{"nil interface", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckOutFrame(tc.f); err == nil {
				t.Fatal("accepted")
			}
			if _, err := EncodeEdgeFrame(tc.f, 2, 0); err == nil {
				t.Fatal("encoded")
			}
		})
	}
}

// readFixture returns an embedded fixture from api/fixtures.
func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := fs.ReadFile(apifiles.Files, "fixtures/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func jsonEqual(t *testing.T, a, b []byte) {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(x, y) {
		t.Fatalf("JSON differs:\n got %s\nwant %s", a, b)
	}
}

func TestEdgeFixturesRoundTrip(t *testing.T) {
	for _, name := range []string{"ws-start.json", "ws-start-inbound.json", "ws-start-resumed.json", "ws-media-from-edge.json", "ws-dtmf.json",
		"ws-mark-from-edge.json", "ws-mark-from-edge-cleared.json", "ws-stop.json", "ws-stop-session-expired.json"} {
		t.Run(name, func(t *testing.T) {
			raw := readFixture(t, name)
			ef, err := DecodeEdgeFrame(raw)
			if err != nil {
				t.Fatal(err)
			}
			out, err := EncodeEdgeFrame(ef.Frame, ef.Sequence, ef.Timestamp)
			if err != nil {
				t.Fatal(err)
			}
			validateEdge(t, out)
			jsonEqual(t, out, raw)
		})
	}
}

func TestConsumerFixturesRoundTrip(t *testing.T) {
	for _, name := range []string{"ws-media-from-consumer.json", "ws-mark-from-consumer.json", "ws-clear.json"} {
		t.Run(name, func(t *testing.T) {
			raw := readFixture(t, name)
			f, err := DecodeConsumerFrame(raw)
			if err != nil {
				t.Fatal(err)
			}
			out, err := EncodeConsumerFrame(f)
			if err != nil {
				t.Fatal(err)
			}
			if err := contract.ValidateFrame(contract.ConsumerToEdge, out); err != nil {
				t.Fatal(err)
			}
			jsonEqual(t, out, raw)
		})
	}
}

func b64(n int) string { return base64.StdEncoding.EncodeToString(silence(n)) }

func TestDecodeConsumerFrame(t *testing.T) {
	valid := []struct {
		name string
		in   string
		want InFrame
	}{
		{"media one byte", `{"event":"media","payload":"1Q=="}`, InMedia{Payload: []byte{0xD5}}},
		{"media two bytes", `{"event":"media","payload":"1dU="}`, InMedia{Payload: silence(2)}},
		{"media max", `{"event":"media","payload":"` + b64(MaxConsumerPayload) + `"}`, InMedia{Payload: silence(MaxConsumerPayload)}},
		{"media key order", `{"payload":"1dXV","event":"media"}`, InMedia{Payload: silence(3)}},
		{"whitespace", " {\n\t\"event\" : \"clear\" } \n", InClear{}},
		{"mark", `{"event":"mark","name":"utterance-17"}`, InMark{Name: "utterance-17"}},
		{"mark unicode max", `{"event":"mark","name":"` + strings.Repeat("é", 256) + `"}`, InMark{Name: strings.Repeat("é", 256)}},
		{"mark escaped", `{"event":"mark","name":"aA"}`, InMark{Name: "aA"}},
		{"clear", `{"event":"clear"}`, InClear{}},
		{"escaped event", `{"event":"clear"}`, InClear{}},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeConsumerFrame([]byte(tc.in))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %#v want %#v", got, tc.want)
			}
			if err := contract.ValidateFrame(contract.ConsumerToEdge, []byte(tc.in)); err != nil {
				t.Fatalf("schema disagrees: %v", err)
			}
		})
	}

	invalidCases := []struct {
		name   string
		in     string
		reason InvalidReason
	}{
		{"empty", ``, InvalidJSON},
		{"not json", `hello`, InvalidJSON},
		{"array", `[{"event":"clear"}]`, InvalidJSON},
		{"string", `"clear"`, InvalidJSON},
		{"null", `null`, InvalidJSON},
		{"truncated", `{"event":"clear"`, InvalidJSON},
		{"trailing", `{"event":"clear"}{}`, InvalidJSON},
		{"trailing garbage", `{"event":"clear"} x`, InvalidJSON},
		{"missing event", `{"name":"x"}`, InvalidEvent},
		{"event number", `{"event":1}`, InvalidEvent},
		{"event null", `{"event":null}`, InvalidEvent},
		{"event case", `{"event":"Clear"}`, InvalidEvent},
		{"edge-only stop", `{"event":"stop","sequence":2,"timestamp":0,"reason":"remote_hangup"}`, InvalidEvent},
		{"edge-only start", `{"event":"start"}`, InvalidEvent},
		{"edge-only dtmf", `{"event":"dtmf","digit":"1"}`, InvalidEvent},
		{"unknown event", `{"event":"pause"}`, InvalidEvent},
		{"clear extra", `{"event":"clear","now":true}`, InvalidField},
		{"key case", `{"Event":"clear"}`, InvalidEvent},
		{"duplicate event", `{"event":"clear","event":"clear"}`, InvalidField},
		{"media extra", `{"event":"media","payload":"1Q==","sequence":2}`, InvalidField},
		{"media key case", `{"event":"media","Payload":"1Q=="}`, InvalidField},
		{"media missing payload", `{"event":"media"}`, InvalidMissing},
		{"media null payload", `{"event":"media","payload":null}`, InvalidValue},
		{"media number payload", `{"event":"media","payload":12}`, InvalidValue},
		{"media empty payload", `{"event":"media","payload":""}`, InvalidValue},
		{"media unpadded", `{"event":"media","payload":"1Q"}`, InvalidValue},
		{"media url alphabet", `{"event":"media","payload":"1_-="}`, InvalidValue},
		{"media newline", `{"event":"media","payload":"1dXV\n1dXV"}`, InvalidValue},
		{"media inner pad", `{"event":"media","payload":"1Q==1dXV"}`, InvalidValue},
		{"media triple pad", `{"event":"media","payload":"1==="}`, InvalidValue},
		{"media too long", `{"event":"media","payload":"` + b64(MaxConsumerPayload+1) + `"}`, InvalidTooLarge},
		{"media way too long", `{"event":"media","payload":"` + b64(30000) + `"}`, InvalidTooLarge},
		{"media duplicate payload", `{"event":"media","payload":"1Q==","payload":"1Q=="}`, InvalidField},
		{"mark missing name", `{"event":"mark"}`, InvalidMissing},
		{"mark empty name", `{"event":"mark","name":""}`, InvalidValue},
		{"mark long name", `{"event":"mark","name":"` + strings.Repeat("x", 257) + `"}`, InvalidValue},
		{"mark number name", `{"event":"mark","name":5}`, InvalidValue},
		{"mark echo fields", `{"event":"mark","name":"a","cleared":false}`, InvalidField},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeConsumerFrame([]byte(tc.in))
			if err == nil {
				t.Fatalf("accepted as %#v", got)
			}
			var ie *InvalidFrameError
			if !errors.As(err, &ie) {
				t.Fatalf("error %v is not an InvalidFrameError", err)
			}
			if ie.Reason != tc.reason {
				t.Fatalf("reason %q, want %q (%v)", ie.Reason, tc.reason, err)
			}
			switch tc.name {
			case "media duplicate payload", "duplicate event":
				return // the schema validator keeps the last duplicate; we are stricter
			case "media too long":
				// The schema's maxLength (21336 characters) admits 16001 and 16002 bytes; its
				// description and the decoder cap the payload at 16000 bytes.
				return
			}
			if contract.ValidateFrame(contract.ConsumerToEdge, []byte(tc.in)) == nil {
				t.Fatal("schema accepts a frame the decoder rejects")
			}
		})
	}
}

func TestEncodeConsumerFrameUnknown(t *testing.T) {
	if _, err := EncodeConsumerFrame(nil); err == nil {
		t.Fatal("encoded nil")
	}
}

func TestDecodeEdgeFrameErrors(t *testing.T) {
	for _, in := range []string{`nope`, `{"event":"clear"}`, `{"event":"media","payload":"!!"}`, `{"event":"dtmf","digit":5}`} {
		if _, err := DecodeEdgeFrame([]byte(in)); err == nil {
			t.Errorf("%s: accepted", in)
		}
	}
	// Open schema: unknown fields are ignored.
	ef, err := DecodeEdgeFrame([]byte(`{"event":"stop","sequence":9,"timestamp":180,"reason":"handoff","extra":1}`))
	if err != nil || ef.Sequence != 9 || ef.Timestamp != 180 || ef.Frame.(*Stop).Reason != StopHandoff {
		t.Fatalf("got %+v, %v", ef, err)
	}
}
