package control

import (
	"net/http"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

func TestURLPolicy(t *testing.T) {
	strict := newURLPolicy(map[core.ConsumerID][]string{
		agency: {
			"wss://agency.internal.example/api/v1/",
			"https://Agency.Internal.Example/api/v1/gossip",
			"https://hooks.example:8443/",
		},
		voiceCore: {"https://voice.internal.example/"},
	}, false)
	insecure := newURLPolicy(map[core.ConsumerID][]string{
		agency: {"ws://localhost:8080/", "http://localhost:8080/cb/"},
	}, true)

	tests := []struct {
		name string
		p    *urlPolicy
		c    core.ConsumerID
		url  string
		kind urlKind
		ok   bool
	}{
		{"stream under prefix", strict, agency, "wss://agency.internal.example/api/v1/x?token=1", kindWebSocket, true},
		{"host case-insensitive", strict, agency, "wss://AGENCY.internal.example/api/v1/x", kindWebSocket, true},
		{"explicit default port", strict, agency, "wss://agency.internal.example:443/api/v1/x", kindWebSocket, true},
		{"other port", strict, agency, "wss://agency.internal.example:8443/api/v1/x", kindWebSocket, false},
		{"other host", strict, agency, "wss://evil.example/api/v1/x", kindWebSocket, false},
		{"host suffix trick", strict, agency, "wss://agency.internal.example.evil.example/api/v1/x", kindWebSocket, false},
		{"outside path", strict, agency, "wss://agency.internal.example/admin", kindWebSocket, false},
		{"dot segments", strict, agency, "wss://agency.internal.example/api/v1/../../admin", kindWebSocket, false},
		{"encoded dot segments", strict, agency, "wss://agency.internal.example/api/v1/%2e%2e/admin", kindWebSocket, false},
		{"userinfo", strict, agency, "wss://user:pw@agency.internal.example/api/v1/x", kindWebSocket, false},
		{"fragment", strict, agency, "https://agency.internal.example/api/v1/gossip/e#x", kindHTTP, false},
		{"callback prefix without slash", strict, agency, "https://agency.internal.example/api/v1/gossip/events", kindHTTP, true},
		{"callback path boundary", strict, agency, "https://agency.internal.example/api/v1/gossipx", kindHTTP, false},
		{"callback exact path", strict, agency, "https://agency.internal.example/api/v1/gossip", kindHTTP, true},
		{"https on non-default port", strict, agency, "https://hooks.example:8443/a", kindHTTP, true},
		{"https on default port vs 8443 prefix", strict, agency, "https://hooks.example/a", kindHTTP, false},
		{"wrong scheme for stream", strict, agency, "https://agency.internal.example/api/v1/x", kindWebSocket, false},
		{"plain ws refused", strict, agency, "ws://agency.internal.example/api/v1/x", kindWebSocket, false},
		{"other consumer's prefix", strict, voiceCore, "wss://agency.internal.example/api/v1/x", kindWebSocket, false},
		{"unknown consumer", strict, "nobody", "https://voice.internal.example/x", kindHTTP, false},
		{"relative", strict, agency, "/api/v1/x", kindHTTP, false},
		{"garbage", strict, agency, "::::", kindHTTP, false},
		{"insecure ws allowed", insecure, agency, "ws://localhost:8080/s", kindWebSocket, true},
		{"insecure http allowed", insecure, agency, "http://localhost:8080/cb/x", kindHTTP, true},
		{"insecure still needs prefix", insecure, agency, "http://localhost:8080/other", kindHTTP, false},
		{"insecure ws prefix not https", insecure, agency, "wss://localhost:8080/s", kindWebSocket, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.allowed(tc.c, tc.url, tc.kind); got != tc.ok {
				t.Errorf("allowed(%q) = %v, want %v", tc.url, got, tc.ok)
			}
		})
	}
}

func TestURLNotAllowed(t *testing.T) {
	h := newHarness(t)
	tests := []struct {
		name  string
		body  []byte
		field string
		url   string
	}{
		{"stream url host", callBody(t, "wss://agency.internal.example/api/v1/webrtc-call/8812/pstn-stream?token=abc123", "wss://evil.example/stream?token=abc123"),
			"stream_url", "wss://evil.example/stream"},
		{"callback default", callBody(t, "https://agency.internal.example/api/v1/gossip/events", "https://10.0.0.5/admin"),
			"callback_urls.default", "https://10.0.0.5/admin"},
		{"callback hangup", callBody(t, `"default": "https://agency.internal.example/api/v1/gossip/events"`,
			`"default": "https://agency.internal.example/api/v1/gossip/events", "hangup": "https://voice.internal.example/inbound/x"`),
			"callback_urls.hangup", "https://voice.internal.example/inbound/x"},
		{"plain ws", callBody(t, "wss://agency", "ws://agency"), "stream_url", "ws://agency.internal.example/api/v1/webrtc-call/8812/pstn-stream"},
		{"another consumer's prefix", callBody(t, "wss://agency.internal.example/api/v1/", "wss://voice.internal.example/media/"),
			"stream_url", "wss://voice.internal.example/media/webrtc-call/8812/pstn-stream"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := h.do(tokAgency, http.MethodPost, callsPath, tc.body, "Idempotency-Key", "k-"+tc.name[:4])
			expectError(t, r, http.StatusUnprocessableEntity, core.ErrURLNotAllowed)
			d := r.errDetails(t)
			if d["field"] != tc.field || d["url"] != tc.url {
				t.Errorf("details %v, want field %s url %s", d, tc.field, tc.url)
			}
		})
	}
	if n := h.calls.dialCount(); n != 0 {
		t.Errorf("refused URLs reached Dial %d times", n)
	}

	t.Run("insecure allowed by operator", func(t *testing.T) {
		h := newHarness(t, func(o *Options) {
			o.AllowInsecureURLs = true
			o.Consumers[0].AllowedURLPrefixes = append(o.Consumers[0].AllowedURLPrefixes, "ws://agency.internal.example/api/v1/")
		})
		r := h.do(tokAgency, http.MethodPost, callsPath, callBody(t, "wss://agency", "ws://agency"))
		expectStatus(t, r, http.StatusCreated)
	})
}
