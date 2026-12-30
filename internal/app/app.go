package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/clips"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/dids"
	"github.com/sapieonic/gossip/internal/egress"
	"github.com/sapieonic/gossip/internal/inbound"
	"github.com/sapieonic/gossip/internal/journal"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/register"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/session"
	"github.com/sapieonic/gossip/internal/session/sessionapi"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/adapters"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/internal/urlpolicy"
)

// Shutdown bounds used by Stop.
const (
	// CallEndGrace is how long Stop waits after the drain deadline for the calls ended
	// with system_shutdown to finish (their CANCEL or BYE transactions).
	CallEndGrace = 40 * time.Second
	// ForceEndGrace is how long Stop waits, once it has ended the calls still live itself
	// (its ctx ended before they did), for their CANCEL, BYE or reject transactions and
	// their hangup callbacks to be queued.
	ForceEndGrace = 5 * time.Second
	// UploaderStopTimeout is how long uploads in flight may finish at shutdown.
	UploaderStopTimeout = 10 * time.Second
	// DefaultCallbackFlush bounds the flush of queued callbacks when
	// config.ShutdownCallbackFlush is zero.
	DefaultCallbackFlush = 30 * time.Second
	// HTTPShutdownTimeout bounds the HTTP servers' graceful shutdown.
	HTTPShutdownTimeout = 5 * time.Second
	// RecoveryTimeout bounds the crash recovery of journaled calls at Start (ADR 0030):
	// their BYEs and final callbacks. Calls not reached stay in the journal.
	RecoveryTimeout = 30 * time.Second
)

// StopTimeout is the longest Stop can take with cfg when its ctx allows the full drain:
// the drain deadline, the call-end grace, then the bounded steps that follow.
func StopTimeout(cfg config.Config) time.Duration {
	return cfg.DrainDeadline + CallEndGrace + ForceEndGrace + UploaderStopTimeout +
		callbackFlush(cfg) + HTTPShutdownTimeout
}

func callbackFlush(cfg config.Config) time.Duration {
	if cfg.ShutdownCallbackFlush > 0 {
		return cfg.ShutdownCallbackFlush
	}
	return DefaultCallbackFlush
}

// Options are the parts of the edge that are not configuration: the logger, the version,
// and test hooks. The zero value is the production setup.
type Options struct {
	// Logger receives every component's logs; nil discards them.
	Logger *slog.Logger
	// Version is reported by GET /v1/health ("" uses control.Version).
	Version string
	// Metrics is the metric set; nil builds one with the Go runtime collectors.
	Metrics *telemetry.Metrics

	// TrunkGuard resolves and checks trunk hosts. nil is the production guard:
	// trunks.PublicGuard on net.DefaultResolver with the external and bind addresses as
	// the edge's own. Tests pass PublicGuard{}.AllowLoopbackForTests().
	TrunkGuard trunks.HostGuard
	// ObjectStore stores recordings. nil uses Amazon S3 (recording.NewS3Store) with the
	// default credential chain; tests pass a *recording.MemStore.
	ObjectStore recording.ObjectStore
	// AllowLoopbackMedia lets calls send RTP to loopback SDP addresses (tests with the
	// simulated trunk on 127.0.0.1). Never set it in production.
	AllowLoopbackMedia bool
	// AllowLoopbackEgress lets callbacks, inbound offers and media WebSockets connect to
	// loopback addresses (tests whose consumer listens on 127.0.0.1). Never set it in
	// production, where those clients refuse loopback, link-local (cloud metadata),
	// unspecified, multicast, reserved and the edge's own addresses (internal/egress).
	AllowLoopbackEgress bool
	// DrainRetryAfter is the Retry-After of the 503 to inbound INVITEs while draining
	// (zero: 60 s).
	DrainRetryAfter time.Duration
	// SourceLimits are the per-IP SIP rate limits (zero: netguard defaults).
	SourceLimits netguard.Limits

	// CallbackRetry is the callback retry policy (zero: the contract policy).
	CallbackRetry callbacks.RetryPolicy
	// CallbackStore is the outbox for call callbacks (ringing, answer, hangup,
	// inbound-status); Start re-queues what it holds (ADR 0028). nil uses
	// callbacks.NopStore: those callbacks live in memory only. There is no configuration
	// variable because no durable implementation exists yet.
	CallbackStore callbacks.Store
	// UploadInitialBackoff and UploadMaxBackoff bound the recording upload back-off
	// (zero: the uploader's defaults).
	UploadInitialBackoff, UploadMaxBackoff time.Duration
	// ProbeJitter overrides the wait before each scheduled OPTIONS probe (tests use a
	// short fixed wait instead of interval_s, whose minimum is 10 s).
	ProbeJitter func(interval time.Duration, first bool) time.Duration
	// ProbeTimeout bounds one OPTIONS probe (zero: 4 s).
	ProbeTimeout time.Duration
	// RegisterStartSpread spreads the first REGISTER of each trunk (zero: the register
	// package default; negative: none).
	RegisterStartSpread time.Duration
	// Dialog tunes the SIP dialog layer (its Logger is always replaced).
	Dialog dialog.Config

	// OTel is the OTLP export of this process (ADR 0032); nil (the disabled state) exports
	// nothing and traces nothing.
	OTel *telemetry.OTel
	// BootID is this instance's boot id ("boot_" + ULID, NewBootID); "" makes a new one.
	// cmd/gossip creates it before the logger so the OTel resource carries it.
	BootID string
}

