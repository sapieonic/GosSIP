package conformance

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/app"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/test/fakeconsumer"
)

// fixtureResolver resolves the fixtures' trunk host to a documentation address.
type fixtureResolver struct{}

func (fixtureResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
}

var _ netguard.Resolver = fixtureResolver{}

// silentWAV is a mono 8 kHz A-law WAV of n samples.
func silentWAV(n int) []byte {
	le := binary.LittleEndian
	b := append([]byte("RIFF"), le.AppendUint32(nil, uint32(36+n))...)
	b = append(b, "WAVEfmt "...)
	b = le.AppendUint32(b, 16)
	b = le.AppendUint16(b, 6)
	b = le.AppendUint16(b, 1)
	b = le.AppendUint32(b, 8000)
	b = le.AppendUint32(b, 8000)
	b = le.AppendUint16(b, 1)
	b = le.AppendUint16(b, 8)
	b = append(b, "data"...)
	b = le.AppendUint32(b, uint32(n))
	for range n {
		b = append(b, 0xD5)
	}
	return b
}

// TestRequestFixturesThroughTheApp sends every request fixture of api/fixtures to the real
// control API of a real edge (internal/app: trunk registry, DID table, call manager, drain)
// and validates each response against the OpenAPI document (the fake consumer's control
// client fails the test on any mismatch).
func TestRequestFixturesThroughTheApp(t *testing.T) {
	lo := netip.MustParseAddr("127.0.0.1")
	agency := fakeconsumer.New(t, fakeconsumer.Options{ConsumerID: "agency", Token: "gtk_conf_agency_token_0123456789abcdefghij"})
	voice := fakeconsumer.New(t, fakeconsumer.Options{ConsumerID: "voice-core", Token: "gtk_conf_voice_token_0123456789abcdefghijk"})
	const admin = "gat_conf_admin_token_0123456789abcdefghijkl"
	clips := t.TempDir()
	if err := os.WriteFile(filepath.Join(clips, "busy-hi-en.wav"), silentWAV(1600), 0o600); err != nil {
		t.Fatal(err)
	}
	consumer := func(fc *fakeconsumer.Consumer, host string) config.Consumer {
		return config.Consumer{
			ID: core.ConsumerID(fc.ID()), Tokens: []core.Secret{core.Secret(fc.Token())},
			CallbackSecrets:    []core.Secret{core.Secret(fc.Secrets()[0])},
			CallbackURL:        "https://" + host + "/api/v1/gossip/events",
			AllowedURLPrefixes: []string{"https://" + host + "/", "wss://" + host + "/"},
			MaxChannels:        10, CPS: 10,
			RecordingBucket: fc.ID() + "-rec", RecordingRegion: "ap-south-1",
		}
	}
	cfg := config.Config{
		ExternalIP: lo, BindIP: lo,
		RTPPorts:    config.PortRange{Min: 45000, Max: 45099},
		ControlAddr: netip.AddrPortFrom(lo, 0), OpsAddr: netip.AddrPortFrom(lo, 0),
		HTTPMaxConns: 1024, HTTPMaxConnsPerIP: 256, // the configuration defaults
		AdminToken: admin, GlobalChannels: 20,
		DialResponseTimeout: 500 * time.Millisecond, OfferBudget: time.Second, DrainDeadline: time.Second,
		NoRTPTimeout: 5 * time.Second, SpoolDir: t.TempDir(), ClipsDir: clips,
		RecordingPresignTTL: time.Minute, RecordingMaxSpoolAge: time.Hour,
		CallRetention: time.Hour, EndedCallsPerConsumer: 100,
		Consumers: map[core.ConsumerID]config.Consumer{
			"agency":     consumer(agency, "agency.internal.example"),
			"voice-core": consumer(voice, "voice.internal.example"),
		},
	}
	a, err := app.New(cfg, app.Options{
		ObjectStore: recording.NewMemStore(),
		TrunkGuard:  trunks.PublicGuard{Resolver: fixtureResolver{}}.AllowClassesForTests(netguard.ClassDocumentation),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = a.Stop(ctx)
	})
	ag, vc := agency.Control(a.ControlURL()), voice.Control(a.ControlURL())
	ad := agency.ControlWithToken(a.ControlURL(), admin)

	send := func(t *testing.T, ctl *fakeconsumer.Control, method, path, fixture string, want int, header http.Header) []byte {
		t.Helper()
		var body []byte
		if fixture != "" {
			body = readFixture(t, fixture)
		}
		code, res, err := ctl.Do(context.Background(), method, path, body, header)
		if err != nil {
			t.Fatal(err)
		}
		if code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, code, res, want)
		}
		return res
	}

	t.Run("trunk-put-request", func(t *testing.T) {
		send(t, ag, http.MethodPut, "/v1/trunks/vobiz-mumbai-1", "trunk-put-request.json", http.StatusCreated, nil)
		send(t, ag, http.MethodPut, "/v1/trunks/vobiz-mumbai-1", "trunk-put-request.json", http.StatusOK, nil)
		send(t, vc, http.MethodPut, "/v1/trunks/airtel-pri-1", "trunk-put-request.json", http.StatusCreated, nil)
		send(t, ag, http.MethodGet, "/v1/trunks/vobiz-mumbai-1", "", http.StatusOK, nil)
		send(t, ag, http.MethodGet, "/v1/trunks", "", http.StatusOK, nil)
		send(t, ag, http.MethodGet, "/v1/trunks/airtel-pri-1", "", http.StatusNotFound, nil)
	})

	var callID string
	t.Run("call-create-request", func(t *testing.T) {
		// The fixture's trunk host is a documentation address: nothing answers, so the
		// attempt ends not_sent within the dial response timeout.
		h := http.Header{"Idempotency-Key": []string{"conf-1"}}
		first := send(t, ag, http.MethodPost, "/v1/calls", "call-create-request.json", http.StatusGatewayTimeout, h)
		again := send(t, ag, http.MethodPost, "/v1/calls", "call-create-request.json", http.StatusGatewayTimeout, h)
		if string(first) != string(again) {
			t.Errorf("replay differs:\n%s\n%s", first, again)
		}
		var e struct {
			Error struct {
				Details struct {
					CallID string `json:"call_id"`
				} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(first, &e); err != nil || e.Error.Details.CallID == "" {
			t.Fatalf("no call_id: %s", first)
		}
		callID = e.Error.Details.CallID
		send(t, ag, http.MethodGet, "/v1/calls/"+callID, "", http.StatusOK, nil)
	})

	t.Run("did-put-request", func(t *testing.T) {
		send(t, vc, http.MethodPut, "/v1/dids/+918047112233", "did-put-request.json", http.StatusCreated, nil)
		send(t, vc, http.MethodPut, "/v1/dids/+918047112233", "did-put-request.json", http.StatusOK, nil)
		send(t, vc, http.MethodGet, "/v1/dids", "", http.StatusOK, nil)
		send(t, ag, http.MethodGet, "/v1/dids/+918047112233", "", http.StatusNotFound, nil)
	})

	t.Run("recording-conflict", func(t *testing.T) {
		// The call ended not_sent: POST recording is a conflict whose details match the
		// shared error schema (error.json documents state for this operation).
		res := send(t, ag, http.MethodPost, "/v1/calls/"+callID+"/recording", "", http.StatusConflict, nil)
		if err := contract.ValidateSchema("error.json", res); err != nil {
			t.Fatalf("%s: %v", res, err)
		}
		if !strings.Contains(string(res), `"state":"ended"`) {
			t.Fatalf("details: %s", res)
		}
	})

	t.Run("call-handoff-request", func(t *testing.T) {
		send(t, ag, http.MethodPost, "/v1/calls/"+callID+"/handoff", "call-handoff-request.json", http.StatusNotImplemented, nil)
	})

	t.Run("admin-drain-request", func(t *testing.T) {
		send(t, ad, http.MethodPost, "/v1/admin/drain", "admin-drain-request.json", http.StatusAccepted, nil)
		send(t, ad, http.MethodGet, "/v1/health", "", http.StatusOK, nil)
		send(t, ag, http.MethodPost, "/v1/calls", "call-create-request.json", http.StatusServiceUnavailable, nil)
	})
}
