// Package config reads the test portal's configuration (docs/test-portal-design.md §4.1).
//
// Load reads and checks the environment (with the start-up guards, §7.4 M10 and M11);
// SetDerived computes the URLs the edge must be configured with; ForTest is for tests.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/urlpolicy"
)

// Prefix starts every variable name.
const Prefix = "GOSSIP_TESTPORTAL_"

// Paths the edge calls on the portal (§2.1).
const (
	CallbackPath    = "/gossip/callbacks"
	OfferPath       = "/gossip/offers"
	MediaPathPrefix = "/gossip/media/"
)

// Config is the portal's configuration. Secret fields (Password, EdgeToken,
// CallbackSecrets, AdminToken) must never be logged or rendered.
type Config struct {
	Enabled bool // ENABLED; Load refuses to return a Config without it

	Username string // USERNAME (_FILE)
	Password string // PASSWORD (_FILE), secret

	PublicURL  string // PUBLIC_URL: https://host[:port], no trailing slash
	ListenAddr string // LISTEN_ADDR: ip:port, or unix:/abs/path.sock (Listen splits it)
	ConsumerID string // CONSUMER_ID

	EdgeControlURL string // EDGE_CONTROL_URL
	EdgeOpsURL     string // EDGE_OPS_URL; "" hides /readyz and metrics

	EdgeToken       string   // EDGE_TOKEN (_FILE), secret
	CallbackSecrets []string // CALLBACK_SECRETS (_FILE), 1 or 2, secret
	AdminToken      string   // ADMIN_TOKEN (_FILE), secret; "" disables the admin view
	AllowDrain      bool     // ALLOW_DRAIN

	AllowedDestinationPrefixes []string       // ALLOWED_DESTINATION_PREFIXES
	TrustedProxies             []netip.Prefix // TRUSTED_PROXIES

	SessionIdle time.Duration // SESSION_IDLE
	SessionMax  time.Duration // SESSION_MAX

	DataDir      string        // DATA_DIR; "" disables the JSONL sink
	SyncInterval time.Duration // SYNC_INTERVAL
	LogLevel     slog.Level    // LOG_LEVEL

	InsecureDev     bool              // INSECURE_DEV
	DevSimtrunkHook string            // DEV_SIMTRUNK_HOOK
	CheckNumbers    map[string]string // CHECK_NUMBERS: check id → number

	// TraceURLTemplate (TRACE_URL_TEMPLATE) turns a trace id into a link on the call page,
	// for example a Grafana Explore or Tempo URL; "{trace_id}" is replaced. "" shows the
	// trace id as text.
	TraceURLTemplate string

	// Derived by SetDerived from PublicURL and ConsumerID; shown on the Status page.
	CallbackURL        string   // <public>/gossip/callbacks
	OfferURL           string   // <public>/gossip/offers
	MediaURLPrefix     string   // <wss-public>/gossip/media/ (ws:// for an http:// public URL)
	AllowedURLPrefixes []string // <public>/gossip/, <wss-public>/gossip/media/
}

// Error lists every configuration problem found by Load, each starting with the variable
// name. main prints the first one.
type Error struct {
	Problems []string
}

// Error joins the problems one per line.
func (e *Error) Error() string { return strings.Join(e.Problems, "\n") }