// NewBootID returns a new boot id: "boot_" followed by a ULID (ADR 0003).
func NewBootID() string { return "boot_" + core.NewULID() }

// App is the whole edge. Build it with New, then Start and Stop it once each.
type App struct {
	cfg       config.Config
	opts      Options
	log       *slog.Logger
	bootID    string
	startedAt time.Time

	metrics   *telemetry.Metrics
	ownMetric bool
	filter    *netguard.SourceFilter
	// trunkGuard classifies trunk addresses (trunk hosts, inbound sources, and the
	// destinations of recovered BYEs).
	trunkGuard trunks.HostGuard
	// urls is the consumers' URL policy (allowed prefixes, ADR 0022).
	urls        *urlpolicy.Policy
	stack       *sip.Stack
	layer       *dialog.Layer
	ports       *rtp.PortPool
	trunks      *trunks.Registry
	dids        *dids.Table
	limits      *limits.Limiter
	callbacks   *callbacks.Dispatcher
	cbDrops     *shutdownDrops
	register    *register.Manager
	spool       *recording.Spool
	store       recording.ObjectStore
	uploader    *recording.Uploader
	recObserver *lateRecordingObserver
	journal     *journal.Journal
	clips       *clips.Library
	own         []netip.Addr
	egress      *http.Client
	knownDialog lateKnownDialog
	connInUse   lateConnInUse
	calls       *session.Manager
	control     *control.Server
	inbound     *inbound.Router

	controlLn, opsLn   net.Listener
	controlSrv, opsSrv *http.Server

	stackCtx      context.Context
	stopStack     context.CancelFunc
	stopRegister  context.CancelFunc
	registerDone  chan struct{}
	uploaderDone  chan struct{}
	httpDone      sync.WaitGroup
	startOnce     sync.Once
	stopOnce      sync.Once
	started       bool
	stopErr       error
	closers       []func() // undo of New when it fails half-way, in reverse order
	stateMu       sync.Mutex
	stoppedSignal chan struct{}
}

// New builds the edge and binds its sockets. Nothing is served until Start.
func New(cfg config.Config, opts Options) (*App, error) {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	bootID := opts.BootID
	if bootID == "" {
		bootID = NewBootID()
	}
	a := &App{
		cfg: cfg, opts: opts, log: log,
		bootID:        bootID,
		startedAt:     time.Now(),
		stoppedSignal: make(chan struct{}),
	}
	for _, build := range []func() error{
		a.buildMetrics, a.buildEgress, a.buildSIP, a.buildTrunks, a.buildRecording, a.buildCalls,
		a.buildControl, a.setupInbound,
		a.buildMetricExtras,
	} {
		if err := build(); err != nil {
			a.undo()
			return nil, err
		}
	}
	return a, nil
}

func (a *App) onUndo(f func()) { a.closers = append(a.closers, f) }

func (a *App) undo() {
	for i := len(a.closers) - 1; i >= 0; i-- {
		a.closers[i]()
	}
	a.closers = nil
}

