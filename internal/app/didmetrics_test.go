package app

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestDIDPutsAreCounted: every PUT /v1/dids/{number} is counted per consumer and result, so
// number enumeration (owned_by_other, trunk_not_found) shows up in metrics.
func TestDIDPutsAreCounted(t *testing.T) {
	a, err := New(testConfig(t), testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	trunk := `{"host":"127.0.0.1","port":5099,"transport":"udp","auth":{"mode":"ip"},` +
		`"number_format":"e164_plus","caller_id_header":"from","max_channels":2,"cps":1,"options":{"enabled":false}}`
	if code, body := do(t, http.MethodPut, a.ControlURL()+"/v1/trunks/t1", agencyTok, trunk); code != http.StatusCreated {
		t.Fatalf("PUT trunk %d %s", code, body)
	}
	if code, body := do(t, http.MethodPut, a.ControlURL()+"/v1/dids/+918047112233", agencyTok, `{"trunk_id":"t1"}`); code != http.StatusCreated {
		t.Fatalf("PUT DID %d %s", code, body)
	}
	_, metrics := do(t, http.MethodGet, a.OpsURL()+"/metrics", "", "")
	if want := `sip_did_puts_total{consumer="agency",result="created"} 1`; !strings.Contains(metrics, want) {
		t.Errorf("metrics lack %s", want)
	}
}
