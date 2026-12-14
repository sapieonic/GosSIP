package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// This file is the in-process integration harness of the app tests: the whole edge built
// by New with test options, a simulated trunk and two contract-checking fake consumers
// (agency and voice-core). Every control response is validated against the OpenAPI
// document and every callback and media frame against its schema by the fake consumers;
// a violation fails the test at cleanup.

const (
	itAgency = "agency"
	itVoice  = "voice-core"
	itAdmin  = "gat_it_admin_token_0123456789abcdefghijklmnop"
	itFrom   = "+918045671234"
)

var itSlot atomic.Int32

// itRTPRange hands out RTP ranges apart from the e2e suite's (20000-31999) and from other
// processes of this package (by pid), so edges running side by side never compete.
func itRTPRange() config.PortRange {
	n := int(itSlot.Add(1)) - 1
	lo := 33000 + (os.Getpid()%10)*600 + (n%10)*60
	return config.PortRange{Min: lo, Max: lo + 59}
}

type itConfig struct {
	// cfg and opts adjust the configuration and options before New.
	cfg  func(*config.Config)
	opts func(*Options)
}

type itEdge struct {
	t                             *testing.T
	app                           *App
	cfg                           config.Config
	store                         *recording.MemStore
	agency, voice                 *fakeconsumer.Consumer
	agencyCtl, voiceCtl, adminCtl *fakeconsumer.Control
	tr                            *simtrunk.Trunk
	stopped                       atomic.Bool
}

func itConsumer(t *testing.T, id string) *fakeconsumer.Consumer {
	return fakeconsumer.New(t, fakeconsumer.Options{
		ConsumerID: id,
		Token:      "gtk_it_" + id + "_token_0123456789abcdefghijklmnop",
		Secrets:    []string{"gsk_it_" + id + "_secret_0123456789abcdefghijklmnop"},
	})
}

func itConsumerConfig(fc *fakeconsumer.Consumer, maxCh int) config.Consumer {
	id := core.ConsumerID(fc.ID())
	secrets := make([]core.Secret, 0, 1)
	for _, s := range fc.Secrets() {
		secrets = append(secrets, core.Secret(s))
	}
	return config.Consumer{
		ID: id, Tokens: []core.Secret{core.Secret(fc.Token())}, CallbackSecrets: secrets,
		CallbackURL: fc.CallbackURL(), InboundOfferURL: fc.OfferURL(),
		AllowedURLPrefixes: fc.URLPrefix(),
		ReservedChannels:   1, MaxChannels: maxCh, CPS: 200,
		RecordingBucket: string(id) + "-recordings", RecordingPrefix: "gossip/", RecordingRegion: "ap-south-1",
	}
}