// SetDerived normalises PublicURL and computes the derived URLs from it. PublicURL must be
// an absolute http(s) URL with a host and no path other than "/". Normalised means as a
// browser writes its Origin: lower-case scheme and host, no default port (:443 for https,
// :80 for http), no trailing slash; otherwise the Origin check would refuse every form.
func (c *Config) SetDerived() error {
	u, err := url.Parse(c.PublicURL)
	if err != nil {
		return fmt.Errorf("public URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "https" && scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return errors.New("public URL: want http(s)://host[:port] without a path")
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	hostPort := host
	switch {
	case port != "":
		hostPort = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		hostPort = "[" + host + "]"
	}
	public := scheme + "://" + hostPort
	ws := "wss://" + hostPort
	if scheme == "http" {
		ws = "ws://" + hostPort
	}
	c.PublicURL = public
	c.CallbackURL = public + CallbackPath
	c.OfferURL = public + OfferPath
	c.MediaURLPrefix = ws + MediaPathPrefix
	c.AllowedURLPrefixes = []string{public + "/gossip/", c.MediaURLPrefix}
	return nil
}

// EdgeEnv returns the lines to put in the edge's configuration for this consumer (§4.1).
func (c Config) EdgeEnv() []string {
	p := "GOSSIP_CONSUMER_" + strings.ToUpper(strings.ReplaceAll(c.ConsumerID, "-", "_")) + "_"
	return []string{
		p + "CALLBACK_URL=" + c.CallbackURL,
		p + "INBOUND_OFFER_URL=" + c.OfferURL,
		p + "ALLOWED_URL_PREFIXES=" + strings.Join(c.AllowedURLPrefixes, ","),
	}
}

// DevMode reports whether any dev switch is on (the banner then says "(dev mode)").
func (c Config) DevMode() bool { return c.InsecureDev || c.DevSimtrunkHook != "" }

// ForTest returns a valid configuration for tests: public URL https://portal.test, fixed
// non-secret test credentials, the defaults of §4.1 and the derived URLs set.
func ForTest() Config {
	c := Config{
		Enabled:                    true,
		Username:                   "tester",
		Password:                   "test-password-0123456789",
		PublicURL:                  "https://portal.test",
		ListenAddr:                 "127.0.0.1:8088",
		ConsumerID:                 "testportal",
		EdgeControlURL:             "http://127.0.0.1:18080",
		EdgeOpsURL:                 "http://127.0.0.1:19090",
		EdgeToken:                  "test-edge-token-0123456789abcdef0123",
		CallbackSecrets:            []string{"test-callback-secret-0123456789abcdef"},
		AllowedDestinationPrefixes: []string{"+91"},
		TrustedProxies:             []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")},
		SessionIdle:                30 * time.Minute,
		SessionMax:                 8 * time.Hour,
		SyncInterval:               5 * time.Second,
		LogLevel:                   slog.LevelInfo,
	}
	if err := c.SetDerived(); err != nil {
		panic(err) // a constant URL; cannot happen
	}
	return c
}

// Limits of §4.1.
const (
	MinPasswordLen    = 16
	MaxPasswordLen    = 256
	MaxUsernameLen    = 64
	MinTokenLen       = 32 // EDGE_TOKEN, ADMIN_TOKEN, each callback secret
	MaxCallbackSecret = 2
	MaxCheckNumbers   = 64
)

// EnabledProblem is the one problem reported when ENABLED is not "true" (guard:M10).
const EnabledProblem = `refusing to start: ` + Prefix + `ENABLED is not "true" (test-only tool, see docs/test-portal.md)`

var (
	consumerIDRe = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	e164PrefixRe = regexp.MustCompile(`^\+[1-9][0-9]{0,14}$`)
	e164Re       = regexp.MustCompile(`^\+[1-9][0-9]{1,14}$`)
	checkIDRe    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// loader accumulates problems while reading variables (the style of internal/config).
type loader struct {
	env      func(string) (string, bool)
	problems []string
}

func (l *loader) addf(name, format string, args ...any) {
	l.problems = append(l.problems, Prefix+name+": "+fmt.Sprintf(format, args...))
}

// value returns the trimmed value of name (without the prefix), and whether it was set to
// a non-empty value.
func (l *loader) value(name string) (string, bool) {
	v, ok := l.env(Prefix + name)
	v = strings.TrimSpace(v)
	return v, ok && v != ""
}

// reported reports whether a problem about name (or name_FILE) was already recorded.
func (l *loader) reported(name string) bool {
	for _, p := range l.problems {
		if strings.HasPrefix(p, Prefix+name+":") || strings.HasPrefix(p, Prefix+name+"_FILE:") {
			return true
		}
	}
	return false
}

// secret returns a secret from name or from the file named by name_FILE (content trimmed),
// with the edge's rule: setting both is a problem. The value never appears in a problem.
// When required and neither is set, it reports "required but not set".
func (l *loader) secret(name string, required bool) (string, bool) {
	direct, dset := l.value(name)
	file, fset := l.value(name + "_FILE")
	switch {
	case dset && fset:
		l.addf(name, "set either %s%s or %s%s_FILE, not both", Prefix, name, Prefix, name)
		return "", false
	case !fset:
		if !dset && required {
			l.addf(name, "required but not set")
		}
		return direct, dset
	}
	b, err := os.ReadFile(file) //nolint:gosec // the operator names the file
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		l.addf(name+"_FILE", "cannot read %s: %v", file, err)
		return "", false
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		l.addf(name+"_FILE", "%s is empty", file)
		return "", false
	}
	return v, true
}

func (l *loader) boolean(name string) bool {
	v, set := l.value(name)
	switch {
	case !set || v == "false":
		return false
	case v == "true":
		return true
	}
	l.addf(name, "want true or false, got %q", v)
	return false
}

func (l *loader) duration(name string, def, lo, hi time.Duration) time.Duration {
	v, set := l.value(name)
	if !set {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < lo || d > hi {
		l.addf(name, "want a duration from %s to %s, got %q", lo, hi, v)
		return def
	}
	return d
}

// Load reads and checks the configuration through env (os.LookupEnv in production). The
// ENABLED guard comes first: without it nothing else is read and the only problem is
// EnabledProblem. Otherwise it returns an *Error listing every problem, one per entry, each
// naming its variable. Secret values never appear in problems.
func Load(env func(string) (string, bool)) (Config, error) {
	v, _ := env(Prefix + "ENABLED")
	if v != "true" { // guard:M10
		return Config{}, &Error{Problems: []string{EnabledProblem}}
	}
	l := &loader{env: env}
	c := Config{Enabled: v == "true", LogLevel: slog.LevelInfo}

	c.InsecureDev = l.boolean("INSECURE_DEV")
	l.username(&c)
	l.password(&c)
	l.publicURL(&c)
	l.listenAddr(&c)
	c.ConsumerID = "testportal"
	if v, set := l.value("CONSUMER_ID"); set {
		if !consumerIDRe.MatchString(v) {
			l.addf("CONSUMER_ID", "%q is not a valid consumer id (^[a-z][a-z0-9-]{1,31}$)", v)
		}
		c.ConsumerID = v
	}
	c.EdgeControlURL = l.edgeURL("EDGE_CONTROL_URL", true)
	c.EdgeOpsURL = l.edgeURL("EDGE_OPS_URL", false)
	l.tokens(&c)
	c.AllowDrain = l.boolean("ALLOW_DRAIN")
	if c.AllowDrain && c.AdminToken == "" && !l.reported("ADMIN_TOKEN") {
		l.addf("ALLOW_DRAIN", "needs %sADMIN_TOKEN", Prefix)
	}
	l.destinations(&c)
	l.trustedProxies(&c)
	c.SessionIdle = l.duration("SESSION_IDLE", 30*time.Minute, 5*time.Minute, 2*time.Hour)
	c.SessionMax = l.duration("SESSION_MAX", 8*time.Hour, time.Hour, 24*time.Hour)
	c.DataDir, _ = l.value("DATA_DIR")
	c.SyncInterval = l.duration("SYNC_INTERVAL", 5*time.Second, time.Second, time.Minute)
	if v, set := l.value("LOG_LEVEL"); set {
		if err := c.LogLevel.UnmarshalText([]byte(v)); err != nil {
			l.addf("LOG_LEVEL", "want debug, info, warn or error, got %q", v)
		}
	}
	l.devHook(&c)
	l.checkNumbers(&c)
	l.traceURLTemplate(&c)
	l.selfCheck(&c)

	if len(l.problems) > 0 {
		return Config{}, &Error{Problems: l.problems}
	}
	return c, nil
}

func (l *loader) username(c *Config) {
	u, set := l.secret("USERNAME", true)
	if !set {
		return
	}
	ok := len(u) <= MaxUsernameLen
	for i := 0; i < len(u); i++ {
		if u[i] < 0x20 || u[i] > 0x7e {
			ok = false
		}
	}
	if !ok {
		l.addf("USERNAME", "want 1 to %d printable ASCII characters", MaxUsernameLen)
		return
	}
	c.Username = u
}

func (l *loader) password(c *Config) {
	pw, set := l.secret("PASSWORD", true)
	if !set {
		return
	}
	// Characters, not bytes: "é" counts as one.
	n := utf8.RuneCountInString(pw)
	if n < MinPasswordLen { // guard:M11
		l.addf("PASSWORD", "too short: want at least %d characters", MinPasswordLen)
		return
	}
	if n > MaxPasswordLen {
		l.addf("PASSWORD", "too long: want at most %d characters", MaxPasswordLen)
		return
	}
	c.Password = pw
}

// plainURL parses an absolute URL without user information, query or fragment, and
// without a path other than "/". It returns the URL with the path dropped.
func plainURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, errors.New("not a URL")
	case u.Opaque != "" || u.Host == "" || u.Hostname() == "":
		return nil, errors.New("want scheme://host[:port]")
	case u.User != nil:
		return nil, errors.New("must not hold a user name or password")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#"):
		return nil, errors.New("must not have a query or fragment")
	case u.Path != "" && u.Path != "/":
		return nil, errors.New("must not have a path")
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return nil, errors.New("bad port")
		}
	}
	u.Path, u.RawPath = "", ""
	return u, nil
}

