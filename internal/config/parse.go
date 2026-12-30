package config

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/urlpolicy"
)

// MinSecretLen is the minimum length of every token and signing secret
// (api/signing.md §1).
const MinSecretLen = 32

// maxSecrets is how many tokens or callback secrets a consumer may hold at
// once (current and next, for rotation).
const maxSecrets = 2

// maxPresignTTL is the S3 limit for presigned URLs (7 days).
const maxPresignTTL = 7 * 24 * time.Hour

// MaxDrainDeadline is the longest GOSSIP_DRAIN_DEADLINE (and admin drain deadline_s).
const MaxDrainDeadline = 86400 * time.Second

// maxShutdownCallbackFlush bounds GOSSIP_SHUTDOWN_CALLBACK_FLUSH.
const maxShutdownCallbackFlush = 10 * time.Minute

// sharedAddressSpace is 100.64.0.0/10 (RFC 6598, carrier-grade NAT).
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

var (
	httpSchemes = []string{"https"}
	insecureOK  = map[string]string{"https": "http", "wss": "ws"}
)

func parseIP(v string) (netip.Addr, error) {
	a, err := netip.ParseAddr(v)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("%q is not an IP address", v)
	}
	if a.Zone() != "" {
		return netip.Addr{}, fmt.Errorf("%q: zones are not supported", v)
	}
	return a.Unmap(), nil
}

// parseHostIP accepts an address usable by peers: not unspecified, not multicast.
func parseHostIP(v string) (netip.Addr, error) {
	a, err := parseIP(v)
	if err != nil {
		return a, err
	}
	if a.IsUnspecified() || a.IsMulticast() {
		return netip.Addr{}, fmt.Errorf("%s cannot be used as an external address", a)
	}
	return a, nil
}

// parseExternalIP accepts an IPv4 address usable by peers (the media and signalling
// stack is IPv4-only). Whether it is public is checked by validate, which knows about
// GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP.
func parseExternalIP(v string) (netip.Addr, error) {
	a, err := parseHostIP(v)
	if err != nil {
		return a, err
	}
	if !a.Is4() {
		return netip.Addr{}, fmt.Errorf("%s is not an IPv4 address; the edge is IPv4-only", a)
	}
	return a, nil
}

// nonPublicReason says why a is not a public unicast IPv4 address, or "" when it is.
func nonPublicReason(a netip.Addr) string {
	switch {
	case a.IsLoopback():
		return "a loopback"
	case a.IsPrivate():
		return "a private"
	case a.IsLinkLocalUnicast():
		return "a link-local"
	case sharedAddressSpace.Contains(a):
		return "a shared (CGNAT)"
	case a.IsUnspecified():
		return "an unspecified"
	case !a.IsGlobalUnicast():
		return "a non-unicast"
	}
	return ""
}

func parsePort(v string) (int, error) {
	return parseInt(v, 1, 65535)
}

func parseInt(v string, lo, hi int) (int, error) {
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%q is not an integer", v)
	}
	if n < lo || n > hi {
		return 0, fmt.Errorf("%d is out of range %d-%d", n, lo, hi)
	}
	return n, nil
}

// parseFloat accepts lo < v <= hi.
func parseFloat(v string, lo, hi float64) (float64, error) {
	f, err := parseFinite(v)
	if err != nil {
		return 0, err
	}
	if f <= lo || f > hi {
		return 0, fmt.Errorf("%g must be greater than %g and at most %g", f, lo, hi)
	}
	return f, nil
}

// parseFloatOrZero accepts 0 <= v <= hi, for a limit that 0 turns off.
func parseFloatOrZero(v string, hi float64) (float64, error) {
	f, err := parseFinite(v)
	if err == nil && (f < 0 || f > hi) {
		return 0, fmt.Errorf("%g is out of range 0-%g", f, hi)
	}
	return f, err
}

func parseFinite(v string) (float64, error) {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%q is not a number", v)
	}
	return f, nil
}

