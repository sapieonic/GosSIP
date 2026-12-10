package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

func TestDIDPutOfferURL(t *testing.T) {
	w := newWP2(t, nil)
	var got []api.DidPutRequest
	w.edge.PutDIDFn = func(_ context.Context, n string, b api.DidPutRequest) (*api.Did, edge.Exchange, error) {
		got = append(got, b)
		return &api.Did{Number: n}, edge.Exchange{Method: "PUT", Path: "/v1/dids/" + n, Status: 201}, nil
	}
	res := w.post(t, "/dids", url.Values{"number": {"+918000000001"}, "trunk_id": {"sim"}, "fallback_clip_id": {"sorry"}})
	if res.Code != 200 || len(got) != 1 {
		t.Fatalf("POST /dids = %d, PUTs %d\n%s", res.Code, len(got), res.Body.String())
	}
	if *got[0].OfferUrl != "https://portal.test/gossip/offers" || got[0].TrunkId != "sim" || *got[0].FallbackClipId != "sorry" {
		t.Fatalf("body = %+v", got[0])
	}
	if dd := w.store.DesiredDIDs(); len(dd) != 1 || dd[0].Number != "+918000000001" {
		t.Fatalf("desired = %+v", dd)
	}
	if p := w.push.Pushed(); len(p) != 1 || p[0] != "did +918000000001" {
		t.Fatalf("pushed = %v", p)
	}
	// The path form, path-escaped.
	if res := w.post(t, "/dids/%2B918000000002", url.Values{"trunk_id": {"sim"}}); res.Code != 200 || len(got) != 2 {
		t.Fatalf("POST /dids/{n} = %d", res.Code)
	}
	// Validation stops a bad body; a bad number is refused even when skipping.
	if res := w.post(t, "/dids/%2B918000000003", url.Values{"trunk_id": {"bad id!"}}); res.Code != 422 || len(got) != 2 ||
		!strings.Contains(res.Body.String(), "trunk_id: ") {
		t.Fatalf("bad trunk id = %d\n%s", res.Code, res.Body.String())
	}
	if res := w.post(t, "/dids", url.Values{"number": {"918000000001"}, "trunk_id": {"sim"}, "skip_validation": {"on"}}); res.Code != 422 || len(got) != 2 {
		t.Fatalf("bad number = %d", res.Code)
	}
	if res := w.post(t, "/dids/%2B918000000003", url.Values{"trunk_id": {"bad id!"}, "skip_validation": {"on"}}); res.Code != 200 || len(got) != 3 {
		t.Fatalf("skip validation = %d", res.Code)
	}
}

func TestDIDEdgeErrorsVerbatim(t *testing.T) {
	for _, name := range errorFixtures(t) {
		w := newWP2(t, nil)
		body := readFixture(t, name)
		w.edge.PutDIDFn = func(_ context.Context, n string, _ api.DidPutRequest) (*api.Did, edge.Exchange, error) {
			x, err := failed("PUT", "/v1/dids/"+n, 409, body)
			return nil, x, err
		}
		w.edge.DeleteDIDFn = func(_ context.Context, n string) (edge.Exchange, error) {
			return failed("DELETE", "/v1/dids/"+n, 404, body)
		}
		res := w.post(t, "/dids/%2B918000000001", url.Values{"trunk_id": {"sim"}})
		if res.Code != 422 || len(w.store.DesiredDIDs()) != 0 {
			t.Fatalf("%s: put = %d", name, res.Code)
		}
		assertVerbatim(t, name+" put", res.Body.String(), body)
		assertVerbatim(t, name+" delete", w.post(t, "/dids/%2B918000000001/delete", nil).Body.String(), body)
	}
}

func TestDIDDelete(t *testing.T) {
	w := newWP2(t, nil)
	if err := w.store.PutDesiredDID(model.DesiredDID{Number: "+918000000001"}); err != nil {
		t.Fatal(err)
	}
	if res := w.post(t, "/dids/%2B918000000001/delete", nil); res.Code != 200 || len(w.store.DesiredDIDs()) != 0 {
		t.Fatalf("delete = %d", res.Code)
	}
	if res := w.post(t, "/dids/12/delete", nil); res.Code != 404 || w.edgeCalled("DeleteDID 12") {
		t.Fatalf("bad number = %d", res.Code)
	}
	if a := w.audit.Actions(); len(a) != 1 || a[0] != "did.delete" {
		t.Fatalf("audit = %v", a)
	}
}

