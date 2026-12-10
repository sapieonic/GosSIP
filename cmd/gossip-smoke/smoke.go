package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
)

// Exit codes, one per failure class. A run exits with the code of its first failed check.
const (
	exitOK     = 0
	exitUsage  = 2
	exitHealth = 10
	exitOps    = 11
	exitAuth   = 12
	exitTrunks = 13
	exitCall   = 14
)

// Environment variables holding the tokens (a -*-token-file flag takes precedence).
const (
	envToken      = "GOSSIP_SMOKE_TOKEN"
	envAdminToken = "GOSSIP_SMOKE_ADMIN_TOKEN" //nolint:gosec // a variable name, not a credential
)

// codeUnauthorised is the API error code of a refused token.
const codeUnauthorised = "unauthorized" //nolint:misspell // the contract's spelling

// defaultFamilies are the metric families every running edge exports from start-up.
var defaultFamilies = []string{"sip_drain_state", "sip_recording_spool_files", "sip_recording_spool_bytes"}

// options are the parsed flags.
type options struct {
	control, ops     string
	token, admin     string
	timeout          time.Duration
	jsonOut          bool
	expectVersion    string
	previousBootID   string
	families         []string
	expectTrunks     []string
	allowTrunkDown   bool
	waitTrunksUp     time.Duration
	pollInterval     time.Duration
	callTo, callFrom string
	callTrunk        string
	callStreamURL    string
	callHold         time.Duration
	callTimeout      time.Duration
}

// check is the result of one check.
type check struct {
	Name   string         `json:"name"`
	OK     bool           `json:"ok"`
	Code   int            `json:"exit_code"` // the run's exit code if this check fails
	Detail string         `json:"detail"`
	Data   map[string]any `json:"data,omitempty"`
}

// report is the -json output.
type report struct {
	OK       bool    `json:"ok"`
	ExitCode int     `json:"exit_code"`
	Control  string  `json:"control_url"`
	Ops      string  `json:"ops_url"`
	BootID   string  `json:"boot_id,omitempty"`
	Version  string  `json:"version,omitempty"`
	Checks   []check `json:"checks"`
}

func run(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	o, err := parseFlags(args, env, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		if errors.Is(err, errVersion) {
			_, _ = fmt.Fprintln(stdout, "gossip-smoke", version)
			return exitOK
		}
		_, _ = fmt.Fprintf(stderr, "gossip-smoke: %v\n", err)
		return exitUsage
	}
	c := &checker{o: o, http: &http.Client{Timeout: o.timeout}, rep: report{Control: o.control, Ops: o.ops}}
	c.run(ctx)

	c.rep.OK, c.rep.ExitCode = true, exitOK
	for _, ch := range c.rep.Checks {
		if !ch.OK {
			c.rep.OK, c.rep.ExitCode = false, ch.Code
			break
		}
	}
	if o.jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(c.rep)
	} else {
		for _, ch := range c.rep.Checks {
			mark := "PASS"
			if !ch.OK {
				mark = "FAIL"
			}
			_, _ = fmt.Fprintf(stdout, "%s %-7s %s\n", mark, ch.Name, ch.Detail)
		}
		if c.rep.OK {
			_, _ = fmt.Fprintln(stdout, "OK all checks passed")
		} else {
			_, _ = fmt.Fprintf(stdout, "FAILED exit code %d\n", c.rep.ExitCode)
		}
	}
	return c.rep.ExitCode
}

// errVersion is returned by parseFlags for -version.
var errVersion = errors.New("version requested")