// buildMetrics builds the metric set, with the OTLP reader and the process resource
// when OTLP metrics are on (ADR 0032 §5). A test that passes Options.Metrics brings its
// own meter provider: the OTLP reader is not attached to it.
func (a *App) buildMetrics() error {
	a.metrics = a.opts.Metrics
	if a.metrics == nil {
		mo := telemetry.Options{RuntimeMetrics: true}
		if a.opts.OTel.Enabled() {
			mo.Readers = []sdkmetric.Reader{a.opts.OTel.MetricReader()}
			mo.Resource = a.opts.OTel.Resource()
		}
		m, err := telemetry.New(mo)
		if err != nil {
			return err
		}
		a.metrics, a.ownMetric = m, true
		a.onUndo(func() { _ = m.Shutdown(context.Background()) })
	}
	version := a.opts.Version
	if version == "" {
		version = control.Version
	}
	a.metrics.BuildInfo(version)
	return nil
}

func (a *App) buildSIP() error {
	cfg := a.cfg
	a.filter = netguard.NewSourceFilter(a.opts.SourceLimits)
	stack, err := sip.New(sip.Config{
		BindIP: cfg.BindIP, ExternalIP: cfg.ExternalIP,
		UDPPort: cfg.SIPPortUDP, TCPPort: cfg.SIPPortTCP,
		Filter: a.filter, OnDrop: adapters.SIPDrop(a.metrics),
		TCPIdleTimeout:         cfg.SIPTCPIdleTimeout,
		TCPFirstMessageTimeout: cfg.SIPTCPFirstMessageTimeout,
		MaxTCPConnsPerIP:       cfg.SIPTCPMaxConnsPerIP,
		MaxTCPConns:            cfg.SIPTCPMaxConns,
		KnownDialog:            a.knownDialog.known,
		ConnInUse:              a.connInUse.inUse,
		Logger:                 a.log,
	})
	if err != nil {
		return err
	}
	a.stack = stack
	a.onUndo(func() { _ = stack.Close() })
	// Process-wide, like sipgo's package-level logger that carries the TCP lines.
	sip.OnParseFailure(a.metrics.SIPParseError)
	// Panics contained on goroutines that serve no single call (the SIP stack, probes,
	// REGISTER loops, boot recovery, uploads; ADR 0042) count with consumer none.
	core.SetPanicCounter(func(component string) { a.metrics.Panic(telemetry.ConsumerNone, component) })
	dcfg := a.opts.Dialog
	dcfg.Logger = a.log
	if dcfg.SessionExpires == 0 && cfg.SessionExpires > 0 {
		dcfg.SessionExpires = int(cfg.SessionExpires / time.Second)
	}
	layer, err := dialog.New(stack, dcfg)
	if err != nil {
		return err
	}
	a.layer = layer
	a.knownDialog.set(knownDialogOf(layer))
	a.connInUse.l.Store(layer)
	a.onUndo(layer.Close)
	a.ports, err = rtp.NewPortPool(cfg.RTPPorts.Min, cfg.RTPPorts.Max)
	return err
}

// ownAddrs are the edge's own addresses (external, bind and interface addresses), which a
// trunk host or a media peer may never be.
func (a *App) ownAddrs() []netip.Addr {
	if a.own != nil {
		return a.own
	}
	own := []netip.Addr{a.cfg.ExternalIP.Unmap()}
	add := func(ip netip.Addr) {
		ip = ip.Unmap()
		if ip.IsValid() && !ip.IsUnspecified() && !slices.Contains(own, ip) {
			own = append(own, ip)
		}
	}
	add(a.cfg.BindIP)
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, ad := range addrs {
			if p, err := netip.ParsePrefix(ad.String()); err == nil {
				add(p.Addr())
			}
		}
	}
	a.own = own
	return own
}

