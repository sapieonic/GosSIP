package config

import (
	"fmt"
	"net"
	"strings"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/urlpolicy"
)

// Error lists every configuration problem found by Load.
type Error struct {
	// Problems, one per entry, each starting with the variable name.
	Problems []string
}

// Error joins the problems one per line.
func (e *Error) Error() string { return strings.Join(e.Problems, "\n") }

// loader accumulates problems while reading variables.
type loader struct {
	env      func(string) (string, bool)
	problems []string
}

func (l *loader) addf(name, format string, args ...any) {
	l.problems = append(l.problems, name+": "+fmt.Sprintf(format, args...))
}

// value returns the trimmed value of name, and whether it was set to a
// non-empty value.
func (l *loader) value(name string) (string, bool) {
	v, ok := l.env(name)
	v = strings.TrimSpace(v)
	return v, ok && v != ""
}

// read applies one variable: the set value (or, for a secret with a file variant, the
// content of the file named by name_FILE), else its default, else a "required" problem.
// It reports whether the variable was set explicitly.
func (l *loader) read(name string, v Var, file bool, parse func(string) error) bool {
	val, set := l.value(name)
	if file {
		if fval, fset, handled := l.readFileVariant(name); handled {
			if !fset {
				return false // the problem is reported
			}
			val, set = fval, true
		}
	}
	if !set {
		if v.Required {
			l.addf(name, "required but not set")
			return false
		}
		// A default naming another variable is resolved by the caller.
		if v.Default == "" || strings.HasPrefix(v.Default, Prefix) {
			return false
		}
		val = v.Default
	}
	if err := parse(val); err != nil {
		l.addf(name, "%v", err)
	}
	return set
}

// Load reads and validates the configuration through env (os.LookupEnv in
// production). On failure it returns an *Error listing every problem, one
// per line, each naming its variable. Secret values never appear in errors.
func Load(env func(string) (string, bool)) (Config, error) {
	l := &loader{env: env}
	cfg := Config{Consumers: map[core.ConsumerID]Consumer{}}

	for _, g := range globalVars {
		if g.parse == nil {
			continue
		}
		l.read(g.Name, g.Var, fileVariant(g.Name), func(v string) error { return g.parse(v, &cfg) })
	}
	l.readOTel(&cfg)
	ids := l.consumerIDs()
	for _, id := range ids {
		cfg.Consumers[id] = l.consumer(id, &cfg)
	}
	l.validate(&cfg, ids)

	if len(l.problems) > 0 {
		return Config{}, &Error{Problems: l.problems}
	}
	return cfg, nil
}

