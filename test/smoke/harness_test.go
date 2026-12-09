//go:build smoke

package smoke

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

const (
	agencyID     = "agency"
	voiceID      = "voice-core"
	adminTok     = "gat_smoke_admin_token_0123456789abcdefghijklmn"
	smokeVersion = "smoke-test"
	fromNum      = "+918045671234"
	// trunkIP is where simulated trunks listen: a loopback address that is not one of the
	// edge's own addresses (127.0.0.1 is, and no guard ever accepts the edge's own).
	trunkIP = "127.0.0.2"
)

var (
	binDir  string
	binOnce sync.Once
	binPath string
	binErr  error
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gossip-smoke-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// buildOnce builds pkg (an import path) into the shared temporary directory once.
func buildOnce(t testing.TB, once *sync.Once, path *string, errp *error, pkg, name string) string {
	t.Helper()
	once.Do(func() {
		out := filepath.Join(binDir, name)
		args := []string{"build", "-trimpath", "-ldflags", "-X main.version=" + smokeVersion, "-o", out}
		cgo := "CGO_ENABLED=0"
		if os.Getenv("GOSSIP_SMOKE_RACE") != "" {
			// A race-enabled binary: data races make it exit 66 and print the report.
			args, cgo = append(args, "-race"), "CGO_ENABLED=1"
		}
		cmd := exec.Command("go", append(args, pkg)...)
		cmd.Env = append(os.Environ(), cgo)
		if b, err := cmd.CombinedOutput(); err != nil {
			*errp = fmt.Errorf("go build %s: %w\n%s", pkg, err, b)
			return
		}
		*path = out
	})
	if *errp != nil {
		t.Fatal(*errp)
	}
	return *path
}

// gossipBinary builds ./cmd/gossip once per test run and returns its path.
func gossipBinary(t testing.TB) string {
	return buildOnce(t, &binOnce, &binPath, &binErr, "github.com/sapieonic/gossip/cmd/gossip", "gossip")
}

// ---------------------------------------------------------------------------------------
// Ports

// rtpSlot hands out distinct RTP ranges in 18000-19999, which neither test/e2e
// (20000-31999) nor test/load (16000-17999) use, and which is below the ephemeral range.
var rtpSlot atomic.Int32

func nextRTPRange() string {
	n := int(rtpSlot.Add(1)-1) % 50
	lo := 18000 + n*40
	return fmt.Sprintf("%d-%d", lo, lo+39)
}

// freeTCPPort returns a loopback TCP port that was free a moment ago.
func freeTCPPort(t testing.TB) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

// freeSIPPort returns a loopback port free for both UDP and TCP a moment ago.
func freeSIPPort(t testing.TB) int {
	t.Helper()
	for range 50 {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := pc.LocalAddr().(*net.UDPAddr).Port
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		_ = pc.Close()
		if err != nil {
			continue
		}
		_ = ln.Close()
		return port
	}
	t.Fatal("no port free for both UDP and TCP")
	return 0
}

// ---------------------------------------------------------------------------------------
// Configuration

// edgeEnv is the environment of one edge process and what the test needs to reach it.
type edgeEnv struct {
	vars          map[string]string
	control, ops  string // base URLs
	sipAddr       string // ip:port, UDP and TCP
	spool, clips  string
	agency, voice *fakeconsumer.Consumer
}

func newConsumer(t testing.TB, id string) *fakeconsumer.Consumer {
	return fakeconsumer.New(t, fakeconsumer.Options{
		ConsumerID: id,
		Token:      "gtk_smoke_" + id + "_token_0123456789abcdefghijklmnop",
		Secrets:    []string{"gsk_smoke_" + id + "_secret_0123456789abcdefghijklmnop"},
	})
}

// consumerVarPrefix is GOSSIP_CONSUMER_<ID>_.
func consumerVarPrefix(id string) string {
	return "GOSSIP_CONSUMER_" + strings.ToUpper(strings.ReplaceAll(id, "-", "_")) + "_"
}

// newEnv is a complete development configuration on loopback with two fake consumers,
// modelled on deploy/gossip.env.example: fresh ports, spool and clips directories.
func newEnv(t testing.TB) *edgeEnv {
	t.Helper()
	e := &edgeEnv{
		spool:  t.TempDir(),
		clips:  t.TempDir(),
		agency: newConsumer(t, agencyID),
		voice:  newConsumer(t, voiceID),
	}
	sipPort := freeSIPPort(t)
	// The kernel may hand a port it just gave out (and we closed) out again: keep them apart.
	ctlPort := freeTCPPort(t)
	for ctlPort == sipPort {
		ctlPort = freeTCPPort(t)
	}
	opsPort := freeTCPPort(t)
	for opsPort == ctlPort || opsPort == sipPort {
		opsPort = freeTCPPort(t)
	}
	e.control = fmt.Sprintf("http://127.0.0.1:%d", ctlPort)
	e.ops = fmt.Sprintf("http://127.0.0.1:%d", opsPort)
	e.sipAddr = fmt.Sprintf("127.0.0.1:%d", sipPort)
	e.vars = map[string]string{
		"GOSSIP_EXTERNAL_IP":                   "127.0.0.1",
		"GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP":     "true",
		"GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS":     "true",
		"GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS": "true",
		"GOSSIP_ALLOW_INSECURE_URLS":           "true",
		"GOSSIP_BIND_IP":                       "127.0.0.1",
		"GOSSIP_SIP_UDP_PORT":                  fmt.Sprint(sipPort),
		"GOSSIP_SIP_TCP_PORT":                  fmt.Sprint(sipPort),
		"GOSSIP_RTP_PORTS":                     nextRTPRange(),
		"GOSSIP_CONTROL_ADDR":                  fmt.Sprintf("127.0.0.1:%d", ctlPort),
		"GOSSIP_OPS_ADDR":                      fmt.Sprintf("127.0.0.1:%d", opsPort),
		"GOSSIP_ADMIN_TOKEN":                   adminTok,
		"GOSSIP_LOG_LEVEL":                     "info",
		"GOSSIP_GLOBAL_CHANNELS":               "10",
		"GOSSIP_DIAL_RESPONSE_TIMEOUT":         "4s",
		"GOSSIP_OFFER_BUDGET":                  "4s",
		"GOSSIP_DRAIN_DEADLINE":                "5s",
		"GOSSIP_SHUTDOWN_CALLBACK_FLUSH":       "10s",
		"GOSSIP_NO_RTP_TIMEOUT":                "10s",
		"GOSSIP_STREAM_RECONNECT_WINDOW":       "2s",
		"GOSSIP_SPOOL_DIR":                     e.spool,
		"GOSSIP_CLIPS_DIR":                     e.clips,
		"GOSSIP_RECORDING_PRESIGN_TTL":         "5m",
		"GOSSIP_RECORDING_MAX_SPOOL_AGE":       "1h",
		"GOSSIP_CONSUMERS":                     agencyID + "," + voiceID,
	}
	for _, fc := range []*fakeconsumer.Consumer{e.agency, e.voice} {
		p := consumerVarPrefix(fc.ID())
		e.vars[p+"TOKENS"] = fc.Token()
		e.vars[p+"CALLBACK_SECRETS"] = strings.Join(fc.Secrets(), ",")
		e.vars[p+"CALLBACK_URL"] = fc.CallbackURL()
		e.vars[p+"INBOUND_OFFER_URL"] = fc.OfferURL()
		e.vars[p+"ALLOWED_URL_PREFIXES"] = strings.Join(fc.URLPrefix(), ",")
		e.vars[p+"RESERVED_CHANNELS"] = "1"
		e.vars[p+"MAX_CHANNELS"] = "5"
		e.vars[p+"CPS"] = "20"
		e.vars[p+"RECORDING_BUCKET"] = fc.ID() + "-recordings"
		e.vars[p+"RECORDING_PREFIX"] = "gossip/"
		e.vars[p+"RECORDING_REGION"] = "ap-south-1"
	}
	return e
}

// secrets are every secret value in the configuration; none may ever be printed.
func (e *edgeEnv) secrets() []string {
	out := []string{e.vars["GOSSIP_ADMIN_TOKEN"]}
	for k, v := range e.vars {
		if strings.HasSuffix(k, "_TOKENS") || strings.HasSuffix(k, "_CALLBACK_SECRETS") {
			out = append(out, strings.Split(v, ",")...)
		}
	}
	return out
}

func (e *edgeEnv) agencyCtl() *fakeconsumer.Control { return e.agency.Control(e.control) }
func (e *edgeEnv) voiceCtl() *fakeconsumer.Control  { return e.voice.Control(e.control) }
func (e *edgeEnv) adminCtl() *fakeconsumer.Control {
	return e.agency.ControlWithToken(e.control, adminTok)
}

// processEnv is the process environment: the GOSSIP_ variables plus a PATH, and an AWS
// setup without credentials or instance metadata, so recording uploads fail at once and
// recordings stay in the spool (there is no S3 here).
func processEnv(t testing.TB, vars map[string]string) []string {
	home := t.TempDir()
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"AWS_EC2_METADATA_DISABLED=true",
		"AWS_CONFIG_FILE=" + filepath.Join(home, "no-aws-config"),
		"AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(home, "no-aws-credentials"),
	}
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		env = append(env, k+"="+vars[k])
	}
	return env
}

