package config

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestEveryDefaultEqualsUnset: for every variable with a documented default, setting it
// explicitly to that default gives the same configuration as leaving it unset, so the
// documentation and the code cannot drift apart.
func TestEveryDefaultEqualsUnset(t *testing.T) {
	base, err := load(t, baseEnv())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range Describe() {
		if v.Default == "" || v.Required || strings.HasPrefix(v.Default, Prefix) {
			continue // no default, or one that names another variable
		}
		name := strings.ReplaceAll(v.Name, "<ID>", "AGENCY")
		t.Run(name, func(t *testing.T) {
			env := baseEnv()
			if _, set := env[name]; set {
				t.Skip("set by the base environment")
			}
			env[name] = v.Default
			got, err := load(t, env)
			if err != nil {
				t.Fatalf("default %q refused: %v", v.Default, err)
			}
			// An OTEL_* variable set while OTEL_ENABLED is off draws a start-up warning,
			// whatever its value; the configuration is otherwise the same.
			got.OTel.setWhileDisabled = nil
			if !reflect.DeepEqual(got, base) {
				t.Errorf("explicit default %q differs from unset", v.Default)
			}
		})
	}
}

var atMost = regexp.MustCompile(`at most (\d+[a-z]+)`)

// TestDurationBoundaries: every duration variable takes plain seconds or a Go duration,
// refuses a negative value, refuses zero unless documented ("0 disables"), and its
// documented maximum is inclusive: the maximum loads, one nanosecond more is refused
// with the variable named.
func TestDurationBoundaries(t *testing.T) {
	n := 0
	for _, v := range Describe() {
		if !strings.Contains(v.Description, "duration or seconds") {
			continue
		}
		n++
		name := v.Name
		t.Run(name, func(t *testing.T) {
			try := func(val string) *Error {
				env := baseEnv()
				env[name] = val
				_, err := load(t, env)
				if err != nil && !strings.Contains(err.Error(), name) {
					t.Errorf("%s=%s refused without naming the variable: %v", name, val, err)
				}
				return err
			}
			if err := try("-1s"); err == nil {
				t.Error("negative duration accepted")
			}
			zeroOK := strings.Contains(v.Description, "0 disables")
			if err := try("0"); (err == nil) != zeroOK {
				t.Errorf("zero accepted=%v, documented %v", err == nil, zeroOK)
			}
			if err := try("7"); err != nil {
				t.Errorf("plain seconds refused: %v", err)
			}
			if err := try("1.5s"); err != nil {
				t.Errorf("fractional Go duration refused: %v", err)
			}
			if err := try("soon"); err == nil {
				t.Error("garbage accepted")
			}
			m := atMost.FindStringSubmatch(v.Description)
			if m == nil {
				return
			}
			limit, err := time.ParseDuration(m[1])
			if err != nil {
				t.Fatal(err)
			}
			if err := try(limit.String()); err != nil {
				t.Errorf("documented maximum %s refused: %v", limit, err)
			}
			if err := try((limit + time.Nanosecond).String()); err == nil {
				t.Errorf("%s (one nanosecond over the maximum) accepted", limit+time.Nanosecond)
			}
		})
	}
	if n < 10 {
		t.Fatalf("only %d duration variables found", n)
	}
}

// TestIntegerBoundaries: counts must be at least 1; the largest documented port is
// accepted and one more refused.
func TestIntegerBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ok, bad  []string
		consumer bool
	}{
		{name: "GOSSIP_SIP_TCP_MAX_CONNS_PER_IP", ok: []string{"1"}, bad: []string{"0", "-1", "1.5"}},
		{name: "GOSSIP_SIP_TCP_MAX_CONNS", ok: []string{"1"}, bad: []string{"0"}},
		{name: "GOSSIP_ENDED_CALLS_PER_CONSUMER", ok: []string{"1"}, bad: []string{"0"}},
		{name: "GOSSIP_IDEMPOTENCY_KEYS_PER_CONSUMER", ok: []string{"1"}, bad: []string{"0"}},
		{name: "GOSSIP_SIP_UDP_PORT", ok: []string{"1", "65535"}, bad: []string{"0", "65536"}},
		{name: "GOSSIP_SIP_TCP_PORT", ok: []string{"1", "65535"}, bad: []string{"0", "65536"}},
		{name: "GOSSIP_GLOBAL_CHANNELS", ok: []string{"5000"}, bad: []string{"0", "5001"}}, // 10000-19999 holds 5000 pairs
		// Two HTTP servers at their cap stay within half of the 65536 descriptors the
		// process shares with RTP and SIP TCP (review nit 8).
		{name: "GOSSIP_HTTP_MAX_CONNS", ok: []string{"1", "16384"}, bad: []string{"0", "16385", "100000"}},
		{name: "GOSSIP_HTTP_MAX_CONNS_PER_IP", ok: []string{"1", "16384"}, bad: []string{"0", "16385"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, v := range tc.ok {
				env := baseEnv()
				env[tc.name] = v
				if _, err := load(t, env); err != nil {
					t.Errorf("%s=%s refused: %v", tc.name, v, err)
				}
			}
			for _, v := range tc.bad {
				env := baseEnv()
				env[tc.name] = v
				if _, err := load(t, env); err == nil || !strings.Contains(err.Error(), tc.name) {
					t.Errorf("%s=%s: %v", tc.name, v, err)
				}
			}
		})
	}
}

// TestEveryDurationHasDocumentedMaximum: no duration variable is open-ended; each says
// "at most …", which TestDurationBoundaries then enforces (audit DOS-5).
func TestEveryDurationHasDocumentedMaximum(t *testing.T) {
	for _, v := range Describe() {
		if strings.Contains(v.Description, "duration or seconds") && atMost.FindStringSubmatch(v.Description) == nil {
			t.Errorf("%s has no documented maximum", v.Name)
		}
	}
}