// buildEgress builds the HTTP client of every connection to a consumer service
// (callbacks, inbound offers, media WebSocket upgrades): it checks each address it
// connects to, after DNS resolution, against the egress policy, and trusts the system
// roots plus GOSSIP_CONSUMER_CA_FILE. One client (and transport) is shared. With OTLP on,
// each request carries the traceparent of its context (ADR 0032 §9).
func (a *App) buildEgress() error {
	pool, err := config.ConsumerCAPool(a.cfg.ConsumerCAFile)
	if err != nil {
		return fmt.Errorf("app: consumer CA file: %w", err)
	}
	t := egress.Policy{
		Own:           a.ownAddrs(),
		AllowLoopback: a.opts.AllowLoopbackEgress || a.cfg.AllowLoopbackConsumerHosts,
	}.Transport()
	if pool != nil {
		t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	a.egress = &http.Client{Transport: a.opts.OTel.Transport(t)}
	return nil
}

// egressClient returns the client built by buildEgress.
func (a *App) egressClient() *http.Client { return a.egress }

// allowedPrefixes maps each consumer to its allowed URL prefixes.
func allowedPrefixes(cfg config.Config) map[core.ConsumerID][]string {
	out := make(map[core.ConsumerID][]string, len(cfg.Consumers))
	for id, c := range cfg.Consumers {
		out[id] = c.AllowedURLPrefixes
	}
	return out
}

func (a *App) buildTrunks() error {
	cfg := a.cfg
	quotas := make(map[core.ConsumerID]limits.ConsumerQuota, len(cfg.Consumers))
	for id, c := range cfg.Consumers {
		quotas[id] = limits.ConsumerQuota{Reserved: c.ReservedChannels, Max: c.MaxChannels, CPS: c.CPS}
	}
	lim, err := limits.New(limits.Config{GlobalChannels: cfg.GlobalChannels, Consumers: quotas,
		InboundTrunkCPS:            cfg.InboundCPSPerTrunk,
		InboundUnconfirmedTrunk:    cfg.InboundUnconfirmedPerTrunk,
		InboundUnconfirmedConsumer: cfg.InboundUnconfirmedPerConsumer})
	if err != nil {
		return err
	}
	a.limits = lim

	guard := a.opts.TrunkGuard
	if guard == nil {
		pg := trunks.PublicGuard{Resolver: net.DefaultResolver, Own: a.ownAddrs()}
		if cfg.AllowPrivateTrunkHosts {
			pg = pg.AllowPrivateForDevelopment()
		}
		guard = pg
	}
	a.trunkGuard = guard
	// The registry and the DID table need each other (DELETE of a trunk that DIDs use;
	// a DID's trunk must exist), and the register manager needs the registry while the
	// registry's hooks kick the manager: late-bound through these two.
	didCount := &lateDIDs{}
	var regMgr *register.Manager
	kick := func() {
		if regMgr != nil {
			regMgr.Kick()
		}
	}
	trunkDeleted := adapters.TrunkDeleted(a.metrics)
	a.trunks = trunks.New(trunks.Config{
		Guard:                      guard,
		Sources:                    a.filter,
		DIDs:                       didCount,
		Channels:                   lim,
		Prober:                     trunks.NewSIPProber(a.stack, a.opts.ProbeTimeout),
		Quota:                      trunkQuota(cfg),
		OnStateChange:              adapters.TrunkStateChange(a.metrics),
		Jitter:                     a.opts.ProbeJitter,
		AllowedDestinationPrefixes: cfg.AllowedDestinationPrefixes,
		TracerProvider:             a.tracerProvider(),
		OnPut:                      func(core.TrunkKey, bool) { kick() },
		OnDelete: func(k core.TrunkKey) {
			trunkDeleted(k)
			lim.ForgetTrunk(k)
			kick()
		},
		Logger: a.log,
	})
	a.onUndo(a.trunks.Close)
	lib, err := clips.Load(cfg.ClipsDir)
	if err != nil {
		return fmt.Errorf("app: fallback clips: %w", err)
	}
	a.clips = lib
	a.dids = dids.New(dids.Config{Trunks: a.trunks, Clips: lib, MaxDIDs: maxDIDs(cfg), AllowedPrefixes: didPrefixes(cfg), Logger: a.log,
		OnPut: func(c core.ConsumerID, r dids.PutResult) { a.metrics.DIDPut(string(c), string(r)) }})
	didCount.set(a.dids)
	adapters.Inventory(a.metrics, cfg.ConsumerIDs(), a.trunks, a.dids)

	regMgr, err = register.New(register.Config{
		Registry:    a.trunks,
		Sender:      register.NewSIPSender(a.stack, 0),
		StartSpread: a.opts.RegisterStartSpread,
		OnFailure: func(k core.TrunkKey, r register.FailureReason) {
			a.metrics.RegisterFailure(string(k.Consumer), k.ID, string(r))
		},
		Logger: a.log,
	})
	if err != nil {
		return err
	}
	a.register = regMgr

	cbs := make(callbacks.ConsumerMap, len(cfg.Consumers))
	for id, c := range cfg.Consumers {
		cbs[id] = callbacks.Consumer{ID: id, CallbackSecrets: c.CallbackSecrets, CallbackURL: c.CallbackURL}
	}
	a.cbDrops = &shutdownDrops{next: adapters.Callbacks(a.metrics)}
	disp, err := callbacks.NewDispatcher(callbacks.Options{
		Consumers: cbs, Retry: a.opts.CallbackRetry, HTTPClient: a.egressClient(),
		Observer: a.cbDrops, Logger: a.log, Store: a.opts.CallbackStore,
		OnPanic:        a.countPanic(core.ComponentCallbacks),
		TracerProvider: a.tracerProvider(),
	})
	if err != nil {
		return err
	}
	a.callbacks = disp
	a.onUndo(func() { _ = disp.Close(context.Background()) })
	return nil
}

func (a *App) buildRecording() error {
	// The consumers' URL policy: the call manager checks URLs at call time with it, and
	// the uploader re-checks the URLs stored in spool items it resumes (ADR 0042).
	a.urls = urlpolicy.New(allowedPrefixes(a.cfg), a.cfg.AllowInsecureURLs)
	spool, err := recording.NewSpool(recording.SpoolOptions{Dir: a.cfg.SpoolDir, Logger: a.log,
		OnPanic: a.countPanic(core.ComponentRecorder)})
	if err != nil {
		return err
	}
	a.spool = spool
	a.store = a.opts.ObjectStore
	if a.store == nil {
		s3, err := recording.NewS3Store(context.Background(), recording.S3Options{BucketOwners: bucketOwners(a.cfg)})
		if err != nil {
			return err
		}
		a.store = s3
	}
	// The uploader reports to the call manager, which is built after it.
	obs := &lateRecordingObserver{metrics: a.metrics}
	up, err := recording.NewUploader(recording.UploaderOptions{
		Spool: spool, Store: a.store, Callbacks: a.callbacks,
		MaxSpoolAge:    a.cfg.RecordingMaxSpoolAge,
		InitialBackoff: a.opts.UploadInitialBackoff, MaxBackoff: a.opts.UploadMaxBackoff,
		Observer: obs, Logger: a.log,
		TracerProvider: a.tracerProvider(),
		CallbackURLAllowed: func(c core.ConsumerID, raw string) bool {
			return a.urls.Allowed(c, raw, urlpolicy.HTTP)
		},
	})
	if err != nil {
		return err
	}
	a.uploader = up
	a.recObserver = obs
	// The journal is always opened so that entries a previous run left are recovered;
	// GOSSIP_DIALOG_JOURNAL only decides whether new calls are journaled.
	j, err := journal.Open(journal.Options{SpoolDir: a.cfg.SpoolDir, Logger: a.log})
	if err != nil {
		return err
	}
	a.journal = j
	a.onUndo(j.Close)
	return nil
}

func (a *App) buildCalls() error {
	cfg := a.cfg
	m, err := session.New(session.Config{
		ExternalIP:            cfg.ExternalIP,
		Consumers:             session.ConsumersFromConfig(cfg.Consumers),
		DialResponseTimeout:   cfg.DialResponseTimeout,
		NoRTPTimeout:          cfg.NoRTPTimeout,
		StreamReconnectWindow: cfg.StreamReconnectWindow,
		OfferBudget:           cfg.OfferBudget,
		Retention:             cfg.CallRetention,
		MaxEndedPerConsumer:   cfg.EndedCallsPerConsumer,
		DrainRetryAfter:       a.opts.DrainRetryAfter,
		AllowInsecureURLs:     cfg.AllowInsecureURLs,
		WSHTTPClient:          a.egressClient(),
	}, session.Deps{
		Trunks: a.trunks, Limits: a.limits, UAC: session.LayerUAC(a.layer),
		Streams: &session.RTPAllocator{Pool: a.ports, Config: a.rtpConfig()},
		Sockets: session.WSDialer{}, Bridges: session.MediaBridges{}, Callbacks: a.callbacks,
		Recorders: session.SpoolRecorders{Spool: a.spool}, Uploads: a.uploader,
		Presigner: session.StorePresigner{Store: a.store, TTL: cfg.RecordingPresignTTL},
		Offers: callbacks.NewOfferClient(callbacks.OfferClientOptions{Logger: a.log, HTTPClient: a.egressClient(),
			TracerProvider: a.tracerProvider()}),
		Clips:   a.clips,
		URLs:    a.urls,
		Metrics: a.metrics, Logger: a.log,
		Journal:        a.dialogJournal(),
		TracerProvider: a.tracerProvider(),
	})
	if err != nil {
		return err
	}
	a.calls = m
	a.recObserver.set(m.RecordingObserver(recordingMetrics{a.metrics}))
	a.onUndo(m.Close)
	return nil
}

func (a *App) buildControl() error {
	opts := control.OptionsFromConfig(a.cfg)
	opts.BootID = a.bootID
	opts.Version = a.opts.Version
	opts.StartedAt = a.startedAt
	opts.Calls = sessionapi.Calls{M: a.calls}
	opts.Trunks = trunkAPI{r: a.trunks}
	opts.DIDs = didAPI{t: a.dids}
	opts.Drainer = sessionapi.Drainer{M: a.calls}
	opts.Metrics = a.metrics
	opts.Logger = a.log
	// With traces off the provider is nil and the tracing middleware does nothing.
	opts.TracerProvider = a.tracerProvider()
	opts.Propagator = a.opts.OTel.Propagator()
	srv, err := control.New(opts)
	if err != nil {
		return err
	}
	a.control = srv

	lc := net.ListenConfig{}
	a.controlLn, err = lc.Listen(context.Background(), "tcp", a.cfg.ControlAddr.String())
	if err != nil {
		return fmt.Errorf("app: control listener: %w", err)
	}
	cl := newLimitListener(a.controlLn, a.cfg.HTTPMaxConns, a.cfg.HTTPMaxConnsPerIP)
	cl.refused = func(reason string) { a.metrics.HTTPConnectionRefused(telemetry.HTTPServerControl, reason) }
	a.controlLn = cl
	ctl := a.controlLn
	a.onUndo(func() { _ = ctl.Close() })
	a.opsLn, err = lc.Listen(context.Background(), "tcp", a.cfg.OpsAddr.String())
	if err != nil {
		return fmt.Errorf("app: ops listener: %w", err)
	}
	ol := newLimitListener(a.opsLn, a.cfg.HTTPMaxConns, a.cfg.HTTPMaxConnsPerIP)
	ol.refused = func(reason string) { a.metrics.HTTPConnectionRefused(telemetry.HTTPServerOps, reason) }
	a.opsLn = ol
	ops := a.opsLn
	a.onUndo(func() { _ = ops.Close() })
	errLog := slog.NewLogLogger(a.log.Handler(), slog.LevelWarn)
	a.controlSrv = newHTTPServer(srv.Handler(), controlWriteTimeout(a.cfg.DialResponseTimeout), errLog)
	a.opsSrv = newHTTPServer(a.opsHandler(), opsWriteTimeout, errLog)
	return nil
}

// Start serves SIP, the control API and the ops endpoint, and starts the OPTIONS-driven
// trunk registry, the REGISTER loops and the recording uploader (which first resumes
// whatever the spool holds from an earlier run). ctx bounds start-up only.
func (a *App) Start(ctx context.Context) error {
	err := errors.New("app: already started")
	a.startOnce.Do(func() { err = a.start(ctx) })
	return err
}

func (a *App) start(ctx context.Context) error {
	// The stack serves until its context ends: a context of our own, cancelled by Stop.
	a.stackCtx, a.stopStack = context.WithCancel(context.WithoutCancel(ctx))
	if err := a.stack.Start(a.stackCtx); err != nil {
		a.stopStack()
		return err
	}
	a.closers = nil // Stop owns the teardown from here on
	a.stateMu.Lock()
	a.started = true
	a.stateMu.Unlock()

	// Callbacks a previous process left in the outbox go first, before the recording
	// uploader re-emits anything for the same calls. A store that cannot be read does not
	// stop the edge.
	if _, err := a.callbacks.Restore(ctx); err != nil {
		a.log.Error("callback outbox not restored", "error", err)
	}
	// Calls a crashed process left answered: BYE and final callback, before the uploader
	// scans the spool (their recordings' callbacks come after) and before traffic.
	a.recoverDialogs(ctx)

	regCtx, stopReg := context.WithCancel(context.Background())
	a.stopRegister, a.registerDone = stopReg, make(chan struct{})
	go func() { defer close(a.registerDone); a.register.Run(regCtx) }()

	a.uploaderDone = make(chan struct{})
	go func() {
		defer close(a.uploaderDone)
		// Stopped by Stop (uploader.Stop), not by the start-up ctx.
		if err := a.uploader.Run(context.WithoutCancel(ctx)); err != nil {
			a.log.Error("recording uploader stopped", "error", err)
		}
	}()

	for _, s := range []struct {
		srv *http.Server
		ln  net.Listener
		on  string
	}{{a.controlSrv, a.controlLn, "control"}, {a.opsSrv, a.opsLn, "ops"}} {
		a.httpDone.Add(1)
		go func() {
			defer a.httpDone.Done()
			if err := s.srv.Serve(s.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				a.log.Error("http server stopped", "server", s.on, "error", err)
			}
		}()
	}
	if a.cfg.AllowInsecureURLs {
		a.log.Warn("GOSSIP_ALLOW_INSECURE_URLS is set: ws:// and http:// consumer URLs are accepted; local development only")
	}
	if a.cfg.AllowPrivateTrunkHosts {
		a.log.Warn("GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS is set: loopback and private trunk hosts and media addresses are accepted; local development only")
	}
	if a.cfg.AllowLoopbackConsumerHosts {
		a.log.Warn("GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS is set: callbacks, offers and media WebSockets may connect to loopback; local development only")
	}
	if a.cfg.AllowPrivateExternalIP {
		a.log.Warn("GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is set: the external address may be non-public; local development only",
			"external_ip", a.cfg.ExternalIP)
	}
	for _, w := range a.cfg.Warnings() {
		a.log.Warn(w)
	}
	a.log.Info("started",
		"boot_id", a.bootID,
		"sip_udp", a.stack.LocalAddr(sip.UDP), "sip_tcp", a.stack.LocalAddr(sip.TCP),
		"control", a.controlLn.Addr().String(), "ops", a.opsLn.Addr().String())
	a.announceStart()
	return nil
}

// announceStart tells every consumer that this process has started, so that they push their
// trunks and DIDs (the edge-started callback, ADR 0044). It is the very last step of a start
// that succeeded: the control API serves by now (its listener has been bound since New, so a
// request that beats the first Accept waits in the backlog), and crash recovery is over, so
// the control API never takes a push that recovery's source filter reset would undo. The
// final callbacks recovery queued go out on their own, so they may arrive before or after.
func (a *App) announceStart() {
	at := callbacks.At(time.Now())
	for _, id := range a.cfg.ConsumerIDs() {
		a.callbacks.Announce(&callbacks.EdgeStarted{Consumer: id, OccurredAt: at, BootID: a.bootID})
	}
}

// Stop shuts the edge down gracefully (see the package doc). It drains with the
// configured DrainDeadline, or with the deadline of a drain already running when that is
// sooner, and waits for the live calls until that deadline plus CallEndGrace, or until ctx
// ends if sooner. Calls still live then are ended at once with system_shutdown, and Stop
// waits up to ForceEndGrace for their transactions and callbacks before closing anything.
// The steps after that have bounds of their own, whatever is left of ctx: the uploader
// (UploaderStopTimeout), the callback flush (config ShutdownCallbackFlush) and the HTTP
// servers (HTTPShutdownTimeout); StopTimeout adds them up. Stop without Start releases
// what New bound.
func (a *App) Stop(ctx context.Context) error {
	a.stopOnce.Do(func() {
		a.stopErr = a.stop(ctx)
		close(a.stoppedSignal)
	})
	return a.stopErr
}

// Stopped is closed when Stop has finished.
func (a *App) Stopped() <-chan struct{} { return a.stoppedSignal }

func (a *App) stop(ctx context.Context) error {
	a.stateMu.Lock()
	started := a.started
	a.stateMu.Unlock()
	if !started {
		a.undo()
		return nil
	}
	var errs []error

	// 1. Drain, end the live calls and wait for them, before closing anything they use.
	if err := a.endCalls(ctx); err != nil {
		errs = append(errs, err)
	}
	a.calls.Close()
	// Every call that ended queued its journal deletion; calls still live (an unclean stop)
	// keep their entries, and the next start ends them.
	a.journal.Close()

	// 2. Stop uploading: uploads in flight may finish within UploaderStopTimeout, then
	// they are cancelled; whatever is not uploaded stays in the spool for the next start.
	upCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), UploaderStopTimeout)
	if err := a.uploader.Stop(upCtx); err != nil {
		a.log.Warn("stopping: recording uploads interrupted; they resume from the spool at the next start", "error", err)
	}
	cancel()
	<-a.uploaderDone

	// 3. Flush the queued callbacks, with a budget of its own.
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callbackFlush(a.cfg))
	if err := a.callbacks.Close(flushCtx); err != nil {
		errs = append(errs, fmt.Errorf("app: callbacks not flushed: %w", err))
	}
	cancel()
	a.cbDrops.report(a.log)

	// 4. REGISTER loops send their un-REGISTER over the stack, so before closing it.
	a.stopRegister()
	<-a.registerDone
	a.trunks.Close()

	// 5. SIP.
	a.layer.Close()
	a.stopStack()
	_ = a.stack.Close()

	// 6. HTTP last, so health shows the drain until the end. Then, after the stopped line,
	// the OTLP export (logs with that line, traces, then a final metric collection) within
	// what is left of the same deadline: telemetry never makes the stop longer (ADR 0032 §8).
	httpCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), HTTPShutdownTimeout)
	defer cancel()
	for _, s := range []*http.Server{a.controlSrv, a.opsSrv} {
		if err := s.Shutdown(httpCtx); err != nil {
			_ = s.Close()
		}
	}
	a.httpDone.Wait()
	a.log.Info("stopped", "boot_id", a.bootID)
	if err := a.opts.OTel.Shutdown(httpCtx); err != nil {
		a.log.Debug("telemetry export shut down with an error", "error", err)
	}
	if a.ownMetric {
		_ = a.metrics.Shutdown(httpCtx)
	}
	return errors.Join(errs...)
}

