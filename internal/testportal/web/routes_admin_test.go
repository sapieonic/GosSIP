package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/edge"
)

const adminToken = "admin-token-0123456789abcdef0123456789"

func TestAdminPage(t *testing.T) {
	w := newWP2(t, nil)
	body := w.get(t, "/admin").Body.String()
	if !strings.Contains(body, `data-testid="no-admin"`) || !strings.Contains(body, `data-testid="quotas-note"`) || strings.Contains(body, "drain-link") {
		t.Fatalf("admin without token:\n%s", body)
	}

	w = newWP2(t, func(d *Deps) { d.Cfg.AdminToken = adminToken })
	raw := readFixture(t, "health-response-consumer.json")
	w.edge.AdminHealthFn = func(context.Context) (*api.Health, edge.Exchange, error) {
		var h api.Health
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatal(err)
		}
		return &h, edge.Exchange{Status: 200}, nil
	}
	w.edge.MetricsFn = func(context.Context) (*edge.MetricsSnapshot, error) { return readMetricsText(t), nil }
	body = w.get(t, "/admin").Body.String()
	for _, want := range []string{
		`data-testid="admin-trunks"`, "<td>agency</td><td>plivo-backup</td><td>down</td>", "vobiz-mumbai-1",
		`data-testid="admin-metrics"`, "<td>agency</td>", "limit=trunk_channels: 11", "<td>3</td><td>120</td>",
		"<td>testportal</td>", "direction=outbound: 2", "not available from the API",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}
	if strings.Contains(body, "drain-link") {
		t.Error("drain link without ALLOW_DRAIN")
	}
}

// TestDrainNeedsFlagAndToken: both drain routes are 404 unless ALLOW_DRAIN and an admin
// token are configured.
func TestDrainNeedsFlagAndToken(t *testing.T) {
	for name, set := range map[string]func(*Deps){
		"neither":       nil,
		"flag only":     func(d *Deps) { d.Cfg.AllowDrain = true },
		"token only":    func(d *Deps) { d.Cfg.AdminToken = adminToken },
		"both disabled": func(d *Deps) { d.Cfg.AllowDrain = false; d.Cfg.AdminToken = "" },
	} {
		w := newWP2(t, set)
		w.edge.DrainFn = func(context.Context, api.DrainRequest) (*api.DrainStatus, edge.Exchange, error) {
			return &api.DrainStatus{}, edge.Exchange{Status: 202}, nil
		}
		if res := w.get(t, "/admin/drain"); res.Code != http.StatusNotFound {
			t.Errorf("%s: GET /admin/drain = %d", name, res.Code)
		}
		if res := w.post(t, "/admin/drain", url.Values{"confirm": {"drain"}}); res.Code != http.StatusNotFound {
			t.Errorf("%s: POST /admin/drain = %d", name, res.Code)
		}
		if w.edgeCalled("Drain") {
			t.Errorf("%s: drained", name)
		}
	}
}

func TestDrainConfirmAndPost(t *testing.T) {
	w := newWP2(t, func(d *Deps) { d.Cfg.AllowDrain, d.Cfg.AdminToken = true, adminToken })
	var got []api.DrainRequest
	resp := readFixture(t, "admin-drain-response.json")
	w.edge.DrainFn = func(_ context.Context, req api.DrainRequest) (*api.DrainStatus, edge.Exchange, error) {
		got = append(got, req)
		var st api.DrainStatus
		if err := json.Unmarshal(resp, &st); err != nil {
			t.Fatal(err)
		}
		return &st, edge.Exchange{Method: "POST", Path: "/v1/admin/drain", Status: 202, RespBody: resp}, nil
	}
	if res := w.get(t, "/admin/drain"); res.Code != 200 || !strings.Contains(res.Body.String(), `data-testid="drain-form"`) {
		t.Fatalf("confirm page = %d", res.Code)
	}
	if !strings.Contains(w.get(t, "/admin").Body.String(), `data-testid="drain-link"`) {
		t.Fatal("no drain link")
	}
	for _, bad := range []url.Values{{}, {"confirm": {"Drain"}}, {"confirm": {"drain"}, "deadline_s": {"soon"}}} {
		if res := w.post(t, "/admin/drain", bad); res.Code != 422 || len(got) != 0 {
			t.Fatalf("%v = %d", bad, res.Code)
		}
	}
	res := w.post(t, "/admin/drain", url.Values{"confirm": {"drain"}, "deadline_s": {"60"}})
	if res.Code != 200 || len(got) != 1 || *got[0].DeadlineS != 60 || !strings.Contains(res.Body.String(), "<dt>active calls</dt><dd>37</dd>") {
		t.Fatalf("drain = %d %v\n%s", res.Code, got, res.Body.String())
	}
	if a := w.audit.Lines(); len(a) != 1 || a[0].Action != "admin.drain" || a[0].Attrs[0].Value.String() != "202" {
		t.Fatalf("audit = %+v", a)
	}
	for _, name := range errorFixtures(t) {
		body := readFixture(t, name)
		w.edge.DrainFn = func(context.Context, api.DrainRequest) (*api.DrainStatus, edge.Exchange, error) {
			x, err := failed("POST", "/v1/admin/drain", 401, body)
			return nil, x, err
		}
		assertVerbatim(t, name+" drain", w.post(t, "/admin/drain", url.Values{"confirm": {"drain"}}).Body.String(), body)
	}
}
