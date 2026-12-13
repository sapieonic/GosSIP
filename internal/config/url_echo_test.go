package config

import (
	"strings"
	"testing"
)

// A consumer URL refused at start-up is named without its userinfo, query or fragment:
// those are where a credential or token sits, and the error goes to the container log
// and into tickets (as OTEL_EXPORTER_OTLP_ENDPOINT does, ADR 0040).
func TestURLErrorsDoNotEchoCredentials(t *testing.T) {
	for name, val := range map[string]string{
		"GOSSIP_CONSUMER_AGENCY_CALLBACK_URL":         "https://svc:S3cretPassw0rdX@agency.internal/cb?token=QTOKEN1",
		"GOSSIP_CONSUMER_AGENCY_INBOUND_OFFER_URL":    "ftp://agency.internal/offer?token=QTOKEN2",
		"GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES": "https://agency.internal?token=QTOKEN3",
	} {
		env := baseEnv()
		env[name] = val
		_, cerr := load(t, env)
		if cerr == nil {
			t.Fatalf("%s accepted", name)
		}
		msg := cerr.Error()
		for _, s := range []string{"S3cretPassw0rdX", "svc:", "QTOKEN1", "QTOKEN2", "QTOKEN3"} {
			if strings.Contains(msg, s) {
				t.Errorf("%s: start-up error echoes %q: %s", name, s, msg)
			}
		}
		if !strings.Contains(msg, name) {
			t.Errorf("%s: error does not name the variable: %s", name, msg)
		}
	}
}