// BootID returns the boot id ("boot_" + ULID) of this instance.
func (a *App) BootID() string { return a.bootID }

// ControlURL returns the base URL of the control API ("http://127.0.0.1:8080").
func (a *App) ControlURL() string { return "http://" + a.controlLn.Addr().String() }

// OpsURL returns the base URL of the ops endpoint (/metrics, /healthz).
func (a *App) OpsURL() string { return "http://" + a.opsLn.Addr().String() }

// SIPAddr returns the bound SIP listening address for a transport.
func (a *App) SIPAddr(t sip.Transport) netip.AddrPort { return a.stack.LocalAddr(t) }

// MetricsHandler returns the ops handler (/metrics, /healthz and /readyz).
func (a *App) MetricsHandler() http.Handler { return a.opsHandler() }

// Metrics returns the metric set.
func (a *App) Metrics() *telemetry.Metrics { return a.metrics }

// Calls returns the call manager (for tests and diagnostics).
func (a *App) Calls() *session.Manager { return a.calls }

// Trunks returns the trunk registry (for tests and diagnostics).
func (a *App) Trunks() *trunks.Registry { return a.trunks }

// RTPPorts reports how many RTP port pairs are free and how many the pool holds (for tests
// and diagnostics: with no call live, free == size).
func (a *App) RTPPorts() (free, size int) { return a.ports.Free(), a.ports.Size() }

