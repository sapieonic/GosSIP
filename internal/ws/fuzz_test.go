package ws

import (
	"io/fs"
	"reflect"
	"strings"
	"testing"

	apifiles "github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/internal/contract"
)

// FuzzDecodeConsumerFrame checks that the strict decoder never panics, that everything it
// accepts also matches the consumer → edge schema, and that accepted frames round-trip.
func FuzzDecodeConsumerFrame(f *testing.F) {
	names, _ := fs.Glob(apifiles.Files, "fixtures/ws-*.json")
	for _, n := range names {
		b, _ := fs.ReadFile(apifiles.Files, n)
		f.Add(b)
	}
	for _, s := range []string{
		`{"event":"media","payload":"1Q=="}`, `{"event":"media","payload":"1dU="}`,
		`{"event":"mark","name":"a"}`, `{"event":"clear"}`, `{"event":"clear","event":"clear"}`,
		`{"Event":"clear"}`, `{"event":"media","payload":"1Q"}`, `{"event":"mark","name":""}`,
		`{"event":"mark","name":"é\ud800"}`, `[]`, `null`, `{"event":"clear"} {}`,
		`{"event":"media","payload":"` + strings.Repeat("A", maxPayloadChars) + `"}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		fr, err := DecodeConsumerFrame(data)
		if err != nil {
			if fr != nil {
				t.Fatal("frame returned with an error")
			}
			return
		}
		if verr := contract.ValidateFrame(contract.ConsumerToEdge, data); verr != nil {
			t.Fatalf("decoder accepted %q, schema rejects: %v", data, verr)
		}
		switch v := fr.(type) {
		case InMedia:
			if len(v.Payload) < 1 || len(v.Payload) > MaxConsumerPayload {
				t.Fatalf("payload length %d", len(v.Payload))
			}
		case InMark:
			if !validMarkName(v.Name) {
				t.Fatalf("mark name %q", v.Name)
			}
		case InClear:
		default:
			t.Fatalf("unexpected frame %T", fr)
		}
		enc, err := EncodeConsumerFrame(fr)
		if err != nil {
			t.Fatal(err)
		}
		again, err := DecodeConsumerFrame(enc)
		if err != nil {
			t.Fatalf("re-encoded frame %s rejected: %v", enc, err)
		}
		if !reflect.DeepEqual(fr, again) {
			t.Fatalf("round trip changed %#v to %#v", fr, again)
		}
	})
}
