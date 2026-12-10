package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"trunk password", `{"host":"sip.example.com","auth":{"type":"digest","username":"u","password":"s3cret"}}`,
			`{"host":"sip.example.com","auth":{"type":"digest","username":"u","password":"[redacted]"}}`},
		{"nested password", `{"items":[{"id":"t1","body":{"auth":{"password":"p1"}}}]}`,
			`{"items":[{"id":"t1","body":{"auth":{"password":"[redacted]"}}}]}`},
		{"null password kept", `{"auth":{"type":"ip","password":null}}`, `{"auth":{"type":"ip","password":null}}`},
		{"non-string password", `{"auth":{"password":12345}}`, `{"auth":{"password":"[redacted]"}}`},
		{"password outside auth kept", `{"password":"x"}`, `{"password":"x"}`},
		{"stream url", `{"to":"+91","stream_url":"wss://u:p@portal.example.com/gossip/media/abc?token=t#f"}`,
			`{"to":"+91","stream_url":"wss://portal.example.com/gossip/media/abc"}`},
		{"stream url in array", `[{"stream_url":"wss://h/p?q=1"},{"stream_url":"wss://h/p"}]`,
			`[{"stream_url":"wss://h/p"},{"stream_url":"wss://h/p"}]`},
		{"unparsable stream url", `{"stream_url":"wss://h/%zz?x"}`, `{"stream_url":"[redacted]"}`},
		{"stream url not a string", `{"stream_url":null}`, `{"stream_url":null}`},
		{"nothing to do keeps bytes", "{ \"a\" : 1 }\n", "{ \"a\" : 1 }\n"},
		{"not json", `stream_url=wss://h/p?x`, `stream_url=wss://h/p?x`},
		{"empty", ``, ``},
		{"order kept", `{"z":1,"auth":{"password":"p","a":2},"b":"c"}`, `{"z":1,"auth":{"password":"[redacted]","a":2},"b":"c"}`},
		{"escaped key", `{"stream_url":"wss://h/p?x"}`, `{"stream_url":"wss://h/p"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := string(Redact([]byte(c.in)))
			if got != c.want {
				t.Fatalf("Redact(%s)\n got %s\nwant %s", c.in, got, c.want)
			}
			if c.in != c.want && !json.Valid([]byte(got)) {
				t.Fatalf("output not valid JSON: %s", got)
			}
		})
	}
}

func TestRedactDoesNotAlias(t *testing.T) {
	in := []byte(`{"a":1}`)
	out := Redact(in)
	out[0] = 'X'
	if in[0] != '{' {
		t.Fatal("Redact returned its input slice")
	}
}

func TestRedactTooDeep(t *testing.T) {
	in := strings.Repeat(`{"a":`, 100) + `{"auth":{"password":"p"}}` + strings.Repeat(`}`, 100)
	got := string(Redact([]byte(in)))
	if strings.Contains(got, `"p"`) {
		t.Fatalf("password survived deep nesting: %s", got)
	}
}