func parseFlags(args []string, env func(string) (string, bool), stderr io.Writer) (options, error) {
	o := options{pollInterval: time.Second}
	var showVersion bool
	fs := flag.NewFlagSet("gossip-smoke", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(stderr, `Usage: gossip-smoke [flags]

Post-deploy smoke check of a running GosSIP edge. The consumer token comes from
-token-file or $%s; the optional admin token from -admin-token-file or
$%s. Exit codes: 0 ok, 2 usage, 10 health, 11 ops, 12 auth, 13 trunks, 14 call.

Flags:
`, envToken, envAdminToken)
		fs.PrintDefaults()
	}
	var tokenFile, adminFile, families, trunks string
	fs.StringVar(&o.control, "control", "http://127.0.0.1:8080", "control API base URL (GOSSIP_CONTROL_ADDR)")
	fs.StringVar(&o.ops, "ops", "http://127.0.0.1:9090", "ops base URL (GOSSIP_OPS_ADDR)")
	fs.StringVar(&tokenFile, "token-file", "", "file holding a consumer token (default $"+envToken+")")
	fs.StringVar(&adminFile, "admin-token-file", "", "file holding the admin token, to list every consumer's trunks (default $"+envAdminToken+", optional)")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Second, "timeout of each HTTP request")
	fs.BoolVar(&o.jsonOut, "json", false, "print one JSON report instead of text lines")
	fs.StringVar(&o.expectVersion, "expect-version", "", "fail unless /v1/health reports this version")
	fs.StringVar(&o.previousBootID, "previous-boot-id", "", "fail if the boot id is still this one (the process did not restart)")
	fs.StringVar(&families, "metrics", strings.Join(defaultFamilies, ","), "comma-separated metric families /metrics must export")
	fs.StringVar(&trunks, "expect-trunks", "", "comma-separated trunk ids the consumer must have (each up or unknown, not down)")
	fs.BoolVar(&o.allowTrunkDown, "allow-trunk-down", false, "report down trunks and failed registrations without failing")
	fs.DurationVar(&o.waitTrunksUp, "wait-trunks-up", 0, "wait up to this long for every listed trunk to be up (answered OPTIONS) and registered where enabled; unknown or registering then fails (0: unknown passes)")
	fs.BoolVar(&showVersion, "version", false, "print the version and exit")
	fs.StringVar(&o.callTo, "call-to", "", "place a real test call to this E.164 number (off when empty)")
	fs.StringVar(&o.callFrom, "call-from", "", "caller id of the test call (E.164)")
	fs.StringVar(&o.callTrunk, "call-trunk", "", "trunk id of the test call")
	fs.StringVar(&o.callStreamURL, "call-stream-url", "", "media WebSocket URL of the test call (one of the consumer's allowed prefixes)")
	fs.DurationVar(&o.callHold, "call-hold", 5*time.Second, "how long the test call stays up after answer before it is hung up")
	fs.DurationVar(&o.callTimeout, "call-timeout", 60*time.Second, "how long the test call may take to be answered")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if showVersion {
		return o, errVersion
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments %q", fs.Args())
	}
	var err error
	if o.token, err = secret(tokenFile, envToken, env); err != nil {
		return o, err
	}
	if o.token == "" {
		return o, fmt.Errorf("no consumer token: set -token-file or $%s", envToken)
	}
	if o.admin, err = secret(adminFile, envAdminToken, env); err != nil {
		return o, err
	}
	o.control = strings.TrimRight(o.control, "/")
	o.ops = strings.TrimRight(o.ops, "/")
	for _, u := range []string{o.control, o.ops} {
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return o, fmt.Errorf("%q is not an http(s) URL", u)
		}
	}
	o.families = splitList(families)
	o.expectTrunks = splitList(trunks)
	if o.timeout <= 0 || o.callHold < 0 || o.callTimeout <= 0 || o.waitTrunksUp < 0 {
		return o, errors.New("-timeout and -call-timeout must be positive, -call-hold and -wait-trunks-up not negative")
	}
	if o.callTo != "" && (o.callFrom == "" || o.callTrunk == "" || o.callStreamURL == "") {
		return o, errors.New("-call-to needs -call-from, -call-trunk and -call-stream-url")
	}
	if o.callTo == "" && (o.callFrom != "" || o.callTrunk != "" || o.callStreamURL != "") {
		return o, errors.New("-call-from, -call-trunk and -call-stream-url need -call-to")
	}
	return o, nil
}

// secret reads a token from file (trimmed) or, without a file, from the environment.
func secret(file, envName string, env func(string) (string, bool)) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file) //nolint:gosec // the operator names the file
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	v, _ := env(envName)
	return strings.TrimSpace(v), nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// checker runs the checks and collects the report.