func TestDIDPolicy(t *testing.T) {
	n := "+918000000001"
	for _, tc := range []struct {
		name string
		form url.Values
		want *model.DIDPolicy // nil: refused
	}{
		{"stream echo", url.Values{"action": {"stream"}, "mode": {"echo"}, "record": {"on"}, "max_duration_s": {"600"}, "reject_status": {"486"}},
			&model.DIDPolicy{Action: "stream", Mode: model.ModeEcho, Record: true, MaxDurationS: 600}},
		{"stream clip", url.Values{"action": {"stream"}, "mode": {"clip"}, "clip_id": {"hello-1"}},
			&model.DIDPolicy{Action: "stream", Mode: model.ModeClip, ClipID: "hello-1"}},
		{"stream browser drops clip", url.Values{"action": {"stream"}, "mode": {"browser"}, "clip_id": {"x"}},
			&model.DIDPolicy{Action: "stream", Mode: model.ModeBrowser}},
		{"reject 603", url.Values{"action": {"reject"}, "reject_status": {"603"}, "mode": {"echo"}, "record": {"on"}},
			&model.DIDPolicy{Action: "reject", RejectStatus: 603}},
		{"no answer", url.Values{"action": {"no_answer"}, "mode": {"echo"}}, &model.DIDPolicy{Action: "no_answer"}},
		{"invalid", url.Values{"action": {"invalid"}}, &model.DIDPolicy{Action: "invalid"}},
		{"reject 500", url.Values{"action": {"reject"}, "reject_status": {"500"}}, nil},
		{"unknown action", url.Values{"action": {"hang"}}, nil},
		{"unknown mode", url.Values{"action": {"stream"}, "mode": {"music"}}, nil},
		{"clip without id", url.Values{"action": {"stream"}, "mode": {"clip"}}, nil},
		{"duration too short", url.Values{"action": {"stream"}, "mode": {"echo"}, "max_duration_s": {"5"}}, nil},
		{"duration too long", url.Values{"action": {"stream"}, "mode": {"echo"}, "max_duration_s": {"14401"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWP2(t, nil)
			res := w.post(t, "/dids/%2B918000000001/policy", tc.form)
			p, ok := w.store.DIDPolicy(n)
			if tc.want == nil {
				if res.Code != 422 || ok || !strings.Contains(res.Body.String(), `data-testid="policy-errors"`) {
					t.Fatalf("refused policy: %d stored=%v", res.Code, ok)
				}
				return
			}
			if res.Code != 200 || !ok || p != *tc.want {
				t.Fatalf("policy = %d %+v %v, want %+v", res.Code, p, ok, *tc.want)
			}
			if len(w.edge.Calls()) != 1 || w.edge.Calls()[0] != "ListDIDs" {
				t.Fatalf("the policy called the edge: %v", w.edge.Calls())
			}
			if a := w.audit.Actions(); len(a) != 1 || a[0] != "did.policy" {
				t.Fatalf("audit = %v", a)
			}
		})
	}
}

func TestDIDsListWithPolicy(t *testing.T) {
	w := newWP2(t, nil)
	raw := readFixture(t, "did-list-response.json")
	var l api.DidList
	if err := json.Unmarshal(raw, &l); err != nil || len(l.Items) == 0 {
		t.Fatal(err)
	}
	w.edge.ListDIDsFn = func(context.Context) (*api.DidList, edge.Exchange, error) { return &l, edge.Exchange{Status: 200}, nil }
	n := l.Items[0].Number
	w.store.SetDIDPolicy(n, model.DIDPolicy{Action: "reject", RejectStatus: 486})
	if err := w.store.PutDesiredDID(model.DesiredDID{Number: "+918000000009"}); err != nil {
		t.Fatal(err)
	}
	body := w.get(t, "/dids").Body.String()
	for _, want := range []string{`data-testid="did-` + esc(n) + `"`, `data-testid="policy-` + esc(n) + `">reject 486`,
		`data-testid="did-&#43;918000000009"`, "not on the edge", "none (offers get reject 480)", `data-testid="offer-url">https://portal.test/gossip/offers<`} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}
	if strings.Contains(body, `data-testid="dev-inbound"`) {
		t.Error("dev form shown without the dev hook")
	}
}