// Drain starts drain mode with deadline, as POST /v1/admin/drain does.
func (a *App) Drain(deadline time.Time) session.DrainStatus { return a.calls.Drain(deadline) }

// rtpConfig is the one place the calls' RTP stream configuration is built. Media peers
// must be public addresses other than our own (rtp's default policy), unless
// AllowLoopbackMedia (tests) also allows loopback ones, or GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS
// (development) loopback and private ones.
func (a *App) rtpConfig() rtp.Config {
	c := rtp.Config{BindIP: a.cfg.BindIP, Logger: a.log, OwnAddrs: a.ownAddrs()}
	loopback := a.opts.AllowLoopbackMedia || a.cfg.AllowPrivateTrunkHosts
	private := a.cfg.AllowPrivateTrunkHosts
	if loopback {
		own := a.ownAddrs()
		c.RemoteAllowed = func(ad netip.Addr) bool {
			ad = ad.Unmap()
			if ad.IsLoopback() {
				return true
			}
			switch netguard.ClassifyOwn(ad, own) {
			case netguard.ClassPublic:
				return true
			case netguard.ClassPrivate, netguard.ClassCGNAT:
				return private
			default:
				return false
			}
		}
	}
	return c
}

// countPanic counts panics a component contains itself (sip_panics_total).
func (a *App) countPanic(component string) func(core.ConsumerID) {
	return func(c core.ConsumerID) { a.metrics.Panic(string(c), component) }
}

// bucketOwners maps each consumer's recording bucket to its expected owner account
// (GOSSIP_CONSUMER_<ID>_RECORDING_BUCKET_OWNER), for S3's ExpectedBucketOwner.
func bucketOwners(cfg config.Config) map[string]string {
	m := map[string]string{}
	for _, c := range cfg.Consumers {
		if c.RecordingBucket != "" && c.RecordingBucketOwner != "" {
			m[c.RecordingBucket] = c.RecordingBucketOwner
		}
	}
	return m
}
