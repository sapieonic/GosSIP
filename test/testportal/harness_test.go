//go:build testportal

package testportal

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/simtrunk/plan"
)

const (
	// trunkIP is where the simulated trunk listens: a loopback address that is not the
	// edge's own (127.0.0.1), as in test/smoke.
	trunkIP    = "127.0.0.2"
	consumerID = "testportal"
	portalUser = "tester"
	version    = "testportal-e2e"
)

var (
	binDir  string
	binOnce sync.Once
	binErr  error
)

// shared is the stack every Go end-to-end test uses (TestBrowser starts its own).
var shared struct {
	once sync.Once
	st   *stack
	err  error
}

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gossip-testportal-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binDir = dir
	code := m.Run()
	if shared.st != nil {
		if code != 0 {
			fmt.Fprintln(os.Stderr, shared.st.logTails(80))
		}
		shared.st.close()
		if r := shared.st.raceReports(); r != "" {
			fmt.Fprintln(os.Stderr, "a process of the shared stack reported a data race:\n"+r)
			code = 1
		}
	}
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// buildBinaries builds the edge, the portal and the simulated trunk once per run.
//
// When this test binary is built with -race (go test -race), so are they: the race
// detector then checks the portal, the edge and the trunk as they run the end-to-end
// tests, not only the test code. A data race in a child process makes it exit 66 and
// print a WARNING: DATA RACE report; TestMain and TestBrowser fail the run when a stack's
// output holds one. -race needs cgo, so CGO_ENABLED=0 is only set without it.
func buildBinaries(t testing.TB) {
	t.Helper()
	binOnce.Do(func() {
		args := []string{"build", "-trimpath", "-ldflags", "-X main.version=" + version, "-o", binDir + string(filepath.Separator)}
		if raceEnabled {
			args = append(args, "-race")
		}
		args = append(args,
			"github.com/sapieonic/gossip/cmd/gossip",
			"github.com/sapieonic/gossip/cmd/gossip-testportal",
			"github.com/sapieonic/gossip/test/simtrunk/cmd/gossip-simtrunk")
		cmd := exec.Command("go", args...)
		if !raceEnabled {
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		}
		if b, err := cmd.CombinedOutput(); err != nil {
			binErr = fmt.Errorf("go build: %w\n%s", err, b)
		}
	})
	if binErr != nil {
		t.Fatal(binErr)
	}
}

func bin(name string) string { return filepath.Join(binDir, name) }

// goStack returns the shared stack, starting it on first use.
func goStack(t testing.TB) *stack {
	t.Helper()
	buildBinaries(t)
	shared.once.Do(func() { shared.st, shared.err = startStack("go") })
	if shared.err != nil {
		t.Fatal(shared.err)
	}
	return shared.st
}

// ---------------------------------------------------------------------------------------
// Ports

func freeTCPPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// freeSIPPort returns a loopback port free for both UDP and TCP a moment ago.
func freeSIPPort() (int, error) {
	for range 50 {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := pc.LocalAddr().(*net.UDPAddr).Port
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		_ = pc.Close()
		if err != nil {
			continue
		}
		_ = ln.Close()
		return port, nil
	}
	return 0, errors.New("no port free for both UDP and TCP")
}