// ---------------------------------------------------------------------------------------
// Processes

// lockedBuffer is an io.Writer safe for concurrent use.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// proc is one running binary.
type proc struct {
	t      testing.TB
	name   string
	cmd    *exec.Cmd
	stdout *lockedBuffer
	stderr *lockedBuffer
	done   chan struct{}
	state  *os.ProcessState
	endAt  time.Time
}

// startBinary starts bin with env and kills it at cleanup if it is still running.
func startBinary(t testing.TB, name, bin string, env []string, args ...string) *proc {
	t.Helper()
	p := &proc{t: t, name: name, stdout: &lockedBuffer{}, stderr: &lockedBuffer{}, done: make(chan struct{})}
	p.cmd = exec.Command(bin, args...)
	p.cmd.Env = env
	var out, errw io.Writer = p.stdout, p.stderr
	if os.Getenv("GOSSIP_SMOKE_LOG") != "" {
		out = io.MultiWriter(out, prefixWriter{t, name + " stdout"})
		errw = io.MultiWriter(errw, prefixWriter{t, name + " stderr"})
	}
	p.cmd.Stdout, p.cmd.Stderr = out, errw
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	go func() {
		_ = p.cmd.Wait()
		p.state = p.cmd.ProcessState
		p.endAt = time.Now()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = p.cmd.Process.Kill()
			<-p.done
		}
		if t.Failed() {
			t.Logf("%s stdout:\n%s\n%s stderr:\n%s", name, tail(p.stdout.String(), 60), name, p.stderr.String())
		}
	})
	return p
}

