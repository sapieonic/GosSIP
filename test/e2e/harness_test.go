package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/app"
	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

var loopback = netip.MustParseAddr("127.0.0.1")

const (
	agencyID = "agency"
	voiceID  = "voice-core"
	adminTok = "gat_e2e_admin_token_0123456789abcdefghijklmnop"
	fromNum  = "+918045671234"
)

// rtpSlot hands out distinct RTP port ranges, so edges running side by side never compete
// for ports (and stay below the ephemeral range).
var rtpSlot atomic.Int32

func nextRTPRange() config.PortRange {
	n := int(rtpSlot.Add(1)) - 1
	lo := 20000 + (n%30)*400
	return config.PortRange{Min: lo, Max: lo + 399}
}

// edgeConfig tunes one edge. Zero values are the test defaults.
type edgeConfig struct {
	noRTP, dialTimeout, drainDeadline time.Duration
	spoolDir                          string
	clipsDir                          string
	offerBudget                       time.Duration
	store                             *recording.MemStore
	// productionGuard uses the real trunk host guard (no loopback).
	productionGuard bool
	// productionEgress uses the real egress policy for consumer connections (no loopback).
	productionEgress bool
	globalChannels   int
	agencyMax        int
	voiceMax         int
	dialog           dialog.Config
	probeJitter      func(time.Duration, bool) time.Duration
	// consumers reuses fake consumers (for a restart with the same consumers).
	agency, voice *fakeconsumer.Consumer
	// sourceLimits overrides the per-IP SIP rate limits (zero: effectively unlimited).
	sourceLimits netguard.Limits
	// agencySecret, when set, is the callback secret the edge signs agency's callbacks and
	// stream upgrades with instead of the one the fake consumer verifies.
	agencySecret string
	// reconnectWindow is GOSSIP_STREAM_RECONNECT_WINDOW (0: 1.5 s; negative: disabled).
	reconnectWindow time.Duration
	// callbackFlush is GOSSIP_SHUTDOWN_CALLBACK_FLUSH (0: 30 s).
	callbackFlush time.Duration
	// callbackRetry, when set, replaces the short test retry policy (a zero policy is the
	// contract policy: 0.5 s doubling to 30 s, for 10 minutes).
	callbackRetry *callbacks.RetryPolicy
	// callbackStore is the callback outbox (nil: none).
	callbackStore callbacks.Store
	// agencyCPS and voiceCPS are the consumers' CPS budgets (0: 200).
	agencyCPS, voiceCPS float64
	// rtpPorts overrides the RTP port range (zero: the next free test slot).
	rtpPorts config.PortRange
	// tcpIdle is GOSSIP_SIP_TCP_IDLE_TIMEOUT (0: 10 min).
	tcpIdle time.Duration
	// otel is the OTLP export (nil: off); logger and bootID go with it, as cmd/gossip
	// builds them (nil logger: testLogger(); "" boot id: the app makes one).
	otel   *telemetry.OTel
	logger *slog.Logger
	bootID string
}

// edge is one running GosSIP with its two consumers.
type edge struct {
	t      testing.TB
	app    *app.App
	cfg    config.Config
	store  *recording.MemStore
	agency *fakeconsumer.Consumer
	voice  *fakeconsumer.Consumer
	// Control clients for each consumer and for the operator.
	agencyCtl, voiceCtl, adminCtl *fakeconsumer.Control
	stopped                       atomic.Bool
}

// childMain, when set (by the chaos suite), runs the edge in a child process: TestMain
// hands over to it when the test binary is re-executed with childEnv set.
var childMain func() int

const childEnv = "GOSSIP_E2E_CHILD"

func TestMain(m *testing.M) {
	if childMain != nil && os.Getenv(childEnv) != "" {
		os.Exit(childMain())
	}
	sip.SetLibraryLogger(testLogger())
	siplib.SIPDebug = os.Getenv("GOSSIP_E2E_SIP_DEBUG") != ""
	os.Exit(m.Run())
}

