package register

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

// Registry is what the manager needs from the trunk registry;
// *trunks.Registry implements it.
type Registry interface {
	All() []trunks.Trunk
	Target(key core.TrunkKey) (trunks.Target, bool)
	SetRegistration(key core.TrunkKey, gen uint64, st trunks.Registration) bool
}

var _ Registry = (*trunks.Registry)(nil)

// FailureReason labels a failed REGISTER (sip_register_failures_total).
type FailureReason string

// Failure reasons.
const (
	FailureAuth     FailureReason = "auth"     // credentials refused, foreign realm
	FailureTimeout  FailureReason = "timeout"  // no final response
	FailureRejected FailureReason = "rejected" // another non-2xx final response
	FailureError    FailureReason = "error"    // transport failure
)

// Defaults of Config.
const (
	DefaultStartSpread       = 5 * time.Second
	DefaultResyncInterval    = 30 * time.Second
	DefaultUnregisterTimeout = 2 * time.Second
)

// Config configures a Manager. Registry and Sender are required.
type Config struct {
	Registry Registry
	// Sender sends REGISTER; NewSIPSender(stack) in production.
	Sender Sender
	// Clock schedules refreshes and retries. Default: the system clock.
	Clock trunks.Clock
	// Rand returns a uniform value in [0, 1) for start spread and back-off
	// jitter. Default math/rand/v2.Float64.
	Rand func() float64
	// StartSpread: a loop's first REGISTER is sent after a random delay in
	// [0, StartSpread). Default DefaultStartSpread.
	StartSpread time.Duration
	// BackoffBase and BackoffMax bound the exponential back-off. Defaults
	// DefaultBackoffBase and DefaultBackoffMax.
	BackoffBase, BackoffMax time.Duration
	// AuthRetry is the wait after an auth failure. Default DefaultAuthRetry.
	AuthRetry time.Duration
	// ResyncInterval: the registry is re-read this often even without a
	// Kick. Default DefaultResyncInterval.
	ResyncInterval time.Duration
	// UnregisterTimeout bounds the Expires: 0 REGISTER sent when a loop
	// stops. Default DefaultUnregisterTimeout.
	UnregisterTimeout time.Duration
	// OnFailure is called after every failed REGISTER
	// (sip_register_failures_total{consumer,reason}). It must not block.
	OnFailure func(key core.TrunkKey, reason FailureReason)
	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Manager runs the REGISTER loops. Create it with New, run it with Run, and
// point the registry's OnPut and OnDelete hooks at Kick.
type Manager struct {
	cfg  Config
	log  *slog.Logger
	kick chan struct{}

	wg    sync.WaitGroup // every loop goroutine, stopping ones included
	mu    sync.Mutex
	loops map[core.TrunkKey]*loop
}

// New checks cfg and applies its defaults.
func New(cfg Config) (*Manager, error) {
	if cfg.Registry == nil || cfg.Sender == nil {
		return nil, errors.New("register: Registry and Sender are required")
	}
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	if cfg.Rand == nil {
		cfg.Rand = rand.Float64
	}
	if cfg.StartSpread < 0 {
		cfg.StartSpread = 0
	} else if cfg.StartSpread == 0 {
		cfg.StartSpread = DefaultStartSpread
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = DefaultBackoffBase
	}
	if cfg.BackoffMax <= 0 {
		cfg.BackoffMax = DefaultBackoffMax
	}
	if cfg.AuthRetry <= 0 {
		cfg.AuthRetry = DefaultAuthRetry
	}
	if cfg.ResyncInterval <= 0 {
		cfg.ResyncInterval = DefaultResyncInterval
	}
	if cfg.UnregisterTimeout <= 0 {
		cfg.UnregisterTimeout = DefaultUnregisterTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Manager{
		cfg:   cfg,
		log:   cfg.Logger.With("component", "register"),
		kick:  make(chan struct{}, 1),
		loops: make(map[core.TrunkKey]*loop),
	}, nil
}

// Kick asks Run to re-read the registry soon. It never blocks, so it can be
// the registry's OnPut and OnDelete hook.
func (m *Manager) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Run starts and stops loops as the registry changes until ctx ends. Then
// it stops every loop, each sending its best-effort Expires: 0, and returns
// once they are done. Stop it before closing the SIP stack.
func (m *Manager) Run(ctx context.Context) {
	for {
		m.reconcile(ctx)
		select {
		case <-ctx.Done():
			m.stopAll()
			return
		case <-m.kick:
		case <-m.cfg.Clock.After(m.cfg.ResyncInterval):
		}
	}
}

// Running returns the keys of the trunks with a running loop (for tests and
// debugging).
func (m *Manager) Running() []core.TrunkKey {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]core.TrunkKey, 0, len(m.loops))
	for k := range m.loops {
		out = append(out, k)
	}
	return out
}

// reconcile makes the running loops match the registry: one loop per trunk
// generation with register.enabled.
func (m *Manager) reconcile(ctx context.Context) {
	want := make(map[core.TrunkKey]trunks.Target)
	for _, tr := range m.cfg.Registry.All() {
		if !tr.Register.Enabled {
			continue
		}
		if tg, ok := m.cfg.Registry.Target(tr.Key()); ok && tg.Register.Enabled {
			want[tg.Key] = tg
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stopped := make(map[core.TrunkKey]*loop)
	for key, l := range m.loops {
		if tg, ok := want[key]; !ok || tg.Generation != l.binding.Target.Generation {
			l.stop()
			stopped[key] = l
			delete(m.loops, key)
		}
	}
	for key, tg := range want {
		if _, ok := m.loops[key]; ok {
			continue
		}
		var prev <-chan struct{}
		if old := stopped[key]; old != nil {
			prev = old.done
		}
		lctx, cancel := context.WithCancel(ctx)
		l := newLoop(m, tg, cancel)
		m.loops[key] = l
		m.wg.Add(1)
		startDelay := time.Duration(m.cfg.Rand() * float64(m.cfg.StartSpread))
		core.Go(m.log, core.ComponentRegister, "panic in a REGISTER loop", func() { // audit DOS-7
			l.run(lctx, prev, startDelay)
		}, func() { close(l.done); m.wg.Done() })
	}
}

func (m *Manager) stopAll() {
	m.mu.Lock()
	for key, l := range m.loops {
		l.stop()
		delete(m.loops, key)
	}
	m.mu.Unlock()
	m.wg.Wait()
}