// loopbackHost reports whether host (no port) is "localhost" or a loopback IP literal.
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.Unmap().IsLoopback()
}

func (l *loader) publicURL(c *Config) {
	raw, set := l.value("PUBLIC_URL")
	if !set {
		l.addf("PUBLIC_URL", "required but not set")
		return
	}
	u, err := plainURL(raw)
	if err != nil {
		l.addf("PUBLIC_URL", "%v", err)
		return
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && c.InsecureDev:
	case u.Scheme == "http":
		l.addf("PUBLIC_URL", "http:// is allowed only with %sINSECURE_DEV=true; want https://", Prefix)
		return
	default:
		l.addf("PUBLIC_URL", "want https://host[:port]")
		return
	}
	if c.InsecureDev && !loopbackHost(u.Hostname()) {
		l.addf("INSECURE_DEV", "needs a loopback %sPUBLIC_URL host, got %q", Prefix, u.Hostname())
	}
	c.PublicURL = u.String()
	if err := c.SetDerived(); err != nil {
		l.addf("PUBLIC_URL", "%v", err)
	}
}

// UnixPrefix starts a LISTEN_ADDR that is a unix socket path (unix:/run/x/portal.sock).
const UnixPrefix = "unix:"

// MaxUnixPathLen is the longest unix socket path accepted (sun_path holds 108 bytes on
// Linux, 104 on macOS, both with the terminating NUL).
const MaxUnixPathLen = 100