func parseBool(v string) (bool, error) {
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%q is not a boolean (true or false)", v)
	}
	return b, nil
}

// parseDuration accepts a Go duration ("4s", "1m30s") or whole seconds ("600").
func parseDuration(v string) (time.Duration, error) {
	var d time.Duration
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n > math.MaxInt64/int64(time.Second) {
			return 0, fmt.Errorf("%q is too large", v)
		}
		d = time.Duration(n) * time.Second
	} else {
		d, err = time.ParseDuration(v)
		if err != nil {
			return 0, fmt.Errorf("%q is not a duration (for example 4s, 10m, or whole seconds)", v)
		}
	}
	if d <= 0 {
		return 0, fmt.Errorf("%q must be positive", v)
	}
	return d, nil
}

// Caps of the SIP TCP connection timeouts.
const (
	maxSIPTCPIdleTimeout         = 24 * time.Hour
	maxSIPTCPFirstMessageTimeout = 10 * time.Minute
)

// maxStreamReconnectWindow caps GOSSIP_STREAM_RECONNECT_WINDOW.
const maxStreamReconnectWindow = 300 * time.Second

// Caps of the durations that had none (audit DOS-5, ADR 0042): far above any sensible
// value, low enough that nothing derived from them can overflow.
const (
	maxDialResponseTimeout  = 60 * time.Second
	maxOfferBudget          = 30 * time.Second
	maxNoRTPTimeout         = time.Hour
	maxRecordingMaxSpoolAge = 720 * time.Hour
	maxCallRetention        = 168 * time.Hour
)

// parseDurationOrZero is parseDurationMax that also accepts zero ("0", "0s").
func parseDurationOrZero(v string, maxD time.Duration) (time.Duration, error) {
	if d, err := time.ParseDuration(v); err == nil && d == 0 {
		return 0, nil
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && n == 0 {
		return 0, nil
	}
	return parseDurationMax(v, maxD)
}

func parseDurationMax(v string, maxD time.Duration) (time.Duration, error) {
	d, err := parseDuration(v)
	if err == nil && d > maxD {
		return 0, fmt.Errorf("%s exceeds the maximum %s", d, maxD)
	}
	return d, err
}

func parsePortRange(v string) (PortRange, error) {
	lo, hi, ok := strings.Cut(v, "-")
	if !ok {
		return PortRange{}, fmt.Errorf("%q is not a range MIN-MAX", v)
	}
	minP, err1 := parseInt(strings.TrimSpace(lo), 1024, 65535)
	maxP, err2 := parseInt(strings.TrimSpace(hi), 1024, 65535)
	if err := errors.Join(err1, err2); err != nil {
		return PortRange{}, fmt.Errorf("%q: ports must be integers in 1024-65535", v)
	}
	r := PortRange{Min: minP, Max: maxP}
	if r.Pairs() < 1 {
		return PortRange{}, fmt.Errorf("%q holds no even/odd port pair", v)
	}
	return r, nil
}

// parsePrivateAddrPort accepts IP:port where IP is private (RFC 1918, ULA)
// or loopback. The control and ops APIs never bind to a public address.
func parsePrivateAddrPort(v string) (netip.AddrPort, error) {
	ap, err := netip.ParseAddrPort(v)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("%q is not IP:port", v)
	}
	ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	if ap.Port() == 0 {
		return netip.AddrPort{}, fmt.Errorf("%q: port must not be 0", v)
	}
	if a := ap.Addr(); !a.IsPrivate() && !a.IsLoopback() {
		return netip.AddrPort{}, fmt.Errorf("%s is not a private or loopback address", a)
	}
	return ap, nil
}

func parseSecret(v string) (core.Secret, error) {
	if len(v) < MinSecretLen {
		// Never echo the value.
		return "", fmt.Errorf("must be at least %d characters (got %d)", MinSecretLen, len(v))
	}
	for _, r := range v {
		if r <= ' ' || r > '~' {
			return "", errors.New("must be printable ASCII without spaces")
		}
	}
	return core.Secret(v), nil
}

