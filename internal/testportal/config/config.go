// Package config reads the test portal's configuration (docs/test-portal-design.md §4.1).
//
// WP0 defines the Config struct, the derived URLs and ForTest; Load and its guards are
// WP1's.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"strings"
	"time"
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
	ListenAddr string // LISTEN_ADDR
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

// Load reads the configuration from env. WP1 implements it; until then it always fails, so
// the binary exits 2.
func Load(env func(string) (string, bool)) (Config, error) {
	_ = env
	return Config{}, &Error{Problems: []string{"configuration loading not implemented"}}
}

// SetDerived computes the derived URLs from PublicURL. PublicURL must be an absolute
// http(s) URL with a host and no path other than "/".
func (c *Config) SetDerived() error {
	u, err := url.Parse(c.PublicURL)
	if err != nil {
		return fmt.Errorf("public URL: %w", err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return errors.New("public URL: want http(s)://host[:port] without a path")
	}
	public := u.Scheme + "://" + u.Host
	ws := "wss://" + u.Host
	if u.Scheme == "http" {
		ws = "ws://" + u.Host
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