// Listen returns the network and address to listen on: ("unix", path) for a unix:
// LISTEN_ADDR, else ("tcp", ip:port).
func (c Config) Listen() (network, address string) {
	if p, ok := strings.CutPrefix(c.ListenAddr, UnixPrefix); ok {
		return "unix", p
	}
	return "tcp", c.ListenAddr
}

func (l *loader) listenAddr(c *Config) {
	v, set := l.value("LISTEN_ADDR")
	if !set {
		v = "127.0.0.1:8088"
	}
	if p, ok := strings.CutPrefix(v, UnixPrefix); ok {
		// A unix socket shared with Caddy only (production): no other host process can reach
		// it, unlike a loopback port, and every connection on it is from the trusted proxy.
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || len(p) > MaxUnixPathLen || strings.ContainsAny(p, "\x00") {
			l.addf("LISTEN_ADDR", "want unix:/absolute/clean/path.sock of at most %d bytes, got %q", MaxUnixPathLen, v)
			return
		}
		c.ListenAddr = UnixPrefix + p
		return
	}
	ap, err := netip.ParseAddrPort(v)
	if err != nil {
		l.addf("LISTEN_ADDR", "want an IP literal and port, such as 127.0.0.1:8088, or unix:/path.sock, got %q", v)
		return
	}
	a := ap.Addr().Unmap()
	if !a.IsLoopback() && !a.IsPrivate() {
		l.addf("LISTEN_ADDR", "%s is not a loopback or private address (the portal sits behind Caddy)", a)
		return
	}
	if c.InsecureDev && !a.IsLoopback() {
		l.addf("INSECURE_DEV", "needs a loopback %sLISTEN_ADDR, got %s", Prefix, a)
	}
	c.ListenAddr = netip.AddrPortFrom(a, ap.Port()).String()
}