type checker struct {
	o    options
	http *http.Client
	rep  report
}

func (c *checker) add(name string, code int, ok bool, data map[string]any, format string, args ...any) {
	c.rep.Checks = append(c.rep.Checks, check{Name: name, OK: ok, Code: code, Detail: fmt.Sprintf(format, args...), Data: data})
}

func (c *checker) run(ctx context.Context) {
	c.health(ctx)
	c.ops(ctx)
	c.auth(ctx)
	c.trunks(ctx)
	if c.o.callTo != "" {
		c.call(ctx)
	}
}

// do sends one request, with extra header name/value pairs, and returns status, headers
// and body.
func (c *checker) do(ctx context.Context, method, url, token string, body any, header ...string) (int, http.Header, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("User-Agent", "gossip-smoke")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	return res.StatusCode, res.Header, b, err
}

// apiErrorCode returns the error code of a contract error body, or "".
func apiErrorCode(body []byte) string {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &env)
	return env.Error.Code
}

func (c *checker) health(ctx context.Context) {
	code, hdr, body, err := c.do(ctx, http.MethodGet, c.o.control+"/v1/health", "", nil)
	if err != nil {
		c.add("health", exitHealth, false, nil, "GET /v1/health: %v", err)
		return
	}
	var h api.Health
	if code != http.StatusOK || json.Unmarshal(body, &h) != nil {
		c.add("health", exitHealth, false, nil, "GET /v1/health: HTTP %d %s", code, truncate(body))
		return
	}
	c.rep.BootID, c.rep.Version = h.BootId, h.Version
	data := map[string]any{"status": h.Status, "boot_id": h.BootId, "version": h.Version,
		"draining": h.Draining, "started_at": h.StartedAt}
	var problems []string
	if h.Status != api.HealthStatusOk {
		problems = append(problems, fmt.Sprintf("status %q", h.Status))
	}
	if h.Draining {
		problems = append(problems, "draining")
	}
	if !strings.HasPrefix(h.BootId, "boot_") {
		problems = append(problems, fmt.Sprintf("boot id %q", h.BootId))
	}
	if got := hdr.Get("X-Gossip-Boot-Id"); got != h.BootId {
		problems = append(problems, fmt.Sprintf("X-Gossip-Boot-Id %q differs from the body", got))
	}
	if c.o.expectVersion != "" && h.Version != c.o.expectVersion {
		problems = append(problems, fmt.Sprintf("version %q, want %q", h.Version, c.o.expectVersion))
	}
	if c.o.previousBootID != "" && h.BootId == c.o.previousBootID {
		problems = append(problems, "boot id unchanged since before the deploy (the process did not restart)")
	}
	if len(problems) > 0 {
		c.add("health", exitHealth, false, data, "%s", strings.Join(problems, "; "))
		return
	}
	c.add("health", exitHealth, true, data, "status ok, boot_id %s, version %s, not draining", h.BootId, h.Version)
}

func (c *checker) ops(ctx context.Context) {
	code, _, _, err := c.do(ctx, http.MethodGet, c.o.ops+"/healthz", "", nil)
	if err != nil || code != http.StatusOK {
		c.add("ops", exitOps, false, nil, "GET /healthz: HTTP %d %v", code, err)
		return
	}
	// Readiness: SIP serving, spool writable, not draining.
	code, _, body, err := c.do(ctx, http.MethodGet, c.o.ops+"/readyz", "", nil)
	switch {
	case err != nil:
		c.add("ops", exitOps, false, nil, "GET /readyz: %v", err)
		return
	case code != http.StatusOK:
		c.add("ops", exitOps, false, nil, "GET /readyz: HTTP %d %s", code, truncate(body))
		return
	}
	code, _, body, err = c.do(ctx, http.MethodGet, c.o.ops+"/metrics", "", nil)
	if err != nil || code != http.StatusOK {
		c.add("ops", exitOps, false, nil, "GET /metrics: HTTP %d %v", code, err)
		return
	}
	present := metricFamilies(string(body))
	var missing []string
	for _, f := range c.o.families {
		if !present[f] {
			missing = append(missing, f)
		}
	}
	data := map[string]any{
		"families":     len(present),
		"calls_active": sumSeries(string(body), "sip_calls_active"),
		"trunks_up":    sumSeries(string(body), "sip_trunk_up"),
		"drain_state":  sumSeries(string(body), "sip_drain_state"),
	}
	if len(missing) > 0 {
		c.add("ops", exitOps, false, data, "/metrics lacks %s", strings.Join(missing, ", "))
		return
	}
	c.add("ops", exitOps, true, data, "/healthz ok, /readyz ok, /metrics exports %d families including %s",
		len(present), strings.Join(c.o.families, ", "))
}

