//go:build chaos || soak || otelbench

package e2e

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/app"
	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/test/fakeconsumer"
)

func init() { childMain = runChildEdge }

// childSpec configures an edge run in a child process (the test binary re-executed with
// GOSSIP_E2E_CHILD set to the JSON of this struct), so that the test can SIGKILL it. By
// default the child runs with cmd/gossip's defaults where they matter across a crash: the
// dialog journal on (config.Load's GOSSIP_DIALOG_JOURNAL default) and no durable callback
// outbox (callbacks.NopStore ships).
type childSpec struct {
	SIPPort        int
	RTPMin, RTPMax int
	SpoolDir       string
	// DurableOutbox injects a file-backed callbacks.Store in OutboxDir, shared by the
	// runs, which cmd/gossip does not have: only for a test about that store (ADR 0028).
	DurableOutbox      bool
	OutboxDir          string
	NoDialogJournal    bool   // GOSSIP_DIALOG_JOURNAL=false
	StoreDir           string // file-backed recording.ObjectStore; a file FAIL in it fails every Put
	ConsumerID, Token  string
	Secret             string
	CallbackURL, Offer string
	Prefixes           []string
	// GoMaxProcs and NoFile, when set, apply runtime.GOMAXPROCS and RLIMIT_NOFILE.
	GoMaxProcs int
	NoFile     uint64
	// Channels is the global channel ceiling (0: 50; the consumer gets 80 % of it).
	Channels int
	// Stats serves childStats as JSON on a loopback port named in the READY line.
	Stats bool
	// JSONLogs logs as cmd/gossip does (JSON lines at info, here to io.Discard), plus OTLP
	// when OTelEndpoint is set (the benchmark, ADR 0032 §8).
	JSONLogs bool
	// OTelEndpoint, when set, exports every signal there with cmd/gossip's defaults.
	OTelEndpoint string
}

// childStats is the edge process's resource sample (soak test).
type childStats struct {
	Goroutines int
	HeapAlloc  uint64 // after a GC
	HeapSys    uint64
	FDs        int
	RTPFree    int
	RTPSize    int
	Active     int
	// CPU is the process's user and system CPU time so far (getrusage).
	CPU time.Duration
	// Allocs and AllocBytes are the cumulative heap allocations (runtime/metrics).
	Allocs, AllocBytes uint64
	// OTelQueued and OTelDropped are the OTLP items waiting and lost so far (all signals).
	OTelQueued  int
	OTelDropped uint64
}

// childReady is the line the child prints on stdout once serving.
type childReady struct {
	Control, Ops, Boot, Stats string
}