func testLogger() *slog.Logger {
	if os.Getenv("GOSSIP_E2E_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.DiscardHandler)
}

func newConsumer(t testing.TB, id string) *fakeconsumer.Consumer {
	return fakeconsumer.New(t, fakeconsumer.Options{
		ConsumerID: id,
		Token:      "gtk_e2e_" + id + "_token_0123456789abcdefghijklmnop",
		Secrets:    []string{"gsk_e2e_" + id + "_secret_0123456789abcdefghijklmnop"},
	})
}

func consumerConfig(fc *fakeconsumer.Consumer, max int) config.Consumer {
	secrets := make([]core.Secret, 0, 1)
	for _, s := range fc.Secrets() {
		secrets = append(secrets, core.Secret(s))
	}
	id := core.ConsumerID(fc.ID())
	return config.Consumer{
		ID: id, Tokens: []core.Secret{core.Secret(fc.Token())}, CallbackSecrets: secrets,
		CallbackURL: fc.CallbackURL(), InboundOfferURL: fc.OfferURL(),
		AllowedURLPrefixes: fc.URLPrefix(),
		ReservedChannels:   1, MaxChannels: max, CPS: 200,
		RecordingBucket: string(id) + "-recordings", RecordingPrefix: "gossip/", RecordingRegion: "ap-south-1",
	}
}

// newEdge builds and starts an edge, stopping it at cleanup.
func newEdge(t testing.TB, ec edgeConfig) *edge {
	t.Helper()
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&ec.noRTP, 3*time.Second)
	def(&ec.dialTimeout, 2*time.Second)
	def(&ec.drainDeadline, 5*time.Second)
	def(&ec.offerBudget, 4*time.Second)
	def(&ec.reconnectWindow, 1500*time.Millisecond)
	ec.reconnectWindow = max(ec.reconnectWindow, 0)
	if ec.spoolDir == "" {
		ec.spoolDir = t.TempDir()
	}
	if ec.store == nil {
		ec.store = recording.NewMemStore()
	}
	if ec.rtpPorts == (config.PortRange{}) {
		ec.rtpPorts = nextRTPRange()
	}
	if ec.globalChannels == 0 {
		ec.globalChannels = 150
	}
	if ec.agencyMax == 0 {
		ec.agencyMax = 120
	}
	if ec.voiceMax == 0 {
		ec.voiceMax = 20
	}
	if ec.agency == nil {
		ec.agency = newConsumer(t, agencyID)
	}
	if ec.voice == nil {
		ec.voice = newConsumer(t, voiceID)
	}
	agencyCfg := consumerConfig(ec.agency, ec.agencyMax)
	if ec.agencySecret != "" {
		agencyCfg.CallbackSecrets = []core.Secret{core.Secret(ec.agencySecret)}
	}
	voiceCfg := consumerConfig(ec.voice, ec.voiceMax)
	if ec.agencyCPS > 0 {
		agencyCfg.CPS = ec.agencyCPS
	}
	if ec.voiceCPS > 0 {
		voiceCfg.CPS = ec.voiceCPS
	}
	limitsCfg := netguard.Limits{Rate: 1e6, Burst: 1e6}
	if ec.sourceLimits != (netguard.Limits{}) {
		limitsCfg = ec.sourceLimits
	}
	cfg := config.Config{
		ExternalIP: loopback, BindIP: loopback,
		RTPPorts:     ec.rtpPorts,
		ControlAddr:  netip.AddrPortFrom(loopback, 0),
		OpsAddr:      netip.AddrPortFrom(loopback, 0),
		HTTPMaxConns: 1024, HTTPMaxConnsPerIP: 256, // the configuration defaults
		AdminToken:            adminTok,
		GlobalChannels:        ec.globalChannels,
		DialResponseTimeout:   ec.dialTimeout,
		OfferBudget:           ec.offerBudget,
		DrainDeadline:         ec.drainDeadline,
		NoRTPTimeout:          ec.noRTP,
		SIPTCPIdleTimeout:     ec.tcpIdle,
		StreamReconnectWindow: ec.reconnectWindow,
		ShutdownCallbackFlush: ec.callbackFlush,
		SpoolDir:              ec.spoolDir,
		ClipsDir:              ec.clipsDir,
		RecordingPresignTTL:   5 * time.Minute,
		RecordingMaxSpoolAge:  time.Hour,
		AllowInsecureURLs:     true,
		Consumers: map[core.ConsumerID]config.Consumer{
			agencyID: agencyCfg,
			voiceID:  voiceCfg,
		},
	}
	logger := ec.logger
	if logger == nil {
		logger = testLogger()
	}
	opts := app.Options{
		Logger:               logger,
		OTel:                 ec.otel,
		BootID:               ec.bootID,
		Version:              "e2e",
		ObjectStore:          ec.store,
		CallbackRetry:        callbacks.RetryPolicy{Initial: 50 * time.Millisecond, Max: 200 * time.Millisecond, MaxElapsed: 20 * time.Second},
		UploadInitialBackoff: 100 * time.Millisecond,
		UploadMaxBackoff:     300 * time.Millisecond,
		ProbeTimeout:         300 * time.Millisecond,
		RegisterStartSpread:  -1,
		AllowLoopbackMedia:   true,
		AllowLoopbackEgress:  !ec.productionEgress,
		// Every simulated trunk shares 127.0.0.1 and the suites run many calls at once.
		SourceLimits:  limitsCfg,
		Dialog:        ec.dialog,
		ProbeJitter:   ec.probeJitter,
		CallbackStore: ec.callbackStore,
	}
	if ec.callbackRetry != nil {
		opts.CallbackRetry = *ec.callbackRetry
	}
	if !ec.productionGuard {
		opts.TrunkGuard = trunks.PublicGuard{}.AllowLoopbackForTests()
	}
	a, err := app.New(cfg, opts)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("app.Start: %v", err)
	}
	e := &edge{t: t, app: a, cfg: cfg, store: ec.store, agency: ec.agency, voice: ec.voice}
	e.agencyCtl = ec.agency.Control(a.ControlURL())
	e.voiceCtl = ec.voice.Control(a.ControlURL())
	e.adminCtl = ec.agency.ControlWithToken(a.ControlURL(), adminTok)
	t.Cleanup(func() { e.stop() })
	return e
}