func (l *loader) edgeURL(name string, required bool) string {
	raw, set := l.value(name)
	if !set {
		if required {
			l.addf(name, "required but not set")
		}
		return ""
	}
	u, err := plainURL(raw)
	if err == nil && u.Scheme != "http" && u.Scheme != "https" {
		err = errors.New("want http:// or https://")
	}
	if err != nil {
		l.addf(name, "%v", err)
		return ""
	}
	return u.String()
}

func (l *loader) tokens(c *Config) {
	if t, set := l.secret("EDGE_TOKEN", true); set {
		if len(t) < MinTokenLen {
			l.addf("EDGE_TOKEN", "too short: want at least %d characters", MinTokenLen)
		}
		c.EdgeToken = t
	}
	if raw, set := l.secret("CALLBACK_SECRETS", true); set {
		var secrets []string
		for _, s := range strings.Split(raw, ",") {
			if s = strings.TrimSpace(s); s != "" {
				secrets = append(secrets, s)
			}
		}
		if len(secrets) == 0 || len(secrets) > MaxCallbackSecret {
			l.addf("CALLBACK_SECRETS", "want 1 or 2 comma-separated secrets, got %d", len(secrets))
		}
		for i, s := range secrets {
			if len(s) < MinTokenLen {
				l.addf("CALLBACK_SECRETS", "secret %d is too short: want at least %d characters", i+1, MinTokenLen)
			}
		}
		c.CallbackSecrets = secrets
	}
	if t, set := l.secret("ADMIN_TOKEN", false); set {
		if len(t) < MinTokenLen {
			l.addf("ADMIN_TOKEN", "too short: want at least %d characters", MinTokenLen)
		}
		c.AdminToken = t
	}
}

func (l *loader) destinations(c *Config) {
	raw, set := l.value("ALLOWED_DESTINATION_PREFIXES")
	if !set {
		l.addf("ALLOWED_DESTINATION_PREFIXES", "required but not set (the portal can place billed calls: list the E.164 prefixes it may dial, such as +91)")
		return
	}
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !e164PrefixRe.MatchString(p) {
			l.addf("ALLOWED_DESTINATION_PREFIXES", "%q is not an E.164 prefix such as +91", p)
			continue
		}
		c.AllowedDestinationPrefixes = append(c.AllowedDestinationPrefixes, p)
	}
	if len(c.AllowedDestinationPrefixes) == 0 && !l.reported("ALLOWED_DESTINATION_PREFIXES") {
		l.addf("ALLOWED_DESTINATION_PREFIXES", "lists no prefix")
	}
}

func (l *loader) trustedProxies(c *Config) {
	raw, set := l.value("TRUSTED_PROXIES")
	if !set {
		raw = "127.0.0.1/32,::1/128"
	}
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		pfx, err := netip.ParsePrefix(p)
		if err != nil {
			l.addf("TRUSTED_PROXIES", "%q is not a CIDR such as 127.0.0.1/32", p)
			continue
		}
		c.TrustedProxies = append(c.TrustedProxies, pfx.Masked())
	}
}

