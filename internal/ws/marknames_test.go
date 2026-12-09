package ws

import (
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sapieonic/gossip/internal/contract"
)

// randomName returns a valid UTF-8 name of 1..MaxMarkName code points
// drawn from awkward places: ASCII controls and quotes, the BMP, astral
// planes (emoji), combining marks, U+2028/9, BOM, private use.
func randomName(r *rand.Rand) string {
	pools := []func() rune{
		func() rune { return rune(r.IntN(0x80)) },
		func() rune {
			return []rune{'"', '\\', '/', '<', '>', '&', 0x2028, 0x2029, 0xFEFF, 0x7F, 0x0}[r.IntN(11)]
		},
		func() rune { return rune(0x300 + r.IntN(0x70)) },      // combining marks
		func() rune { return rune(0x1F300 + r.IntN(0x300)) },   // emoji
		func() rune { return rune(0xE000 + r.IntN(0x1900)) },   // private use
		func() rune { return rune(0x4E00 + r.IntN(0x5000)) },   // CJK
		func() rune { return rune(0x10000 + r.IntN(0xFFFFF)) }, // anything astral
	}
	n := 1 + r.IntN(MaxMarkName)
	if r.IntN(4) == 0 {
		n = MaxMarkName
	}
	var b strings.Builder
	for range n {
		c := pools[r.IntN(len(pools))]()
		if !utf8.ValidRune(c) {
			c = 'x'
		}
		b.WriteRune(c)
	}
	return b.String()
}

// TestMarkNamesRoundTrip: any valid mark name of 1..256 code points is
// accepted from the consumer, echoed byte for byte, and both frames
// validate against the schemas; 257 code points are refused. Lengths are
// code points, as JSON Schema maxLength counts them, not bytes.
func TestMarkNamesRoundTrip(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(7, 7))
	for i := range 500 {
		name := randomName(r)
		in, err := EncodeConsumerFrame(InMark{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		fr, err := DecodeConsumerFrame(in)
		if err != nil {
			t.Fatalf("%d: %q (%d runes) refused: %v", i, name, utf8.RuneCountInString(name), err)
		}
		if got := fr.(InMark).Name; got != name {
			t.Fatalf("%d: decoded %q, sent %q", i, got, name)
		}
		if err := contract.ValidateFrame(contract.ConsumerToEdge, in); err != nil {
			t.Fatalf("%d: schema rejects %s: %v", i, in, err)
		}
		at := int64(40)
		out, err := EncodeEdgeFrame(&MarkEcho{Name: name, Cleared: i%2 == 0, At: &at}, 5, 40)
		if err != nil {
			t.Fatal(err)
		}
		if err := contract.ValidateFrame(contract.EdgeToConsumer, out); err != nil {
			t.Fatalf("%d: echo rejected by the schema: %v\n%s", i, err, out)
		}
		ef, err := DecodeEdgeFrame(out)
		if err != nil {
			t.Fatal(err)
		}
		if me := ef.Frame.(*MarkEcho); me.Name != name || me.Cleared != (i%2 == 0) {
			t.Fatalf("%d: echo %+v", i, me)
		}
		if utf8.RuneCountInString(name) == MaxMarkName {
			long, _ := EncodeConsumerFrame(InMark{Name: name + "x"})
			if _, err := DecodeConsumerFrame(long); err == nil {
				t.Fatalf("%d: %d code points accepted", i, MaxMarkName+1)
			}
		}
	}
}

// TestMarkNameInvalidUTF8: JSON text with invalid UTF-8 or lone
// surrogates in a name is read with U+FFFD in their place (encoding/json),
// and the echo carries that same, valid, name.
func TestMarkNameInvalidUTF8(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"{\"event\":\"mark\",\"name\":\"a\xffb\"}",
		`{"event":"mark","name":"a\ud800b"}`,
		`{"event":"mark","name":"\udc00"}`,
	} {
		fr, err := DecodeConsumerFrame([]byte(raw))
		if err != nil {
			t.Errorf("%q: %v", raw, err)
			continue
		}
		name := fr.(InMark).Name
		if !utf8.ValidString(name) || !strings.ContainsRune(name, utf8.RuneError) {
			t.Errorf("%q decoded as %q", raw, name)
		}
		out, err := EncodeEdgeFrame(&MarkEcho{Name: name}, 2, 0)
		if err != nil {
			t.Fatal(err)
		}
		var back struct{ Name string }
		if err := json.Unmarshal(out, &back); err != nil || back.Name != name {
			t.Errorf("echo %s", out)
		}
	}
}

func TestInvalidFrameErrorText(t *testing.T) {
	t.Parallel()
	if got := (&InvalidFrameError{Reason: InvalidJSON}).Error(); got != "ws: invalid frame: invalid_json" && !strings.HasPrefix(got, "ws: invalid frame: ") {
		t.Errorf("%q", got)
	}
	if got := (&InvalidFrameError{Reason: InvalidValue, Detail: "x"}).Error(); !strings.HasSuffix(got, ": x") {
		t.Errorf("%q", got)
	}
}