func runChildEdge() int {
	var spec childSpec
	if err := json.Unmarshal([]byte(os.Getenv(childEnv)), &spec); err != nil {
		fmt.Fprintln(os.Stderr, "child spec:", err)
		return 2
	}
	sip.SetLibraryLogger(testLogger())
	if spec.GoMaxProcs > 0 {
		runtime.GOMAXPROCS(spec.GoMaxProcs)
	}
	if spec.NoFile > 0 {
		var lim syscall.Rlimit
		_ = syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim)
		lim.Cur = spec.NoFile
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
			fmt.Fprintln(os.Stderr, "setrlimit:", err)
			return 2
		}
	}
	channels := spec.Channels
	if channels == 0 {
		channels = 50
	}
	cfg := config.Config{
		ExternalIP: loopback, BindIP: loopback,
		SIPPortUDP: spec.SIPPort, SIPPortTCP: spec.SIPPort,
		RTPPorts:     config.PortRange{Min: spec.RTPMin, Max: spec.RTPMax},
		ControlAddr:  netip.AddrPortFrom(loopback, 0),
		OpsAddr:      netip.AddrPortFrom(loopback, 0),
		HTTPMaxConns: 1024, HTTPMaxConnsPerIP: 256, // the configuration defaults
		AdminToken:            adminTok,
		GlobalChannels:        channels,
		DialResponseTimeout:   2 * time.Second,
		OfferBudget:           4 * time.Second,
		DrainDeadline:         5 * time.Second,
		NoRTPTimeout:          30 * time.Second,
		StreamReconnectWindow: 1500 * time.Millisecond,
		SpoolDir:              spec.SpoolDir,
		DialogJournal:         !spec.NoDialogJournal,
		RecordingPresignTTL:   5 * time.Minute,
		RecordingMaxSpoolAge:  time.Hour,
		AllowInsecureURLs:     true,
		Consumers: map[core.ConsumerID]config.Consumer{
			core.ConsumerID(spec.ConsumerID): {
				ID: core.ConsumerID(spec.ConsumerID), Tokens: []core.Secret{core.Secret(spec.Token)},
				CallbackSecrets: []core.Secret{core.Secret(spec.Secret)},
				CallbackURL:     spec.CallbackURL, InboundOfferURL: spec.Offer,
				AllowedURLPrefixes: spec.Prefixes, ReservedChannels: 1, MaxChannels: channels * 4 / 5, CPS: 200,
				RecordingBucket: spec.ConsumerID + "-recordings", RecordingPrefix: "gossip/", RecordingRegion: "ap-south-1",
			},
		},
	}
	var outbox callbacks.Store // nil: NopStore, as in cmd/gossip
	if spec.DurableOutbox {
		outbox = &dirOutbox{dir: spec.OutboxDir}
	}
	bootID := app.NewBootID()
	log := childLogger()
	var otl *telemetry.OTel
	if spec.OTelEndpoint != "" {
		cfg.OTel = config.OTel{
			Enabled: true, Endpoint: spec.OTelEndpoint, ServiceName: "gossip-bench",
			Sampler: "parentbased_traceidratio", SamplerArg: 1,
			Traces: true, Metrics: true, Logs: true,
		}
		var err error
		if otl, err = telemetry.NewOTel(context.Background(), app.OTelOptions(cfg, "chaos-child", bootID)); err != nil {
			fmt.Fprintln(os.Stderr, "NewOTel:", err)
			return 2
		}
		telemetry.InstallErrorHandler(otl)
	}
	if spec.JSONLogs {
		log = telemetry.NewLogger(telemetry.LogOptions{Stdout: io.Discard, Level: slog.LevelInfo, OTel: otl})
		otl.SetWarnLogger(log, io.Discard)
	}
	a, err := app.New(cfg, app.Options{
		OTel:                 otl,
		BootID:               bootID,
		Logger:               log,
		Version:              "chaos-child",
		ObjectStore:          &dirStore{dir: spec.StoreDir},
		CallbackStore:        outbox,
		CallbackRetry:        callbacks.RetryPolicy{Initial: 100 * time.Millisecond, Max: 500 * time.Millisecond, MaxElapsed: 5 * time.Minute},
		UploadInitialBackoff: 100 * time.Millisecond,
		UploadMaxBackoff:     300 * time.Millisecond,
		RegisterStartSpread:  -1,
		AllowLoopbackMedia:   true,
		AllowLoopbackEgress:  true,
		SourceLimits:         netguard.Limits{Rate: 1e6, Burst: 1e6},
		TrunkGuard:           trunks.PublicGuard{}.AllowLoopbackForTests(),
		Dialog:               dialog.Config{MinSE: 1},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "app.New:", err)
		return 2
	}
	if err := a.Start(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "app.Start:", err)
		return 2
	}
	ready := childReady{Control: a.ControlURL(), Ops: a.OpsURL(), Boot: a.BootID()}
	if spec.Stats {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fmt.Fprintln(os.Stderr, "stats listener:", err)
			return 2
		}
		ready.Stats = "http://" + ln.Addr().String()
		go func() {
			_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { //nolint:gosec // test-only loopback endpoint
				if r.URL.Query().Has("stacks") {
					buf := make([]byte, 8<<20)
					_, _ = w.Write(buf[:runtime.Stack(buf, true)])
					return
				}
				// ?quick: live calls and CPU only, without the GC and the stop-the-world.
				if r.URL.Query().Has("quick") {
					_ = json.NewEncoder(w).Encode(childStats{Active: a.Calls().Active(), CPU: processCPU()})
					return
				}
				runtime.GC()
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				free, size := a.RTPPorts()
				fds := -1
				if ents, err := os.ReadDir("/proc/self/fd"); err == nil {
					fds = len(ents)
				}
				queued, dropped := 0, uint64(0)
				for _, st := range otl.Stats() {
					queued += max(st.Queued, 0)
					for _, n := range st.Dropped {
						dropped += n
					}
				}
				allocs := []metrics.Sample{{Name: "/gc/heap/allocs:objects"}, {Name: "/gc/heap/allocs:bytes"}}
				metrics.Read(allocs)
				_ = json.NewEncoder(w).Encode(childStats{
					Goroutines: runtime.NumGoroutine(), HeapAlloc: ms.HeapAlloc, HeapSys: ms.HeapSys,
					FDs: fds, RTPFree: free, RTPSize: size, Active: a.Calls().Active(),
					CPU: processCPU(), Allocs: allocs[0].Value.Uint64(), AllocBytes: allocs[1].Value.Uint64(),
					OTelQueued: queued, OTelDropped: dropped,
				})
			}))
		}()
	}
	line, _ := json.Marshal(ready)
	fmt.Println("READY " + string(line))
	select {} // until killed
}