func (l *loader) consumerIDs() []core.ConsumerID {
	raw, set := l.value(varConsumers)
	if !set {
		l.addf(varConsumers, "required but not set")
		return nil
	}
	seen := map[core.ConsumerID]bool{}
	var ids []core.ConsumerID
	for _, p := range splitList(raw) {
		id := core.ConsumerID(p)
		switch {
		case !id.Valid():
			l.addf(varConsumers, "%q is not a valid consumer id (^[a-z][a-z0-9-]{1,31}$)", p)
		case seen[id]:
			l.addf(varConsumers, "%q is listed twice", p)
		default:
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 && len(l.problems) == 0 {
		l.addf(varConsumers, "lists no consumer")
	}
	return ids
}

func (l *loader) consumer(id core.ConsumerID, cfg *Config) Consumer {
	c := Consumer{ID: id}
	maxSet := false
	for _, cv := range consumerVars {
		set := l.read(ConsumerVarName(id, cv.suffix), cv.Var, fileVariant(cv.suffix), func(v string) error { return cv.parse(v, cfg, &c) })
		if cv.suffix == "MAX_CHANNELS" {
			maxSet = set
		}
	}
	if !maxSet {
		c.MaxChannels = cfg.GlobalChannels
	}
	return c
}

// validate checks rules that span several variables.
func (l *loader) validate(cfg *Config, ids []core.ConsumerID) {
	if a := cfg.ExternalIP; a.IsValid() && !cfg.AllowPrivateExternalIP {
		if why := nonPublicReason(a); why != "" {
			l.addf(Prefix+"EXTERNAL_IP", "%s is %s address, not a public one (set GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=true for local development only)", a, why)
		}
	}
	// The development-only relaxations of the address guards never apply to an edge
	// configured for production (a public external address without the private override).
	for _, dev := range []struct {
		name string
		set  bool
	}{
		{Prefix + "ALLOW_PRIVATE_TRUNK_HOSTS", cfg.AllowPrivateTrunkHosts},
		{Prefix + "ALLOW_LOOPBACK_CONSUMER_HOSTS", cfg.AllowLoopbackConsumerHosts},
		{Prefix + "ALLOW_INSECURE_URLS", cfg.AllowInsecureURLs},
	} {
		if dev.set && !cfg.AllowPrivateExternalIP {
			l.addf(dev.name, "development only; refused unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=true is also set")
		}
	}
	rtp := Prefix + "RTP_PORTS"
	if cfg.GlobalChannels > 0 && cfg.RTPPorts.Pairs() > 0 && cfg.RTPPorts.Pairs() < cfg.GlobalChannels {
		l.addf(rtp, "range holds %d port pairs, fewer than GOSSIP_GLOBAL_CHANNELS (%d)",
			cfg.RTPPorts.Pairs(), cfg.GlobalChannels)
	}
	// SIP over TCP may share a number with an RTP (UDP) port; SIP over UDP may not.
	if p := cfg.SIPPortUDP; p != 0 && cfg.RTPPorts.Pairs() > 0 && p >= cfg.RTPPorts.Min && p <= cfg.RTPPorts.Max {
		l.addf(Prefix+"SIP_UDP_PORT", "port %d lies inside GOSSIP_RTP_PORTS", p)
	}
	if cfg.ControlAddr.IsValid() && cfg.ControlAddr == cfg.OpsAddr {
		l.addf(Prefix+"OPS_ADDR", "must differ from GOSSIP_CONTROL_ADDR")
	}
	l.validateOTel(cfg)

	sumReserved := 0
	bucketOwner := map[string]string{} // recording bucket → expected owner account
	tokens := map[string]string{}      // secret value (token or callback secret) → variable that holds it
	if !cfg.AdminToken.IsZero() {
		tokens[cfg.AdminToken.Reveal()] = Prefix + "ADMIN_TOKEN"
	}
	for _, id := range ids {
		c := cfg.Consumers[id]
		sumReserved += c.ReservedChannels
		if c.ReservedChannels > c.MaxChannels {
			l.addf(ConsumerVarName(id, "RESERVED_CHANNELS"), "%d exceeds the consumer's MAX_CHANNELS (%d)",
				c.ReservedChannels, c.MaxChannels)
		}
		if cfg.GlobalChannels > 0 && c.MaxChannels > cfg.GlobalChannels {
			l.addf(ConsumerVarName(id, "MAX_CHANNELS"), "%d exceeds GOSSIP_GLOBAL_CHANNELS (%d)",
				c.MaxChannels, cfg.GlobalChannels)
		}
		tokVar := ConsumerVarName(id, "TOKENS")
		for _, t := range c.Tokens {
			if other, dup := tokens[t.Reveal()]; dup {
				l.addf(tokVar, "a token is also used by %s; tokens must be unique", other)
				continue
			}
			tokens[t.Reveal()] = tokVar
		}
		if c.RecordingBucket == "" && (c.RecordingPrefix != "" || c.RecordingRegion != "" || c.RecordingBucketOwner != "") {
			l.addf(ConsumerVarName(id, "RECORDING_BUCKET"), "required when RECORDING_PREFIX, RECORDING_REGION or RECORDING_BUCKET_OWNER is set")
		}
		if c.RecordingBucket == "" && c.RecordingBucketOwner != "" {
			l.addf(ConsumerVarName(id, "RECORDING_BUCKET_OWNER"), "set without RECORDING_BUCKET")
		}
		if c.RecordingBucket != "" {
			if prev, ok := bucketOwner[c.RecordingBucket]; ok && prev != c.RecordingBucketOwner {
				l.addf(ConsumerVarName(id, "RECORDING_BUCKET_OWNER"), "differs from the owner another consumer gives for the same bucket")
			}
			bucketOwner[c.RecordingBucket] = c.RecordingBucketOwner
		}
		if c.RecordingBucket != "" && c.RecordingRegion == "" {
			l.addf(ConsumerVarName(id, "RECORDING_REGION"), "required when RECORDING_BUCKET is set")
		}
	}
	// A callback secret is a signing key given to one consumer team: it must not
	// equal any token (which would hand that team a control or the admin token) or another
	// consumer's callback secret (which would let one consumer sign as the other). Checked
	// after every token is known, so the error names the callback variable. ADR 0041.
	for _, id := range ids {
		secVar := ConsumerVarName(id, "CALLBACK_SECRETS")
		for _, sec := range cfg.Consumers[id].CallbackSecrets {
			// guard:M51 — no secret value is held by two variables.
			if other, dup := tokens[sec.Reveal()]; dup {
				l.addf(secVar, "a secret is also used by %s; every secret value must be unique", other)
				continue
			}
			tokens[sec.Reveal()] = secVar
		}
	}
	l.validateSharedHosts(cfg, ids)
	if cfg.GlobalChannels > 0 && sumReserved > cfg.GlobalChannels {
		l.addf(Prefix+"CONSUMER_<ID>_RESERVED_CHANNELS", "sum of reservations (%d) exceeds GOSSIP_GLOBAL_CHANNELS (%d)",
			sumReserved, cfg.GlobalChannels)
	}
}

// validateSharedHosts refuses two consumers whose allowed URL prefixes name the same host
// and port (ADR 0041). The allowlist compares paths, but a server routes paths its own way:
// on a shared host, one consumer could be handed a URL that the server routes to the other
// consumer's endpoint, signed by the edge.
func (l *loader) validateSharedHosts(cfg *Config, ids []core.ConsumerID) {
	owner := map[string]string{} // host:port → variable of the consumer that lists it
	for _, id := range ids {
		v := ConsumerVarName(id, "ALLOWED_URL_PREFIXES")
		mine := map[string]bool{}
		for _, pre := range cfg.Consumers[id].AllowedURLPrefixes {
			host, port, ok := urlpolicy.Authority(pre)
			k := net.JoinHostPort(host, port)
			if !ok || mine[k] {
				continue
			}
			mine[k] = true
			if other, dup := owner[k]; dup {
				l.addf(v, "%s is also allowed for %s; consumers must not share a host and port", k, other)
				continue
			}
			owner[k] = v
		}
	}
}
