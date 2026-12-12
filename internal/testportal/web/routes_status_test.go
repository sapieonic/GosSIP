package web

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/repush"
)

func TestStatusPage(t *testing.T) {
	w := newWP2(t, nil)
	w.edge.HealthFn = func(context.Context) (*api.Health, edge.Exchange, error) {
		h := edge.FakeHealth()
		h.Trunks = &[]api.TrunkHealth{{Id: "sim", Consumer: "testportal", State: "up", RegistrationState: "registered", ActiveChannels: 1}}
		return h, edge.Exchange{Status: 200}, nil
	}
	w.edge.ReadyzFn = func(context.Context) (int, []byte, error) {
		return 503, []byte(`{"status":"not_ready","checks":{"sip":"<fail>"}}`), nil
	}
	w.edge.MetricsFn = func(context.Context) (*edge.MetricsSnapshot, error) { return readMetricsText(t), nil }
	w.push.SetStatus(repush.Status{BootID: "boot_B", Version: "0.1.0", LastSynced: "boot_A", LastPushError: "DID +918000000001: url_not_allowed",
		History: []repush.BootSeen{{BootID: "boot_B", FirstSeen: testNow, PushError: "DID +918000000001: url_not_allowed"}, {BootID: "boot_A", PushOK: true}}})
	res := w.get(t, "/")
	body := res.Body.String()
	for _, want := range []string{
		Banner, `data-testid="health-status">ok<`, edge.FakeBootID, "sim", "registered",
		`data-testid="readyz-status">503<`, "&lt;fail&gt;",
		"sip_calls_active", "direction=outbound", // the portal's own consumer only
		"sip_trunk_up", "trunk=sim", "sip_limit_refusals_total", "limit=consumer_cps",
		"Not enough scrapes yet", "code=486 direction=outbound trunk=sim",
		`data-testid="sync-last">boot_A<`, "failed: DID &#43;918000000001: url_not_allowed", "boot_B",
		"GOSSIP_CONSUMER_TESTPORTAL_CALLBACK_URL=https://portal.test/gossip/callbacks",
		"GOSSIP_CONSUMER_TESTPORTAL_INBOUND_OFFER_URL=https://portal.test/gossip/offers",
		"GOSSIP_CONSUMER_TESTPORTAL_ALLOWED_URL_PREFIXES=https://portal.test/gossip/,wss://portal.test/gossip/media/",
		`data-testid="prefixes">&#43;91<`, `hx-trigger="every 5s"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("status page lacks %q", want)
		}
	}
	if res.Code != 200 || strings.Contains(body, "agency") || strings.Contains(body, "vobiz-mumbai-1") {
		t.Fatalf("status = %d, or another consumer's series shown:\n%s", res.Code, body)
	}
	p := w.get(t, "/partials/status")
	if p.Code != 200 || strings.Contains(p.Body.String(), "<html") || !strings.Contains(p.Body.String(), `id="status"`) ||
		!strings.Contains(p.Body.String(), "sip_calls_active") {
		t.Fatalf("partial = %d\n%s", p.Code, p.Body.String())
	}
}

func TestStatusRecentFinalResponses(t *testing.T) {
	var he *historyEdge
	w := newWP2(t, func(d *Deps) {
		he = &historyEdge{Fake: d.Edge.(*edge.Fake)}
		d.Edge = he
	})
	old := readMetricsText(t)
	old.At = testNow.Add(-70 * time.Second)
	cur := readMetricsText(t)
	for i, s := range cur.FinalResponses {
		if s.Labels["code"] == "200" && s.Labels["consumer"] == "testportal" {
			cur.FinalResponses[i].Value += 4
		}
	}
	he.hist = []edge.MetricsSnapshot{*old, *cur}
	w.edge.MetricsFn = func(context.Context) (*edge.MetricsSnapshot, error) { return cur, nil }
	body := w.get(t, "/partials/status").Body.String()
	if !strings.Contains(body, `data-testid="recent-final"`) || !strings.Contains(body, "<td>code=200 direction=outbound trunk=sim</td><td>4</td>") {
		t.Fatalf("no recent final responses:\n%s", body)
	}
}

func TestStatusEdgeDownAndNoOps(t *testing.T) {
	w := newWP2(t, func(d *Deps) { d.Cfg.EdgeOpsURL = "" })
	w.edge.HealthFn = func(context.Context) (*api.Health, edge.Exchange, error) {
		return nil, edge.Exchange{Method: "GET", Path: "/v1/health", TransportError: "dial tcp 10.0.1.20:8080: connection refused"}, errors.New("down")
	}
	res := w.get(t, "/")
	body := res.Body.String()
	if res.Code != 200 || !strings.Contains(body, "connection refused") || !strings.Contains(body, "No ops URL configured") {
		t.Fatalf("status = %d\n%s", res.Code, body)
	}
	if w.edgeCalled("Readyz") || w.edgeCalled("Metrics") {
		t.Fatalf("ops called without an ops URL: %v", w.edge.Calls())
	}
}

// TestEdgeAnswerPartialsIdentical keeps the copies of the edge answer partial in step.
func TestEdgeAnswerPartialsIdentical(t *testing.T) {
	want, err := fs.ReadFile(files, "templates/status/edgeanswer.partial.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, area := range []string{"trunks", "dids", "admin", "recordings"} {
		got, err := fs.ReadFile(files, "templates/"+area+"/edgeanswer.partial.html")
		if err != nil || string(got) != string(want) {
			t.Errorf("templates/%s/edgeanswer.partial.html differs from the status copy (%v)", area, err)
		}
	}
}

func TestWP2PagesRender(t *testing.T) {
	w := newWP2(t, func(d *Deps) { d.Cfg.AllowDrain, d.Cfg.AdminToken = true, "admin-token-0123456789abcdef0123456789" })
	for _, p := range []string{"/", "/trunks", "/trunks/new", "/trunks/new?template=vobiz-digest", "/dids", "/admin", "/admin/drain", "/recordings"} {
		res := w.get(t, p)
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), Banner) {
			t.Errorf("GET %s = %d\n%s", p, res.Code, res.Body.String())
		}
		if strings.Contains(res.Body.String(), "style=") || strings.Contains(res.Body.String(), "<script>") {
			t.Errorf("GET %s has an inline style or script", p)
		}
	}
}