// metricFamilies returns the metric names with at least one sample in Prometheus text.
func metricFamilies(text string) map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		name := line
		if i := strings.IndexAny(line, "{ "); i >= 0 {
			name = line[:i]
		}
		out[name] = true
		for _, suf := range []string{"_bucket", "_sum", "_count"} {
			if base, ok := strings.CutSuffix(name, suf); ok {
				out[base] = true
			}
		}
	}
	return out
}

// sumSeries adds the values of every sample of name.
func sumSeries(text, name string) float64 {
	var sum float64
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+" ") {
			continue
		}
		var v float64
		if _, err := fmt.Sscan(line[strings.LastIndexByte(line, ' ')+1:], &v); err == nil {
			sum += v
		}
	}
	return sum
}

func (c *checker) auth(ctx context.Context) {
	url := c.o.control + "/v1/trunks"
	var problems []string
	for _, tc := range []struct{ what, token string }{
		{"without a token", ""},
		{"with a wrong token", "gossip-smoke-not-a-token-" + randomHex(16)},
	} {
		code, _, body, err := c.do(ctx, http.MethodGet, url, tc.token, nil)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("GET /v1/trunks %s: %v", tc.what, err))
		case code != http.StatusUnauthorized || apiErrorCode(body) != codeUnauthorised:
			problems = append(problems, fmt.Sprintf("GET /v1/trunks %s: HTTP %d, want 401 %s", tc.what, code, codeUnauthorised))
		}
	}
	code, _, body, err := c.do(ctx, http.MethodGet, url, c.o.token, nil)
	switch {
	case err != nil:
		problems = append(problems, fmt.Sprintf("GET /v1/trunks with the consumer token: %v", err))
	case code != http.StatusOK:
		problems = append(problems, fmt.Sprintf("GET /v1/trunks with the consumer token: HTTP %d %s", code, truncate(body)))
	}
	if c.o.admin != "" {
		code, _, body, err := c.do(ctx, http.MethodGet, c.o.control+"/v1/health", c.o.admin, nil)
		var h api.Health
		if err != nil || code != http.StatusOK || json.Unmarshal(body, &h) != nil || h.Trunks == nil {
			problems = append(problems, fmt.Sprintf("GET /v1/health with the admin token: HTTP %d %v", code, err))
		}
	}
	if len(problems) > 0 {
		c.add("auth", exitAuth, false, nil, "%s", strings.Join(problems, "; "))
		return
	}
	detail := "no token and a wrong token get 401; the consumer token is accepted"
	if c.o.admin != "" {
		detail += "; the admin token is accepted"
	}
	c.add("auth", exitAuth, true, nil, "%s", detail)
}

// settling reports whether a trunk is still waiting for its first probe answer or its
// registration.
func settling(t api.TrunkHealth) bool {
	return t.State == api.Unknown || t.RegistrationState == api.TrunkHealthRegistrationStateRegistering
}

// trunkList fetches the trunk list of the health view; with -wait-trunks-up it polls until
// every expected trunk is listed and no listed trunk is settling, or the wait is over.
func (c *checker) trunkList(ctx context.Context, token string) ([]api.TrunkHealth, error) {
	deadline := time.Now().Add(c.o.waitTrunksUp)
	for {
		code, _, body, err := c.do(ctx, http.MethodGet, c.o.control+"/v1/health", token, nil)
		var h api.Health
		if err != nil {
			return nil, err
		}
		if code != http.StatusOK || json.Unmarshal(body, &h) != nil || h.Trunks == nil {
			return nil, fmt.Errorf("HTTP %d %s", code, truncate(body))
		}
		list := *h.Trunks
		if c.o.waitTrunksUp == 0 || time.Now().After(deadline) {
			return list, nil
		}
		done := true
		ids := map[string]bool{}
		for _, t := range list {
			ids[t.Id] = true
			if settling(t) {
				done = false
			}
		}
		for _, id := range c.o.expectTrunks {
			if !ids[id] {
				done = false
			}
		}
		if done || !sleep(ctx, min(c.o.pollInterval, time.Until(deadline)+time.Millisecond)) {
			return list, nil
		}
	}
}