type prefixWriter struct {
	t      testing.TB
	prefix string
}

func (w prefixWriter) Write(b []byte) (int, error) {
	w.t.Logf("[%s] %s", w.prefix, strings.TrimRight(string(b), "\n"))
	return len(b), nil
}

func tail(s string, lines int) string {
	parts := strings.Split(s, "\n")
	if len(parts) > lines {
		parts = parts[len(parts)-lines:]
	}
	return strings.Join(parts, "\n")
}

// startEdge starts the gossip binary with e's configuration and waits for its "ready" log
// line, which it returns.
func startEdge(t testing.TB, e *edgeEnv) (*proc, logLine) {
	t.Helper()
	p := startBinary(t, "gossip", gossipBinary(t), processEnv(t, e.vars))
	ready := p.waitLog(30*time.Second, "ready", func(l logLine) bool { return l.Msg() == "ready" })
	return p, ready
}

// exited reports whether the process has ended.
func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// wait waits up to d for the process to end and returns its exit code (-1 when it was
// killed by a signal). It fails the test when the process is still running.
func (p *proc) wait(d time.Duration) int {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(d):
		p.t.Fatalf("%s still running after %v", p.name, d)
	}
	return p.state.ExitCode()
}

func (p *proc) signal(sig os.Signal) {
	p.t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		p.t.Fatalf("signal %v: %v", sig, err)
	}
}

// logLine is one JSON log line.
type logLine map[string]any

func (l logLine) Msg() string   { s, _ := l["msg"].(string); return s }
func (l logLine) Level() string { s, _ := l["level"].(string); return s }
func (l logLine) Str(k string) string {
	s, _ := l[k].(string)
	return s
}

// logs parses stdout as JSON lines; a line that is not a JSON object fails the test.
func (p *proc) logs() []logLine {
	p.t.Helper()
	var out []logLine
	sc := bufio.NewScanner(strings.NewReader(p.stdout.String()))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var l logLine
		if err := json.Unmarshal(line, &l); err != nil {
			p.t.Errorf("%s: stdout line is not a JSON object: %q", p.name, line)
			continue
		}
		out = append(out, l)
	}
	return out
}

// findLog returns the first log line matching pred.
func (p *proc) findLog(pred func(logLine) bool) (logLine, bool) {
	for _, l := range p.logs() {
		if pred(l) {
			return l, true
		}
	}
	return nil, false
}

