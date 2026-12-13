package config

import (
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// Bounds of GOSSIP_SESSION_EXPIRES: RFC 4028's smallest Min-SE, and the largest Min-SE
// we retry with (ADR 0024).
const (
	MinSessionExpires = 90 * time.Second
	MaxSessionExpires = 7200 * time.Second
)

func parseSessionExpires(v string) (time.Duration, error) {
	d, err := parseDuration(v)
	if err != nil {
		return 0, err
	}
	if d < MinSessionExpires || d > MaxSessionExpires {
		return 0, fmt.Errorf("%s is out of range %ds-%ds", d, MinSessionExpires/time.Second, MaxSessionExpires/time.Second)
	}
	if d%time.Second != 0 {
		return 0, fmt.Errorf("%s is not a whole number of seconds", d)
	}
	return d, nil
}

// e164Prefix is the pattern of a trunk's allowed_prefixes item (api/schemas/common.json).
var e164Prefix = regexp.MustCompile(`^\+[0-9]{1,15}$`)

// parseE164Prefixes accepts a comma-separated list of E.164 prefixes; empty is nil.
func parseE164Prefixes(v string) ([]string, error) {
	parts := splitList(v)
	for _, p := range parts {
		if !e164Prefix.MatchString(p) {
			return nil, fmt.Errorf("%q is not '+' followed by 1 to 15 digits", p)
		}
	}
	return parts, nil
}

// ConsumerCAPool returns the system roots plus the PEM certificates in file, for the
// consumer egress client (callbacks, offers, media WebSockets). An empty file name returns
// nil, which means the system roots (Go reads them from the usual Linux bundle, or from
// SSL_CERT_FILE and SSL_CERT_DIR when those are set).
func ConsumerCAPool(file string) (*x509.CertPool, error) {
	if file == "" {
		return nil, nil
	}
	pemData, err := os.ReadFile(file) //nolint:gosec // the operator names the file
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, fmt.Errorf("cannot read %s: %w", file, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("%s holds no PEM certificate", file)
	}
	return pool, nil
}

// readFileVariant resolves name from name_FILE when that is set: it returns the trimmed
// file content and true, or reports a problem (both set, unreadable, empty) and returns
// false. ok is false and val empty when name_FILE is not set.
func (l *loader) readFileVariant(name string) (val string, set, handled bool) {
	file, fset := l.value(name + "_FILE")
	if !fset {
		return "", false, false
	}
	if _, direct := l.value(name); direct {
		l.addf(name, "set either %s or %s_FILE, not both", name, name)
		return "", false, true
	}
	b, err := os.ReadFile(file) //nolint:gosec // the operator names the file
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		l.addf(name+"_FILE", "cannot read %s: %v", file, err)
		return "", false, true
	}
	val = strings.TrimSpace(string(b))
	if val == "" {
		l.addf(name+"_FILE", "%s is empty", file)
		return "", false, true
	}
	return val, true, true
}

// TestPortalConsumer is the consumer id the manual test portal uses (ADR 0031).
const TestPortalConsumer core.ConsumerID = "testportal"

// Warnings returns the configuration choices that are valid but risky in production, one
// sentence each, for the start-up log: no edge-wide destination allowlist (toll fraud
// with a leaked token), with two or more consumers a consumer without reserved channels
// whose ceiling is the whole edge (it can starve the others), no cap on inbound calls that
// are not yet ACKed (spoofed INVITEs can hold the pool), a recording bucket without its
// expected owner account, a "testportal" consumer outside local development (ADR 0041;
// the staging edge that runs the portal shows it too, on purpose), and OTEL_* variables set
// while OTEL_ENABLED is not true (ADR 0032).
func (c Config) Warnings() []string {
	var out []string
	if w := c.OTel.otelWarning(); w != "" {
		out = append(out, w)
	}
	if len(c.AllowedDestinationPrefixes) == 0 {
		out = append(out, Prefix+"ALLOWED_DESTINATION_PREFIXES is empty: any destination may be dialled on a trunk without allowed_prefixes; set it (for example +91) to limit toll fraud with a leaked token")
	}
	if _, ok := c.Consumers[TestPortalConsumer]; ok && !c.AllowPrivateExternalIP {
		out = append(out, fmt.Sprintf("consumer %q is configured: the manual test portal belongs on a staging edge on test days only (docs/test-portal.md); remove it from %sCONSUMERS on a production edge", TestPortalConsumer, Prefix))
	}
	for _, id := range c.ConsumerIDs() {
		if cons := c.Consumers[id]; cons.RecordingBucket != "" && cons.RecordingBucketOwner == "" {
			out = append(out, fmt.Sprintf("%s is not set: uploads to %s do not name the account that must own the bucket, so a bucket of that name re-created in another account would receive recordings; set the 12-digit account id (docs/operations.md, IAM)",
				ConsumerVarName(id, "RECORDING_BUCKET_OWNER"), ConsumerVarName(id, "RECORDING_BUCKET")))
		}
	}
	if len(c.Consumers) >= 2 {
		for _, id := range c.ConsumerIDs() {
			cons := c.Consumers[id]
			if cons.ReservedChannels == 0 && cons.MaxChannels >= c.GlobalChannels {
				out = append(out, fmt.Sprintf("%s is 0 and %s equals %sGLOBAL_CHANNELS (%d): one consumer can take every channel and starve the others, and so can spoofed inbound INVITEs for its DIDs that are never ACKed (each holds a channel for up to 36 s, bounded only by GOSSIP_INBOUND_UNCONFIRMED_PER_TRUNK and _PER_CONSUMER); set a reservation or a lower ceiling (docs/operations.md, \"Channel quotas\")",
					ConsumerVarName(id, "RESERVED_CHANNELS"), ConsumerVarName(id, "MAX_CHANNELS"), Prefix, c.GlobalChannels))
			}
		}
	}
	if len(c.Consumers) >= 2 {
		for _, id := range c.ConsumerIDs() {
			if len(c.Consumers[id].DIDPrefixes) == 0 {
				out = append(out, fmt.Sprintf("%s is empty: after a restart another consumer can claim this consumer's numbers before it re-pushes them and take their inbound calls; set the number ranges the consumer owns (ADR 0039)",
					ConsumerVarName(id, "DID_PREFIXES")))
			}
		}
	}
	if c.InboundUnconfirmedPerTrunk == 0 && c.InboundUnconfirmedPerConsumer == 0 {
		out = append(out, Prefix+"INBOUND_UNCONFIRMED_PER_TRUNK and "+Prefix+"INBOUND_UNCONFIRMED_PER_CONSUMER are 0: INVITEs from a spoofed trunk address that are never ACKed can hold every channel of the edge for up to 36 s each (ADR 0038)")
	}
	return out
}