// hookServer is a stand-in for gossip-simtrunk's loopback hook.
type hookServer struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []*http.Request
	body []string
}

func newHook(t *testing.T) *hookServer {
	t.Helper()
	h := &hookServer{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.reqs = append(h.reqs, r)
		h.body = append(h.body, string(b))
		h.mu.Unlock()
		if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
			w.WriteHeader(403)
			return
		}
		_, _ = io.WriteString(w, `{"call":"sim-call-1@127.0.0.2"}`)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func TestDevInbound(t *testing.T) {
	h := newHook(t)
	w := newWP2(t, func(d *Deps) { d.Cfg.InsecureDev, d.Cfg.DevSimtrunkHook = true, h.srv.URL })
	if body := w.get(t, "/dids").Body.String(); !strings.Contains(body, `data-testid="dev-inbound"`) || !strings.Contains(body, `value="&#43;919990009999"`) {
		t.Fatalf("no dev form:\n%s", body)
	}
	res := w.post(t, "/dev/inbound", url.Values{"to": {"+918000000001"}, "from": {"+919990009999"}, "bye_after_s": {"10"}, "dtmf": {"12#"}})
	if res.Code != 200 || !strings.Contains(res.Body.String(), `data-testid="dev-result">{&#34;call&#34;:&#34;sim-call-1@127.0.0.2&#34;}<`) {
		t.Fatalf("dev inbound = %d\n%s", res.Code, res.Body.String())
	}
	h.mu.Lock()
	if len(h.reqs) != 1 || h.reqs[0].Method != "POST" || h.reqs[0].URL.Path != "/dial" {
		t.Fatalf("hook requests = %d", len(h.reqs))
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(h.body[0]), &got); err != nil || got["to"] != "+918000000001" || got["from"] != "+919990009999" ||
		got["bye_after_s"] != float64(10) || got["dtmf"] != "12#" {
		t.Fatalf("hook body = %s", h.body[0])
	}
	h.mu.Unlock()
	if a := w.audit.Actions(); len(a) != 1 || a[0] != "dev.inbound" {
		t.Fatalf("audit = %v", a)
	}
	for _, bad := range []url.Values{
		{"to": {"8000"}}, {"to": {"+918000000001"}, "bye_after_s": {"9999"}}, {"to": {"+918000000001"}, "dtmf": {"12x"}},
		{"to": {"+918000000001"}, "from": {"anonymous"}},
	} {
		if res := w.post(t, "/dev/inbound", bad); res.Code != 422 {
			t.Errorf("%v = %d", bad, res.Code)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.reqs) != 1 {
		t.Fatalf("bad forms reached the hook: %d", len(h.reqs))
	}
}

// TestDevInboundLoopbackOnly: the dev route is 404 unless the hook is a loopback http URL
// and the portal is in INSECURE_DEV.
func TestDevInboundLoopbackOnly(t *testing.T) {
	for name, set := range map[string]func(*Deps){
		"no hook":         func(d *Deps) { d.Cfg.InsecureDev = true },
		"not dev":         func(d *Deps) { d.Cfg.DevSimtrunkHook = "http://127.0.0.1:8099" },
		"host name":       func(d *Deps) { d.Cfg.InsecureDev, d.Cfg.DevSimtrunkHook = true, "http://hook.invalid:8099" },
		"private address": func(d *Deps) { d.Cfg.InsecureDev, d.Cfg.DevSimtrunkHook = true, "http://10.0.0.1:8099" },
		"https":           func(d *Deps) { d.Cfg.InsecureDev, d.Cfg.DevSimtrunkHook = true, "https://127.0.0.1:8099" },
	} {
		w := newWP2(t, set)
		if res := w.post(t, "/dev/inbound", url.Values{"to": {"+918000000001"}}); res.Code != 404 {
			t.Errorf("%s: POST /dev/inbound = %d", name, res.Code)
		}
		if strings.Contains(w.get(t, "/dids").Body.String(), `data-testid="dev-inbound"`) {
			t.Errorf("%s: dev form shown", name)
		}
	}
}