// waitLog polls for a log line matching pred; it fails the test if the process exits or d
// passes first.
func (p *proc) waitLog(d time.Duration, what string, pred func(logLine) bool) logLine {
	p.t.Helper()
	deadline := time.Now().Add(d)
	for {
		if l, ok := p.findLog(pred); ok {
			return l
		}
		if p.exited() {
			p.t.Fatalf("%s exited (%v) before logging %s\nstdout:\n%s\nstderr:\n%s", p.name, p.state,
				what, tail(p.stdout.String(), 40), p.stderr.String())
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s: no %s log within %v", p.name, what, d)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// checkNoSecrets fails the test when any secret value appears in the process output.
func (p *proc) checkNoSecrets(secrets []string) {
	p.t.Helper()
	all := p.stdout.String() + p.stderr.String()
	for _, s := range secrets {
		if s != "" && strings.Contains(all, s) {
			p.t.Errorf("%s output contains the secret %.8s…", p.name, s)
		}
	}
}

// ---------------------------------------------------------------------------------------
// HTTP and helpers

var httpClient = &http.Client{Timeout: 10 * time.Second}

// get does a GET with an optional bearer token and returns status, headers and body.
func get(t testing.TB, url, token string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, res.Header, b
}

// health reads GET /v1/health with token ("" for the public view).
func health(t testing.TB, e *edgeEnv, token string) (int, http.Header, api.Health) {
	t.Helper()
	code, hdr, body := get(t, e.control+"/v1/health", token)
	var h api.Health
	if code == http.StatusOK {
		if err := json.Unmarshal(body, &h); err != nil {
			t.Fatalf("health body %s: %v", body, err)
		}
	}
	return code, hdr, h
}

// metricValue returns the value of the first series of name whose labels contain every
// fragment, or -1.
func metricValue(text, name string, labels ...string) float64 {
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+" ") {
			continue
		}
		ok := true
		for _, l := range labels {
			ok = ok && strings.Contains(line, l)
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

func metrics(t testing.TB, e *edgeEnv) string {
	t.Helper()
	code, _, b := get(t, e.ops+"/metrics", "")
	if code != http.StatusOK {
		t.Fatalf("GET /metrics: %d", code)
	}
	return string(b)
}

func ctxT(t testing.TB, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// eventually polls cond every 25 ms for up to d.
func eventually(t testing.TB, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func ptr[T any](v T) *T { return &v }

// newTrunk starts a simulated trunk on trunkIP (closed at cleanup).
func newTrunk(t testing.TB) *simtrunk.Trunk {
	t.Helper()
	tr, err := simtrunk.New(simtrunk.Options{IP: trunkIP})
	if err != nil {
		t.Fatalf("simtrunk: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

// trunkSpec is a PUT body for tr over UDP, IP-authenticated, numbers in +E.164.
func trunkSpec(tr *simtrunk.Trunk, probes bool) api.TrunkPutRequest {
	port := int(tr.UDPAddr().Port())
	spec := api.TrunkPutRequest{
		Host: tr.IP().String(), Port: &port, Transport: "udp",
		Auth:           api.TrunkAuthInput{Mode: "ip"},
		NumberFormat:   "e164_plus",
		CallerIdHeader: "from",
		MaxChannels:    5, Cps: 20,
		Options: &api.TrunkOptions{Enabled: ptr(probes)},
	}
	if probes {
		spec.Options.IntervalS = ptr(10)
	}
	return spec
}

// putTrunk PUTs a trunk and requires 200 or 201.
func putTrunk(t testing.TB, ctl *fakeconsumer.Control, id string, spec api.TrunkPutRequest) {
	t.Helper()
	res, err := ctl.PutTrunk(context.Background(), id, spec)
	if err != nil {
		t.Fatalf("PUT trunk %s: %v", id, err)
	}
	if res.StatusCode() != http.StatusCreated && res.StatusCode() != http.StatusOK {
		t.Fatalf("PUT trunk %s: %d %s", id, res.StatusCode(), res.Body)
	}
}

// answered answers after a short ring and sends BYE after bye (0: never).
func answered(bye time.Duration) simtrunk.Script {
	s := simtrunk.Answer(50 * time.Millisecond)
	s.Final.After = 50 * time.Millisecond
	s.ByeAfter = bye
	return s
}

// mustDial dials and requires 201.
func mustDial(t testing.TB, ctl *fakeconsumer.Control, req api.CallCreateRequest) api.Call {
	t.Helper()
	res, err := ctl.Dial(ctxT(t, 20*time.Second), req, "")
	if err != nil {
		t.Fatalf("dial %s: %v", req.To, err)
	}
	if res.JSON201 == nil {
		t.Fatalf("dial %s: %d %s", req.To, res.StatusCode(), res.Body)
	}
	return *res.JSON201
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

// waitTrunkCall waits until the trunk has a call to number.
func waitTrunkCall(t testing.TB, tr *simtrunk.Trunk, number string) *simtrunk.Call {
	t.Helper()
	c, err := tr.WaitCall(ctxT(t, 10*time.Second), func(c *simtrunk.Call) bool { return c.State().To == number })
	if err != nil {
		t.Fatalf("trunk never saw a call to %s: %v", number, err)
	}
	return c
}

// spoolFiles lists the spool directory's file names for a call.
func spoolFiles(t testing.TB, dir, callID string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), callID) {
			out = append(out, e.Name())
		}
	}
	return out
}

// sigterm is SIGTERM as an os.Signal.
var sigterm os.Signal = syscall.SIGTERM