// stop stops the edge with a short drain (idempotent).
func (e *edge) stop() {
	if e.stopped.Swap(true) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := e.app.Stop(ctx); err != nil {
		e.t.Logf("app.Stop: %v", err)
	}
}

// newTrunk starts a simulated trunk on ip (closed at cleanup).
func newTrunk(t testing.TB, opts simtrunk.Options) *simtrunk.Trunk {
	t.Helper()
	tr, err := simtrunk.New(opts)
	if err != nil {
		t.Fatalf("simtrunk: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

// trunkSpec is a PUT body pointing at tr over transport ("udp" or "tcp"), IP-authenticated,
// numbers in +E.164, OPTIONS off.
func trunkSpec(tr *simtrunk.Trunk, transport string) api.TrunkPutRequest {
	port := int(tr.UDPAddr().Port())
	if transport == "tcp" {
		port = int(tr.TCPAddr().Port())
	}
	return api.TrunkPutRequest{
		Host: tr.IP().String(), Port: &port, Transport: api.Transport(transport),
		Auth:           api.TrunkAuthInput{Mode: "ip"},
		NumberFormat:   "e164_plus",
		CallerIdHeader: "from",
		MaxChannels:    100, Cps: 500,
		Options: &api.TrunkOptions{Enabled: ptr(false)},
	}
}

func (e *edge) putTrunk(ctl *fakeconsumer.Control, id string, spec api.TrunkPutRequest) {
	e.t.Helper()
	res, err := ctl.PutTrunk(context.Background(), id, spec)
	if err != nil {
		e.t.Fatalf("PUT trunk %s: %v", id, err)
	}
	if res.StatusCode() != http.StatusCreated && res.StatusCode() != http.StatusOK {
		e.t.Fatalf("PUT trunk %s: %d %s", id, res.StatusCode(), res.Body)
	}
}

// dialReq is a dial request to number on trunk, streaming to fc's StreamURL(label).
func dialReq(fc *fakeconsumer.Consumer, trunk, number, label string) api.CallCreateRequest {
	return api.CallCreateRequest{
		To: number, From: fromNum, TrunkId: trunk, StreamUrl: fc.StreamURL(label),
	}
}

// dialResult is the outcome of POST /v1/calls.
type dialResult struct {
	status int
	call   *api.Call
	err    *apiError
	header http.Header
	body   []byte
}

// apiError is the contract error object.
type apiError struct {
	Code        string         `json:"code"`
	Message     string         `json:"message"`
	SIPStatus   *int           `json:"sip_status"`
	RetryAfterS *int           `json:"retry_after_s"`
	Details     map[string]any `json:"details"`
}

func parseError(body []byte) *apiError {
	var env struct {
		Error *apiError `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return nil
	}
	return env.Error
}

func dial(t testing.TB, ctl *fakeconsumer.Control, req api.CallCreateRequest, idem string) dialResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := ctl.Dial(ctx, req, idem)
	if err != nil {
		t.Fatalf("dial %s: %v", req.To, err)
	}
	out := dialResult{status: res.StatusCode(), call: res.JSON201, header: res.HTTPResponse.Header, body: res.Body}
	if out.call == nil {
		out.err = parseError(res.Body)
	}
	return out
}

// mustDial dials and requires 201.
func mustDial(t testing.TB, ctl *fakeconsumer.Control, req api.CallCreateRequest) api.Call {
	t.Helper()
	r := dial(t, ctl, req, "")
	if r.status != http.StatusCreated {
		t.Fatalf("dial %s: %d %s", req.To, r.status, r.body)
	}
	return *r.call
}

// expectError requires an error response with this HTTP status and code.
func expectError(t testing.TB, r dialResult, status int, code string) *apiError {
	t.Helper()
	if r.status != status || r.err == nil || r.err.Code != code {
		t.Fatalf("got %d %s, want %d %s", r.status, r.body, status, code)
	}
	return r.err
}

func ptr[T any](v T) *T { return &v }

func ctxT(t testing.TB, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// hangup waits for the call's hangup callback and checks status, reason and ended_by
// ("" reason means null).
func hangup(t testing.TB, fc *fakeconsumer.Consumer, callID, status, reason, endedBy string) fakeconsumer.Event {
	t.Helper()
	ev, err := fc.WaitHangup(ctxT(t, 40*time.Second), callID)
	if err != nil {
		t.Fatalf("no hangup for %s: %v; events %v", callID, err, fc.EventNames(callID))
	}
	if ev.Status() != status || ev.Reason() != reason || ev.String("ended_by") != endedBy {
		t.Fatalf("hangup %s/%s/%s, want %s/%s/%s: %s", ev.Status(), ev.Reason(), ev.String("ended_by"),
			status, reason, endedBy, ev.Body)
	}
	return ev
}

// q850 returns the hangup's q850 (-1 when null).
func q850(ev fakeconsumer.Event) int {
	if n, ok := ev.Int("q850"); ok {
		return int(n)
	}
	return -1
}

func sipStatus(ev fakeconsumer.Event) int {
	if n, ok := ev.Int("sip_status"); ok {
		return int(n)
	}
	return -1
}

// waitCall waits until the trunk has a call to number.
func waitCall(t testing.TB, tr *simtrunk.Trunk, number string) *simtrunk.Call {
	t.Helper()
	c, err := tr.WaitCall(ctxT(t, 10*time.Second), func(c *simtrunk.Call) bool { return c.State().To == number })
	if err != nil {
		t.Fatalf("trunk never saw a call to %s: %v", number, err)
	}
	return c
}

// getCall reads GET /v1/calls/{id}.
func getCall(t testing.TB, ctl *fakeconsumer.Control, id string) (int, *api.Call) {
	t.Helper()
	res, err := ctl.GetCall(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode(), res.JSON200
}

// eventually polls cond every 20 ms for up to d.
func eventually(t testing.TB, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// metrics fetches the Prometheus text from the ops endpoint.
func (e *edge) metrics(t testing.TB) string {
	t.Helper()
	res, err := http.Get(e.app.OpsURL() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// metricValue returns the value of the first series of name whose labels contain every
// label fragment (like `consumer="agency"`), or -1.
func metricValue(text, name string, labels ...string) float64 {
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+" ") {
			continue
		}
		ok := true
		for _, l := range labels {
			if !strings.Contains(line, l) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		var v float64
		if _, err := fmt.Sscan(line[strings.LastIndexByte(line, ' ')+1:], &v); err == nil {
			return v
		}
	}
	return -1
}
