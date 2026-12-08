package urlpolicy

import (
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

const (
	agency    core.ConsumerID = "agency"
	voiceCore core.ConsumerID = "voice-core"
)

func TestRedact(t *testing.T) {
	if got := Redact("wss://u:p@a.example/s?token=x#f"); got != "wss://a.example/s" {
		t.Fatal(got)
	}
}

func TestPolicy(t *testing.T) {
	strict := New(map[core.ConsumerID][]string{
		agency: {
			"wss://agency.internal.example/api/v1/",
			"https://Agency.Internal.Example/api/v1/gossip",
			"https://hooks.example:8443/",
		},
		voiceCore: {"https://voice.internal.example/"},
	}, false)
	insecure := New(map[core.ConsumerID][]string{
		agency: {"ws://localhost:8080/", "http://localhost:8080/cb/"},
	}, true)

	tests := []struct {
		name string
		p    *Policy
		c    core.ConsumerID
		url  string
		kind Kind
		ok   bool
	}{
		{"stream under prefix", strict, agency, "wss://agency.internal.example/api/v1/x?token=1", WebSocket, true},
		{"host case-insensitive", strict, agency, "wss://AGENCY.internal.example/api/v1/x", WebSocket, true},
		{"explicit default port", strict, agency, "wss://agency.internal.example:443/api/v1/x", WebSocket, true},
		{"other port", strict, agency, "wss://agency.internal.example:8443/api/v1/x", WebSocket, false},
		{"other host", strict, agency, "wss://evil.example/api/v1/x", WebSocket, false},
		{"host suffix trick", strict, agency, "wss://agency.internal.example.evil.example/api/v1/x", WebSocket, false},
		{"outside path", strict, agency, "wss://agency.internal.example/admin", WebSocket, false},
		{"dot segments", strict, agency, "wss://agency.internal.example/api/v1/../../admin", WebSocket, false},
		{"encoded dot segments", strict, agency, "wss://agency.internal.example/api/v1/%2e%2e/admin", WebSocket, false},
		{"userinfo", strict, agency, "wss://user:pw@agency.internal.example/api/v1/x", WebSocket, false},
		{"fragment", strict, agency, "https://agency.internal.example/api/v1/gossip/e#x", HTTP, false},
		{"callback prefix without slash", strict, agency, "https://agency.internal.example/api/v1/gossip/events", HTTP, true},
		{"callback path boundary", strict, agency, "https://agency.internal.example/api/v1/gossipx", HTTP, false},
		{"callback exact path", strict, agency, "https://agency.internal.example/api/v1/gossip", HTTP, true},
		{"https on non-default port", strict, agency, "https://hooks.example:8443/a", HTTP, true},
		{"https on default port vs 8443 prefix", strict, agency, "https://hooks.example/a", HTTP, false},
		{"wrong scheme for stream", strict, agency, "https://agency.internal.example/api/v1/x", WebSocket, false},
		{"plain ws refused", strict, agency, "ws://agency.internal.example/api/v1/x", WebSocket, false},
		{"other consumer's prefix", strict, voiceCore, "wss://agency.internal.example/api/v1/x", WebSocket, false},
		{"unknown consumer", strict, "nobody", "https://voice.internal.example/x", HTTP, false},
		{"relative", strict, agency, "/api/v1/x", HTTP, false},
		{"garbage", strict, agency, "::::", HTTP, false},
		{"insecure ws allowed", insecure, agency, "ws://localhost:8080/s", WebSocket, true},
		{"insecure http allowed", insecure, agency, "http://localhost:8080/cb/x", HTTP, true},
		{"insecure still needs prefix", insecure, agency, "http://localhost:8080/other", HTTP, false},
		{"insecure ws prefix not https", insecure, agency, "wss://localhost:8080/s", WebSocket, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.Allowed(tc.c, tc.url, tc.kind); got != tc.ok {
				t.Errorf("allowed(%q) = %v, want %v", tc.url, got, tc.ok)
			}
		})
	}
}