// newITEdge builds and starts an edge with a simulated trunk on 127.0.0.1; it stops at
// cleanup.
func newITEdge(t *testing.T, ic itConfig) *itEdge {
	t.Helper()
	agency, voice := itConsumer(t, itAgency), itConsumer(t, itVoice)
	store := recording.NewMemStore()
	cfg := config.Config{
		ExternalIP: lo, BindIP: lo,
		RTPPorts:     itRTPRange(),
		ControlAddr:  netip.AddrPortFrom(lo, 0),
		OpsAddr:      netip.AddrPortFrom(lo, 0),
		HTTPMaxConns: 1024, HTTPMaxConnsPerIP: 256, // the configuration defaults
		AdminToken:            itAdmin,
		GlobalChannels:        50,
		DialResponseTimeout:   2 * time.Second,
		OfferBudget:           2 * time.Second,
		DrainDeadline:         3 * time.Second,
		NoRTPTimeout:          3 * time.Second,
		StreamReconnectWindow: time.Second,
		ShutdownCallbackFlush: 5 * time.Second,
		SpoolDir:              t.TempDir(),
		RecordingPresignTTL:   5 * time.Minute,
		RecordingMaxSpoolAge:  time.Hour,
		AllowInsecureURLs:     true,
		Consumers: map[core.ConsumerID]config.Consumer{
			itAgency: itConsumerConfig(agency, 20),
			itVoice:  itConsumerConfig(voice, 20),
		},
	}
	if ic.cfg != nil {
		ic.cfg(&cfg)
	}
	opts := Options{
		Version:              "it",
		ObjectStore:          store,
		CallbackRetry:        callbacks.RetryPolicy{Initial: 30 * time.Millisecond, Max: 100 * time.Millisecond, MaxElapsed: 10 * time.Second},
		UploadInitialBackoff: 50 * time.Millisecond,
		UploadMaxBackoff:     100 * time.Millisecond,
		ProbeTimeout:         300 * time.Millisecond,
		RegisterStartSpread:  -1,
		AllowLoopbackMedia:   true,
		AllowLoopbackEgress:  true,
		SourceLimits:         netguard.Limits{Rate: 1e6, Burst: 1e6},
		TrunkGuard:           trunks.PublicGuard{}.AllowLoopbackForTests(),
		ProbeJitter:          func(time.Duration, bool) time.Duration { return 100 * time.Millisecond },
	}
	if ic.opts != nil {
		ic.opts(&opts)
	}
	a, err := New(cfg, opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := a.Start(context.Background()); err != nil {
		_ = a.Stop(context.Background())
		t.Fatalf("Start: %v", err)
	}
	tr, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.1"})
	if err != nil {
		t.Fatalf("simtrunk: %v", err)
	}
	e := &itEdge{t: t, app: a, cfg: cfg, store: store, agency: agency, voice: voice, tr: tr}
	e.agencyCtl = agency.Control(a.ControlURL())
	e.voiceCtl = voice.Control(a.ControlURL())
	e.adminCtl = agency.ControlWithToken(a.ControlURL(), itAdmin)
	t.Cleanup(func() {
		e.stop()
		_ = tr.Close()
	})
	return e
}

func (e *itEdge) stop() {
	if e.stopped.Swap(true) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := e.app.Stop(ctx); err != nil {
		e.t.Logf("Stop: %v", err)
	}
}

func itPtr[T any](v T) *T { return &v }

// trunkSpec points at the simulated trunk over UDP, IP auth, OPTIONS off.
func (e *itEdge) trunkSpec() api.TrunkPutRequest {
	port := int(e.tr.UDPAddr().Port())
	return api.TrunkPutRequest{
		Host: e.tr.IP().String(), Port: &port, Transport: "udp",
		Auth:         api.TrunkAuthInput{Mode: "ip"},
		NumberFormat: "e164_plus", CallerIdHeader: "from",
		MaxChannels: 100, Cps: 500,
		Options: &api.TrunkOptions{Enabled: itPtr(false)},
	}
}

func (e *itEdge) putTrunk(ctl *fakeconsumer.Control, id string, spec api.TrunkPutRequest) {
	e.t.Helper()
	res, err := ctl.PutTrunk(context.Background(), id, spec)
	if err != nil {
		e.t.Fatalf("PUT trunk %s: %v", id, err)
	}
	if res.StatusCode() != http.StatusCreated && res.StatusCode() != http.StatusOK {
		e.t.Fatalf("PUT trunk %s: %d %s", id, res.StatusCode(), res.Body)
	}
}

func itDialReq(fc *fakeconsumer.Consumer, trunk, number, label string) api.CallCreateRequest {
	return api.CallCreateRequest{To: number, From: itFrom, TrunkId: trunk, StreamUrl: fc.StreamURL(label)}
}

// itErr is the contract error object.
type itErr struct {
	Code        string         `json:"code"`
	RetryAfterS *int           `json:"retry_after_s"`
	SIPStatus   *int           `json:"sip_status"`
	Details     map[string]any `json:"details"`
}

func parseItErr(body []byte) *itErr {
	var env struct {
		Error *itErr `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return nil
	}
	return env.Error
}

// raw sends a request through ctl (token, response validation) and returns status, error
// code ("" for success) and body.
func raw(t *testing.T, ctl *fakeconsumer.Control, method, path string, body any, hdr http.Header) (int, string, []byte) {
	t.Helper()
	var b []byte
	switch v := body.(type) {
	case nil:
	case []byte:
		b = v
	case string:
		b = []byte(v)
	default:
		var err error
		if b, err = json.Marshal(v); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code, out, err := ctl.Do(ctx, method, path, b, hdr)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	ec := ""
	if code >= 400 {
		if pe := parseItErr(out); pe != nil {
			ec = pe.Code
		}
	}
	return code, ec, out
}

func itCtx(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func itEventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// scrape returns the Prometheus text of the ops endpoint.
func (e *itEdge) scrape() string {
	e.t.Helper()
	res, err := http.Get(e.app.OpsURL() + "/metrics")
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

// series returns the sample lines of the metric family name (any suffix for histograms)
// whose labels contain every fragment.
func series(text, name string, frags ...string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+"_bucket{") &&
			!strings.HasPrefix(line, name+"_count{") && !strings.HasPrefix(line, name+"_sum{") {
			continue
		}
		ok := true
		for _, f := range frags {
			if !strings.Contains(line, f) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, line)
		}
	}
	return out
}

// value returns the value of the first sample of name whose labels contain every
// fragment, or -1.
func value(text, name string, frags ...string) float64 {
	for _, line := range series(text, name, frags...) {
		if !strings.HasPrefix(line, name+"{") {
			continue
		}
		var v float64
		if _, err := fmt.Sscan(line[strings.LastIndexByte(line, ' ')+1:], &v); err == nil {
			return v
		}
	}
	return -1
}

func (e *itEdge) sipTarget() string { return e.app.SIPAddr(sip.UDP).String() }