func (c *checker) trunks(ctx context.Context) {
	token, view := c.o.token, "consumer"
	if c.o.admin != "" {
		token, view = c.o.admin, "admin"
	}
	list, err := c.trunkList(ctx, token)
	if err != nil {
		c.add("trunks", exitTrunks, false, nil, "GET /v1/health (%s view): %v", view, err)
		return
	}
	slices.SortFunc(list, func(a, b api.TrunkHealth) int {
		return strings.Compare(a.Consumer+"/"+a.Id, b.Consumer+"/"+b.Id)
	})
	var rows []map[string]any
	var lines, problems, unsettled []string
	ids := map[string]bool{}
	for _, t := range list {
		ids[t.Id] = true
		rows = append(rows, map[string]any{"consumer": t.Consumer, "id": t.Id, "state": t.State,
			"registration_state": t.RegistrationState, "active_channels": t.ActiveChannels})
		lines = append(lines, fmt.Sprintf("%s/%s %s (registration %s, %d active)", t.Consumer, t.Id, t.State,
			t.RegistrationState, t.ActiveChannels))
		if t.State == api.Down {
			problems = append(problems, fmt.Sprintf("%s/%s is down", t.Consumer, t.Id))
		}
		if t.RegistrationState == api.TrunkHealthRegistrationStateFailed {
			problems = append(problems, fmt.Sprintf("%s/%s registration failed", t.Consumer, t.Id))
		}
		if c.o.waitTrunksUp > 0 && settling(t) {
			unsettled = append(unsettled, fmt.Sprintf("%s/%s still %s (registration %s) after %v",
				t.Consumer, t.Id, t.State, t.RegistrationState, c.o.waitTrunksUp))
		}
	}
	var missing []string
	for _, id := range c.o.expectTrunks {
		if !ids[id] {
			missing = append(missing, id)
		}
	}
	data := map[string]any{"view": view, "trunks": rows}
	listed := "no trunks"
	if len(lines) > 0 {
		listed = strings.Join(lines, "; ")
	}
	switch {
	case len(missing) > 0:
		c.add("trunks", exitTrunks, false, data, "missing %s (did the consumer re-push after the new boot id?); listed: %s",
			strings.Join(missing, ", "), listed)
	case len(problems) > 0 && !c.o.allowTrunkDown:
		c.add("trunks", exitTrunks, false, data, "%s; listed: %s", strings.Join(problems, "; "), listed)
	case len(unsettled) > 0:
		c.add("trunks", exitTrunks, false, data, "%s; listed: %s", strings.Join(unsettled, "; "), listed)
	default:
		c.add("trunks", exitTrunks, true, data, "%d listed (%s view): %s", len(list), view, listed)
	}
}