// processCPU is the user plus system CPU time of this process.
func processCPU() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return -1
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func childLogger() *slog.Logger {
	if os.Getenv("GOSSIP_E2E_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	return slog.New(slog.DiscardHandler)
}

// dirStore is a file-backed recording.ObjectStore that survives the process: objects are
// written to dir/<bucket>/<key>. While dir/FAIL exists every Put fails.
type dirStore struct{ dir string }

func (s *dirStore) Put(ctx context.Context, obj recording.Object, body io.ReadSeeker) error {
	if _, err := os.Stat(filepath.Join(s.dir, "FAIL")); err == nil {
		return errors.New("dirstore: injected failure")
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return err
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(b); obj.SHA256 != "" && hex.EncodeToString(sum[:]) != obj.SHA256 {
		return recording.ErrChecksumMismatch
	}
	if int64(len(b)) != obj.Size {
		return fmt.Errorf("dirstore: size %d, declared %d", len(b), obj.Size)
	}
	p := filepath.Join(s.dir, obj.Bucket, filepath.FromSlash(obj.Key))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o600)
}

func (s *dirStore) Presign(_ context.Context, loc recording.Location, _ time.Duration) (string, error) {
	return "file://" + filepath.Join(s.dir, loc.Bucket, loc.Key), nil
}

// dirOutbox is a file-backed callbacks.Store (one JSON file per event), the drop-in
// durable outbox ADR 0028 anticipates, so pending callbacks survive SIGKILL.
type dirOutbox struct {
	dir string
	mu  sync.Mutex
}

func (o *dirOutbox) path(id string) string { return filepath.Join(o.dir, id+".json") }

func (o *dirOutbox) Save(_ context.Context, p callbacks.Pending) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	tmp := o.path(p.EventID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, o.path(p.EventID))
}

func (o *dirOutbox) Delete(_ context.Context, id string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := os.Remove(o.path(id)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (o *dirOutbox) Load(context.Context) ([]callbacks.Pending, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ents, err := os.ReadDir(o.dir)
	if err != nil {
		return nil, err
	}
	var out []callbacks.Pending
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(o.dir, e.Name()))
		if err != nil {
			return nil, err
		}
		var p callbacks.Pending
		if err := json.Unmarshal(b, &p); err != nil {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// newChildSpec prepares the directories, ports and consumer of a child edge. The
// consumer does not fail the test on violations by itself (a crash produces some).
func newChildSpec(t *testing.T) (childSpec, *fakeconsumer.Consumer) {
	t.Helper()
	root := t.TempDir()
	spec := childSpec{SIPPort: freePort(t), SpoolDir: filepath.Join(root, "spool"), OutboxDir: filepath.Join(root, "outbox"),
		StoreDir: filepath.Join(root, "s3")}
	for _, d := range []string{spec.SpoolDir, spec.OutboxDir, spec.StoreDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	r := nextRTPRange()
	spec.RTPMin, spec.RTPMax = r.Min, r.Max
	agency := fakeconsumer.New(t, fakeconsumer.Options{
		ConsumerID: agencyID, Token: "gtk_e2e_agency_token_0123456789abcdefghijklmnop",
		Secrets: []string{"gsk_e2e_agency_secret_0123456789abcdefghijklmnop"}, NoAutoFail: true,
	})
	spec.ConsumerID, spec.Token, spec.Secret = agencyID, agency.Token(), agency.Secrets()[0]
	spec.CallbackURL, spec.Offer, spec.Prefixes = agency.CallbackURL(), agency.OfferURL(), agency.URLPrefix()
	return spec, agency
}

// childEdge is a running child process.
type childEdge struct {
	cmd   *exec.Cmd
	ready childReady
	done  chan struct{}
}

func startChild(t *testing.T, spec childSpec) *childEdge {
	t.Helper()
	b, _ := json.Marshal(spec)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), childEnv+"="+string(b))
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &childEdge{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(c.done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-c.done
	})
	lines := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if l, ok := strings.CutPrefix(sc.Text(), "READY "); ok {
				lines <- l
			}
		}
	}()
	select {
	case l := <-lines:
		if err := json.Unmarshal([]byte(l), &c.ready); err != nil {
			t.Fatal(err)
		}
	case <-c.done:
		t.Fatal("child edge exited before it was ready")
	case <-time.After(30 * time.Second):
		t.Fatal("child edge not ready in 30 s")
	}
	return c
}

func freePort(t *testing.T) int {
	t.Helper()
	for range 50 {
		u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		port := u.LocalAddr().(*net.UDPAddr).Port
		l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		_ = u.Close()
		if err == nil {
			_ = l.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

// endings counts the call-ending callbacks of a call (hangup or inbound-status). Retries of
// one event_id are recorded once by the fake consumer, so more than one is a contract
// violation (two different endings).
func endings(fc *fakeconsumer.Consumer, callID string) int { //nolint:unused // the chaos and soak builds use it, the otelbench build does not
	n := 0
	for _, ev := range fc.Events(callID) {
		if ev.Event == "hangup" || ev.Event == "inbound-status" {
			n++
		}
	}
	return n
}