func (l *loader) devHook(c *Config) {
	raw, set := l.value("DEV_SIMTRUNK_HOOK")
	if !set {
		return
	}
	u, err := plainURL(raw)
	switch {
	case !c.InsecureDev:
		l.addf("DEV_SIMTRUNK_HOOK", "needs %sINSECURE_DEV=true", Prefix)
	case err != nil:
		l.addf("DEV_SIMTRUNK_HOOK", "%v", err)
	case u.Scheme != "http" || !loopbackHost(u.Hostname()):
		l.addf("DEV_SIMTRUNK_HOOK", "want http://<loopback address>:<port>")
	default:
		c.DevSimtrunkHook = u.String()
	}
}

func (l *loader) checkNumbers(c *Config) {
	raw, set := l.value("CHECK_NUMBERS")
	if !set {
		return
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		l.addf("CHECK_NUMBERS", "want a JSON object of check id to E.164 number")
		return
	}
	if len(m) > MaxCheckNumbers {
		l.addf("CHECK_NUMBERS", "too many entries: want at most %d", MaxCheckNumbers)
		return
	}
	for k, v := range m {
		if !checkIDRe.MatchString(k) || !e164Re.MatchString(v) {
			l.addf("CHECK_NUMBERS", "entry %q: want a check id and an E.164 number", k)
			return
		}
	}
	c.CheckNumbers = m
}

// TraceIDPlaceholder is replaced by the trace id in TRACE_URL_TEMPLATE.
const TraceIDPlaceholder = "{trace_id}"

// TraceURL returns the link of a trace id (32 hex digits, checked by the caller) from
// TraceURLTemplate, or "" when no template is set.
func (c Config) TraceURL(traceID string) string {
	if c.TraceURLTemplate == "" || traceID == "" {
		return ""
	}
	return strings.ReplaceAll(c.TraceURLTemplate, TraceIDPlaceholder, url.PathEscape(traceID))
}

// traceURLTemplate checks TRACE_URL_TEMPLATE: an absolute http(s) URL without user
// information that holds {trace_id} at least once.
func (l *loader) traceURLTemplate(c *Config) {
	raw, set := l.value("TRACE_URL_TEMPLATE")
	if !set {
		return
	}
	if !strings.Contains(raw, TraceIDPlaceholder) {
		l.addf("TRACE_URL_TEMPLATE", "must contain %s", TraceIDPlaceholder)
		return
	}
	u, err := url.Parse(strings.ReplaceAll(raw, TraceIDPlaceholder, "0af7651916cd43dd8448eb211c80319c"))
	switch {
	case err != nil:
		l.addf("TRACE_URL_TEMPLATE", "not a URL")
	case u.Scheme != "https" && u.Scheme != "http", u.Host == "":
		l.addf("TRACE_URL_TEMPLATE", "want an absolute http(s):// URL")
	case u.User != nil:
		l.addf("TRACE_URL_TEMPLATE", "must not hold a user name or password")
	default:
		c.TraceURLTemplate = raw
	}
}

// selfCheck builds a urlpolicy.Policy from exactly the derived prefixes and checks that
// the portal's own callback, offer and a sample stream URL pass (§4.1). It catches a public
// URL the edge's parser would read differently.
func (l *loader) selfCheck(c *Config) {
	if c.CallbackURL == "" || !consumerIDRe.MatchString(c.ConsumerID) {
		return
	}
	id := core.ConsumerID(c.ConsumerID)
	p := urlpolicy.New(map[core.ConsumerID][]string{id: c.AllowedURLPrefixes}, c.InsecureDev)
	sample := c.MediaURLPrefix + "0123456789abcdef0123456789abcdef"
	if !p.Allowed(id, c.CallbackURL, urlpolicy.HTTP) || !p.Allowed(id, c.OfferURL, urlpolicy.HTTP) ||
		!p.Allowed(id, sample, urlpolicy.WebSocket) {
		l.addf("PUBLIC_URL", "the derived callback, offer or stream URL does not pass the edge's URL policy; use a plain https://host[:port]")
	}
}