// call places one outbound call, holds it for callHold after answer, hangs it up and
// waits for it to end.
func (c *checker) call(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, c.o.callTimeout+c.o.callHold+30*time.Second)
	defer cancel()
	// max_duration_s bounds the call on the edge even if this tool dies half-way.
	maxDur := int((c.o.callHold+c.o.callTimeout)/time.Second) + 30
	req := api.CallCreateRequest{
		To: c.o.callTo, From: c.o.callFrom, TrunkId: c.o.callTrunk, StreamUrl: c.o.callStreamURL,
		ClientRef: ptr("gossip-smoke"), MaxDurationS: &maxDur,
	}
	code, _, body, err := c.do(ctx, http.MethodPost, c.o.control+"/v1/calls", c.o.token, req,
		"Idempotency-Key", "gossip-smoke-"+randomHex(12))
	if err != nil {
		c.add("call", exitCall, false, nil, "POST /v1/calls: %v", err)
		return
	}
	var call api.Call
	if code != http.StatusCreated || json.Unmarshal(body, &call) != nil {
		c.add("call", exitCall, false, nil, "POST /v1/calls: HTTP %d %s", code, truncate(body))
		return
	}
	id := call.Id
	data := map[string]any{"call_id": id}
	answerBy := time.Now().Add(c.o.callTimeout)
	for !call.Answered && call.State != api.CommonCallStateEnded {
		if time.Now().After(answerBy) {
			_, _, _, _ = c.do(context.WithoutCancel(ctx), http.MethodDelete, c.o.control+"/v1/calls/"+id, c.o.token, nil)
			c.add("call", exitCall, false, data, "call %s not answered within %v (state %s)", id, c.o.callTimeout, call.State)
			return
		}
		if !sleep(ctx, 500*time.Millisecond) {
			c.add("call", exitCall, false, data, "call %s: interrupted", id)
			return
		}
		if call, err = c.getCall(ctx, id); err != nil {
			c.add("call", exitCall, false, data, "GET /v1/calls/%s: %v", id, err)
			return
		}
	}
	if !call.Answered {
		c.add("call", exitCall, false, callData(data, call), "call %s ended unanswered: %s", id, describe(call))
		return
	}
	sleep(ctx, c.o.callHold)
	code, _, body, err = c.do(context.WithoutCancel(ctx), http.MethodDelete, c.o.control+"/v1/calls/"+id, c.o.token, nil)
	if err != nil || (code != http.StatusAccepted && code != http.StatusNotFound) {
		c.add("call", exitCall, false, data, "DELETE /v1/calls/%s: HTTP %d %v %s", id, code, err, truncate(body))
		return
	}
	endBy := time.Now().Add(30 * time.Second)
	for {
		if call, err = c.getCall(context.WithoutCancel(ctx), id); err != nil {
			c.add("call", exitCall, false, data, "GET /v1/calls/%s: %v", id, err)
			return
		}
		if call.State == api.CommonCallStateEnded || time.Now().After(endBy) {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if call.State != api.CommonCallStateEnded || call.Status == nil || *call.Status != api.CommonCallStatusCompleted {
		c.add("call", exitCall, false, callData(data, call), "call %s: %s", id, describe(call))
		return
	}
	c.add("call", exitCall, true, callData(data, call), "call %s answered and completed: %s", id, describe(call))
}

func (c *checker) getCall(ctx context.Context, id string) (api.Call, error) {
	var call api.Call
	code, _, body, err := c.do(ctx, http.MethodGet, c.o.control+"/v1/calls/"+id, c.o.token, nil)
	if err != nil {
		return call, err
	}
	if code != http.StatusOK {
		return call, fmt.Errorf("HTTP %d %s", code, truncate(body))
	}
	return call, json.Unmarshal(body, &call)
}

func callData(data map[string]any, call api.Call) map[string]any {
	data["state"] = call.State
	data["answered"] = call.Answered
	if call.Status != nil {
		data["status"] = *call.Status
	}
	if call.Reason != nil {
		data["reason"] = *call.Reason
	}
	if call.SipStatus != nil {
		data["sip_status"] = *call.SipStatus
	}
	if call.TalkMs != nil {
		data["talk_ms"] = *call.TalkMs
	}
	return data
}

// describe summarises a call's outcome in one line.
func describe(call api.Call) string {
	parts := []string{"state " + string(call.State)}
	if call.Status != nil {
		parts = append(parts, "status "+string(*call.Status))
	}
	if call.Reason != nil {
		parts = append(parts, "reason "+string(*call.Reason))
	}
	if call.EndedBy != nil {
		parts = append(parts, "ended by "+string(*call.EndedBy))
	}
	if call.SipStatus != nil {
		parts = append(parts, fmt.Sprintf("sip %d", *call.SipStatus))
	}
	if call.TalkMs != nil {
		parts = append(parts, fmt.Sprintf("talk %d ms", *call.TalkMs))
	}
	return strings.Join(parts, ", ")
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func truncate(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func ptr[T any](v T) *T { return &v }