func parseSecrets(v string) ([]core.Secret, error) {
	parts := splitList(v)
	if len(parts) == 0 {
		return nil, errors.New("must list at least one value")
	}
	if len(parts) > maxSecrets {
		return nil, fmt.Errorf("lists %d values; at most %d (current and next)", len(parts), maxSecrets)
	}
	out := make([]core.Secret, 0, len(parts))
	for i, p := range parts {
		s, err := parseSecret(p)
		if err != nil {
			return nil, fmt.Errorf("value %d %w", i+1, err)
		}
		out = append(out, s)
	}
	if len(out) == 2 && out[0] == out[1] {
		return nil, errors.New("the two values are identical")
	}
	return out, nil
}

// parseURL accepts an absolute URL with a host and one of schemes (their
// insecure variants too when insecure is set). Problems name the URL without
// its userinfo, query and fragment (shownURL): a refused URL may hold a
// credential or a token, and start-up errors end up in logs and tickets.
func parseURL(v string, insecure bool, schemes []string) (string, error) {
	shown := shownURL(v)
	if err := urlpolicy.Check(v); err != nil {
		if nc := (*urlpolicy.NonCanonicalError)(nil); errors.As(err, &nc) {
			// The value itself is not echoed: a refused URL may carry a token in its query.
			return "", fmt.Errorf("URL is not canonical: %w (ADR 0041)", err)
		}
		return "", fmt.Errorf("%q %w", shown, err)
	}
	u, _ := url.Parse(v)
	allowed := make([]string, 0, 2*len(schemes))
	for _, s := range schemes {
		allowed = append(allowed, s)
		if insecure {
			allowed = append(allowed, insecureOK[s])
		}
	}
	for _, s := range allowed {
		if u.Scheme == s {
			return v, nil
		}
	}
	return "", fmt.Errorf("%q: scheme must be one of %s", shown, strings.Join(allowed, ", "))
}

// shownURL is v as a start-up error may show it: without userinfo, query and
// fragment (urlpolicy.Redact), or "(unparseable)" when it is not a URL at all.
func shownURL(v string) string {
	if r := urlpolicy.Redact(v); r != "" {
		return r
	}
	return "(unparseable)"
}

// parseAWSAccountID accepts a 12-digit AWS account id.
func parseAWSAccountID(v string) (string, error) {
	if len(v) != 12 || strings.Trim(v, "0123456789") != "" {
		return "", fmt.Errorf("%q is not a 12-digit AWS account id", v)
	}
	return v, nil
}

func parseURLPrefixes(v string, insecure bool) ([]string, error) {
	parts := splitList(v)
	if len(parts) == 0 {
		return nil, errors.New("must list at least one prefix")
	}
	for _, p := range parts {
		if _, err := parseURL(p, insecure, []string{"https", "wss"}); err != nil {
			return nil, err
		}
		u, _ := url.Parse(p)
		// A prefix that ends inside the host ("https://cons") would also match
		// "https://consumer.evil"; require a path so the host is complete.
		if u.Path == "" {
			return nil, fmt.Errorf("%q must include a path after the host (at least \"/\")", shownURL(p))
		}
	}
	return parts, nil
}

func parseDir(v string) (string, error) {
	fi, err := os.Stat(v)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%q does not exist", v)
	}
	if err != nil {
		return "", fmt.Errorf("%q cannot be read", v)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%q is not a directory", v)
	}
	return v, nil
}

func parseLevel(v string) (slog.Level, error) {
	switch strings.ToLower(v) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("%q is not one of debug, info, warn, error", v)
}

// splitList splits a comma-separated list, trimming spaces and dropping
// empty items.
func splitList(v string) []string {
	var out []string
	for p := range strings.SplitSeq(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