// distinctPorts returns n distinct free TCP ports, none in avoid.
func distinctPorts(n int, avoid ...int) ([]int, error) {
	seen := map[int]bool{}
	for _, a := range avoid {
		seen[a] = true
	}
	var out []int
	for len(out) < n {
		p, err := freeTCPPort()
		if err != nil {
			return nil, err
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

var rtpMu sync.Mutex

// rtpRange picks a block of 60 UDP ports in 14000-15999 (below the ephemeral range and
// apart from the ranges test/smoke, test/load and test/e2e use) that are all free now.
func rtpRange() (string, error) {
	rtpMu.Lock()
	defer rtpMu.Unlock()
	const lo, size, blocks = 14000, 60, 33
	start, err := rand.Int(rand.Reader, big.NewInt(blocks))
	if err != nil {
		return "", err
	}
	for i := range blocks {
		base := lo + ((int(start.Int64())+i)%blocks)*size
		ok := true
		for p := base; p < base+size && ok; p++ {
			pc, err := net.ListenPacket("udp", fmt.Sprintf("127.0.0.1:%d", p))
			if err != nil {
				ok = false
				continue
			}
			_ = pc.Close()
		}
		if ok {
			return fmt.Sprintf("%d-%d", base, base+size-1), nil
		}
	}
	return "", errors.New("no free RTP port block in 14000-15999")
}

func randomSecret(prefix string) string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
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

// echoWriter copies process output to stderr, line prefixed (GOSSIP_TESTPORTAL_LOG=1).
type echoWriter struct{ prefix string }

func (w echoWriter) Write(b []byte) (int, error) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		fmt.Fprintf(os.Stderr, "[%s] %s\n", w.prefix, sc.Text())
	}
	return len(b), nil
}

// proc is one running binary; its stdout and stderr go to one buffer.
type proc struct {
	name string
	cmd  *exec.Cmd
	out  *lockedBuffer
	done chan struct{}
}

func startProc(name, path string, env []string, args ...string) (*proc, error) {
	p := &proc{name: name, out: &lockedBuffer{}, done: make(chan struct{})}
	p.cmd = exec.Command(path, args...)
	p.cmd.Env = env
	var w io.Writer = p.out
	if os.Getenv("GOSSIP_TESTPORTAL_LOG") != "" {
		w = io.MultiWriter(w, echoWriter{name})
	}
	p.cmd.Stdout, p.cmd.Stderr = w, w
	if err := p.cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	go func() {
		_ = p.cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop sends SIGTERM and waits up to d, then kills.
func (p *proc) stop(d time.Duration) {
	if p == nil || p.exited() {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(d):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func tail(s string, lines int) string {
	parts := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(parts) > lines {
		parts = parts[len(parts)-lines:]
	}
	return strings.Join(parts, "\n")
}

// waitHTTP polls url until it answers 200 or p exits.
func waitHTTP(p *proc, url string, d time.Duration) error {
	hc := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if p.exited() {
			return fmt.Errorf("%s exited during start-up:\n%s", p.name, tail(p.out.String(), 40))
		}
		resp, err := hc.Get(url)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("%s not ready at %s after %v:\n%s", p.name, url, d, tail(p.out.String(), 40))
}

// ---------------------------------------------------------------------------------------
// Stack

// stack is one edge, one simulated trunk and one portal, on loopback.
type stack struct {
	name string
	dir  string // logs, spool, portal data

	PortalURL, Password string
	HookURL             string // simulated trunk's hook, http://127.0.0.1:<port>
	TrunkPort           int    // simulated trunk's UDP SIP port on trunkIP
	EdgeControl         string // http://127.0.0.1:<port>
	EdgeOps             string
	EdgeToken           string
	CallbackSecret      string
	AdminToken          string
	DataDir             string

	edgeEnv []string

	mu                     sync.Mutex
	edge, portal, simtrunk *proc
	edgeLogs               []string // output of earlier edge processes (restarts)
}

func processEnv(home string, vars map[string]string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
	}
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	return env
}

// startStack starts simulated trunk, edge and portal with fresh ports and secrets.
func startStack(name string) (st *stack, err error) {
	dir, err := os.MkdirTemp("", "gossip-testportal-"+name+"-")
	if err != nil {
		return nil, err
	}
	st = &stack{name: name, dir: dir}
	defer func() {
		if err != nil {
			err = fmt.Errorf("stack %s: %w", name, err)
			st.close()
		}
	}()
	for _, d := range []string{"spool", "portal-data", "home"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return nil, err
		}
	}
	sipPort, err := freeSIPPort()
	if err != nil {
		return nil, err
	}
	ports, err := distinctPorts(3, sipPort)
	if err != nil {
		return nil, err
	}
	ctlPort, opsPort, portalPort := ports[0], ports[1], ports[2]
	rtp, err := rtpRange()
	if err != nil {
		return nil, err
	}
	sipAddr := fmt.Sprintf("127.0.0.1:%d", sipPort)
	st.PortalURL = fmt.Sprintf("http://127.0.0.1:%d", portalPort)
	st.EdgeControl = fmt.Sprintf("http://127.0.0.1:%d", ctlPort)
	st.EdgeOps = fmt.Sprintf("http://127.0.0.1:%d", opsPort)
	st.EdgeToken = randomSecret("gtk_tp_")
	st.CallbackSecret = randomSecret("gsk_tp_")
	st.AdminToken = randomSecret("gat_tp_")
	st.Password = randomSecret("pw_")
	st.DataDir = filepath.Join(dir, "portal-data")
	home := filepath.Join(dir, "home")

	// Simulated trunk: SIP on 127.0.0.2 (any free port), hook on any free loopback port.
	st.simtrunk, err = startProc(name+"/simtrunk", bin("gossip-simtrunk"), processEnv(home, nil),
		"-ip", trunkIP, "-port", "0", "-hook", "127.0.0.1:0", "-target", sipAddr)
	if err != nil {
		return nil, err
	}
	var addrs struct{ UDP, TCP, Hook string }
	deadline := time.Now().Add(10 * time.Second)
	for {
		line, _, _ := strings.Cut(st.simtrunk.out.String(), "\n")
		if strings.HasPrefix(line, "{\"udp\"") && json.Unmarshal([]byte(line), &addrs) == nil {
			break
		}
		if st.simtrunk.exited() || time.Now().After(deadline) {
			return nil, fmt.Errorf("simtrunk printed no addresses:\n%s", st.simtrunk.out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	st.HookURL = addrs.Hook
	_, port, _ := net.SplitHostPort(addrs.UDP)
	_, _ = fmt.Sscan(port, &st.TrunkPort)

	pfx := "GOSSIP_CONSUMER_TESTPORTAL_"
	portalHost := strings.TrimPrefix(st.PortalURL, "http://")
	edgeVars := map[string]string{
		"GOSSIP_EXTERNAL_IP":                   "127.0.0.1",
		"GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP":     "true",
		"GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS":     "true",
		"GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS": "true",
		"GOSSIP_ALLOW_INSECURE_URLS":           "true",
		"GOSSIP_BIND_IP":                       "127.0.0.1",
		"GOSSIP_SIP_UDP_PORT":                  fmt.Sprint(sipPort),
		"GOSSIP_SIP_TCP_PORT":                  fmt.Sprint(sipPort),
		"GOSSIP_RTP_PORTS":                     rtp,
		"GOSSIP_CONTROL_ADDR":                  strings.TrimPrefix(st.EdgeControl, "http://"),
		"GOSSIP_OPS_ADDR":                      strings.TrimPrefix(st.EdgeOps, "http://"),
		"GOSSIP_ADMIN_TOKEN":                   st.AdminToken,
		"GOSSIP_GLOBAL_CHANNELS":               "20",
		"GOSSIP_DIAL_RESPONSE_TIMEOUT":         "4s",
		"GOSSIP_OFFER_BUDGET":                  "4s",
		"GOSSIP_DRAIN_DEADLINE":                "3s",
		"GOSSIP_SHUTDOWN_CALLBACK_FLUSH":       "3s",
		"GOSSIP_NO_RTP_TIMEOUT":                "10s",
		"GOSSIP_STREAM_RECONNECT_WINDOW":       "2s",
		"GOSSIP_SPOOL_DIR":                     filepath.Join(dir, "spool"),
		"GOSSIP_ALLOWED_DESTINATION_PREFIXES":  "+91",
		"GOSSIP_LOG_LEVEL":                     "info",
		"GOSSIP_CONSUMERS":                     consumerID,
		pfx + "TOKENS":                         st.EdgeToken,
		pfx + "CALLBACK_SECRETS":               st.CallbackSecret,
		pfx + "CALLBACK_URL":                   st.PortalURL + "/gossip/callbacks",
		pfx + "INBOUND_OFFER_URL":              st.PortalURL + "/gossip/offers",
		pfx + "ALLOWED_URL_PREFIXES":           st.PortalURL + "/gossip/,ws://" + portalHost + "/gossip/media/",
		pfx + "RESERVED_CHANNELS":              "0",
		pfx + "MAX_CHANNELS":                   "12",
		pfx + "CPS":                            "20",
		pfx + "MAX_TRUNKS":                     "8",
		pfx + "MAX_DIDS":                       "10",
		// No S3: recording uploads fail at once and recordings stay in the spool.
		"AWS_EC2_METADATA_DISABLED":   "true",
		"AWS_CONFIG_FILE":             filepath.Join(home, "no-aws-config"),
		"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(home, "no-aws-credentials"),
	}
	st.edgeEnv = processEnv(home, edgeVars)
	if err := st.startEdge(); err != nil {
		return nil, err
	}

	portalVars := map[string]string{
		"GOSSIP_TESTPORTAL_ENABLED":                      "true",
		"GOSSIP_TESTPORTAL_INSECURE_DEV":                 "true",
		"GOSSIP_TESTPORTAL_USERNAME":                     portalUser,
		"GOSSIP_TESTPORTAL_PASSWORD":                     st.Password,
		"GOSSIP_TESTPORTAL_PUBLIC_URL":                   st.PortalURL,
		"GOSSIP_TESTPORTAL_LISTEN_ADDR":                  portalHost,
		"GOSSIP_TESTPORTAL_CONSUMER_ID":                  consumerID,
		"GOSSIP_TESTPORTAL_EDGE_CONTROL_URL":             st.EdgeControl,
		"GOSSIP_TESTPORTAL_EDGE_OPS_URL":                 st.EdgeOps,
		"GOSSIP_TESTPORTAL_EDGE_TOKEN":                   st.EdgeToken,
		"GOSSIP_TESTPORTAL_CALLBACK_SECRETS":             st.CallbackSecret,
		"GOSSIP_TESTPORTAL_ADMIN_TOKEN":                  st.AdminToken,
		"GOSSIP_TESTPORTAL_ALLOWED_DESTINATION_PREFIXES": "+91",
		"GOSSIP_TESTPORTAL_DATA_DIR":                     st.DataDir,
		"GOSSIP_TESTPORTAL_DEV_SIMTRUNK_HOOK":            st.HookURL,
		"GOSSIP_TESTPORTAL_CHECK_NUMBERS":                plan.CheckNumbersJSON(),
		// The longest allowed: TestRepushOnNewBootID must be served by the edge-started
		// callback, not by the poll.
		"GOSSIP_TESTPORTAL_SYNC_INTERVAL": "1m",
		"GOSSIP_TESTPORTAL_LOG_LEVEL":     "info",
	}
	st.portal, err = startProc(name+"/portal", bin("gossip-testportal"), processEnv(home, portalVars))
	if err != nil {
		return nil, err
	}
	if err := waitHTTP(st.portal, st.PortalURL+"/healthz", 30*time.Second); err != nil {
		return nil, err
	}
	return st, nil
}

// startEdge starts the edge with the stack's environment and waits for /readyz.
func (st *stack) startEdge() error {
	p, err := startProc(st.name+"/edge", bin("gossip"), st.edgeEnv)
	if err != nil {
		return err
	}
	st.mu.Lock()
	st.edge = p
	st.mu.Unlock()
	return waitHTTP(p, st.EdgeOps+"/readyz", 30*time.Second)
}

// restartEdge stops the edge with SIGTERM and starts it again on the same ports.
func (st *stack) restartEdge() error {
	st.mu.Lock()
	old := st.edge
	st.mu.Unlock()
	old.stop(15 * time.Second)
	st.mu.Lock()
	st.edgeLogs = append(st.edgeLogs, old.out.String())
	st.mu.Unlock()
	return st.startEdge()
}

func (st *stack) close() {
	if st == nil {
		return
	}
	st.mu.Lock()
	procs := []*proc{st.portal, st.edge, st.simtrunk}
	st.mu.Unlock()
	for _, p := range procs {
		p.stop(10 * time.Second)
	}
	if os.Getenv("GOSSIP_TESTPORTAL_KEEP") == "" {
		_ = os.RemoveAll(st.dir)
	}
}

// output returns every process's output so far (earlier edge processes included).
func (st *stack) output() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	var b strings.Builder
	for _, l := range st.edgeLogs {
		b.WriteString(l)
	}
	for _, p := range []*proc{st.portal, st.edge, st.simtrunk} {
		if p != nil {
			b.WriteString(p.out.String())
		}
	}
	return b.String()
}

// raceReports returns the race detector's reports in the stack's output (empty if none).
func (st *stack) raceReports() string {
	const marker = "WARNING: DATA RACE"
	out := st.output()
	i := strings.Index(out, marker)
	if i < 0 {
		return ""
	}
	return fmt.Sprintf("%d report(s); the first:\n%s", strings.Count(out, marker), tail(out[i:min(len(out), i+8<<10)], 200))
}

func (st *stack) logTails(lines int) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	var b strings.Builder
	for _, p := range []*proc{st.portal, st.edge, st.simtrunk} {
		if p != nil {
			fmt.Fprintf(&b, "---- %s (last %d lines)\n%s\n", p.name, lines, tail(p.out.String(), lines))
		}
	}
	return b.String()
}

// hook calls the simulated trunk's hook API.
func (st *stack) hook(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, st.HookURL+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("hook %s %s: %d %s", method, path, resp.StatusCode, b)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// edgeGet calls the edge's control API as the portal's consumer.
func (st *stack) edgeGet(ctx context.Context, path string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, st.EdgeControl+path, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+st.EdgeToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if out != nil && resp.StatusCode == http.StatusOK {
		return resp.StatusCode, json.Unmarshal(b, out)
	}
	return resp.StatusCode, nil
}
