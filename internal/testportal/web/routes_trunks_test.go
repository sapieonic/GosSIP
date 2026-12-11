package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
	"github.com/sapieonic/gossip/internal/testportal/repush"
)

const trunkPassword = "trunk-secret-pw-0123456789"

// digestForm is a valid digest trunk form.
func digestForm() url.Values {
	return url.Values{
		"host": {"sip.example.net"}, "port": {"5060"}, "transport": {"udp"},
		"auth_mode": {"digest"}, "auth_username": {"acct"}, "auth_password": {trunkPassword}, "auth_realm": {"sip.example.net"},
		"register_enabled": {"on"}, "register_expires_s": {"3600"}, "register_contact_user": {"918045671234"},
		"number_format": {"e164_plus"}, "country_code": {"91"}, "caller_id_header": {"p_asserted_identity"},
		"allowed_prefixes": {"+91, +44"}, "allowed_caller_ids": {"+918045"}, "inbound_source_cidrs": {"203.0.113.10/32"},
		"max_channels": {"4"}, "cps": {"1.5"}, "codecs": {"pcma,pcmu"},
		"options_enabled": {"true"}, "options_interval_s": {"30"},
	}
}

func scriptPutTrunk(w *wp2, got *[]api.TrunkPutRequest) {
	w.edge.PutTrunkFn = func(_ context.Context, id string, b api.TrunkPutRequest) (*api.Trunk, edge.Exchange, error) {
		*got = append(*got, b)
		return &api.Trunk{Id: id}, edge.Exchange{Method: "PUT", Path: "/v1/trunks/" + id, Status: 201,
			RespBody: model.Redact(readFixtureNoT("trunk-put-response.json"))}, nil
	}
}

func TestTrunkPutOK(t *testing.T) {
	w := newWP2(t, nil)
	var got []api.TrunkPutRequest
	scriptPutTrunk(w, &got)
	f := digestForm()
	f.Set("id", "vobiz-1")
	res := w.post(t, "/trunks", f)
	body := res.Body.String()
	if res.Code != 200 || !strings.Contains(body, `data-testid="saved"`) || !strings.Contains(body, "HTTP 201") {
		t.Fatalf("POST /trunks = %d\n%s", res.Code, body)
	}
	if len(got) != 1 {
		t.Fatalf("PUTs = %d", len(got))
	}
	b := got[0]
	if b.Host != "sip.example.net" || *b.Port != 5060 || b.Auth.Password == nil || *b.Auth.Password != trunkPassword ||
		*b.Auth.Username != "acct" || !b.Register.Enabled || *b.Register.ExpiresS != 3600 || b.Cps != 1.5 ||
		!slices.Equal(*b.AllowedPrefixes, []string{"+91", "+44"}) || len(*b.Codecs) != 2 || !*b.Options.Enabled || *b.Options.IntervalS != 30 {
		t.Fatalf("body = %+v", b)
	}
	if p := w.push.Pushed(); !slices.Equal(p, []string{"trunk vobiz-1"}) {
		t.Fatalf("not pushed through the pusher: %v", p)
	}
	dt, ok := w.s.desiredTrunk("vobiz-1")
	if !ok || dt.NeedsPassword || *dt.Body.Auth.Password != trunkPassword {
		t.Fatalf("desired = %+v %v", dt, ok)
	}
	if strings.Contains(body, trunkPassword) {
		t.Fatal("password rendered back")
	}
	if a := w.audit.Lines(); len(a) != 1 || a[0].Action != "trunk.put" || a[0].Attrs[0].Value.String() != "vobiz-1" || a[0].Attrs[1].Value.String() != "201" {
		t.Fatalf("audit = %+v", a)
	}

	// The edit form never shows the password, and an empty password keeps the held one.
	ed := w.get(t, "/trunks/vobiz-1/edit").Body.String()
	if strings.Contains(ed, trunkPassword) || !strings.Contains(ed, "leave empty to keep it") || !strings.Contains(ed, `value="acct"`) {
		t.Fatalf("edit form:\n%s", ed)
	}
	f = digestForm()
	f.Del("auth_password")
	f.Set("host", "sip2.example.net")
	if res := w.post(t, "/trunks/vobiz-1", f); res.Code != 200 || strings.Contains(res.Body.String(), trunkPassword) {
		t.Fatalf("second put = %d", res.Code)
	}
	if len(got) != 2 || got[1].Auth.Password == nil || *got[1].Auth.Password != trunkPassword || got[1].Host != "sip2.example.net" {
		t.Fatalf("second PUT body = %+v", got[1])
	}
	// The list shows the trunk as desired.
	if l := w.get(t, "/trunks").Body.String(); !strings.Contains(l, `data-testid="trunk-vobiz-1"`) || !strings.Contains(l, "desired") || strings.Contains(l, trunkPassword) {
		t.Fatalf("list:\n%s", l)
	}
}

func readFixtureNoT(name string) []byte {
	b, err := readFixtureRaw(name)
	if err != nil {
		panic(err)
	}
	return b
}

func TestTrunkPutValidationStops(t *testing.T) {
	w := newWP2(t, nil)
	var got []api.TrunkPutRequest
	scriptPutTrunk(w, &got)
	f := digestForm()
	f.Set("host", "")
	f.Set("auth_password", "")
	f.Set("max_channels", "lots")
	f.Set("country_code", "0")
	res := w.post(t, "/trunks/vobiz-1", f)
	body := res.Body.String()
	if res.Code != http.StatusUnprocessableEntity || len(got) != 0 || w.edgeCalled("PutTrunk") {
		t.Fatalf("status %d, PUTs %d", res.Code, len(got))
	}
	for _, want := range []string{`data-testid="field-errors"`, "max_channels: not a whole number"} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}
	// Parse problems come first; once fixed, the schema problems are listed per field.
	f.Set("max_channels", "4")
	body = w.post(t, "/trunks/vobiz-1", f).Body.String()
	for _, want := range []string{"host: minLength", "country_code: ", "auth: missing propert"} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}
	if len(got) != 0 {
		t.Fatal("sent despite errors")
	}
	if a := w.audit.Actions(); len(a) != 0 {
		t.Fatalf("audit for an unsent trunk: %v", a)
	}
	// A bad id is refused even with "skip local validation".
	f = digestForm()
	f.Set("id", "bad id!")
	f.Set("skip_validation", "on")
	if res := w.post(t, "/trunks", f); res.Code != http.StatusUnprocessableEntity || len(got) != 0 {
		t.Fatalf("bad id = %d", res.Code)
	}
}

func TestTrunkPutSkipValidation(t *testing.T) {
	w := newWP2(t, nil)
	body := readFixture(t, "error-invalid_request.json")
	w.edge.PutTrunkFn = func(_ context.Context, id string, _ api.TrunkPutRequest) (*api.Trunk, edge.Exchange, error) {
		x, err := failed("PUT", "/v1/trunks/"+id, 400, body)
		return nil, x, err
	}
	f := digestForm()
	f.Set("host", "")
	f.Set("skip_validation", "on")
	res := w.post(t, "/trunks/t1", f)
	if res.Code != http.StatusUnprocessableEntity || !w.edgeCalled("PutTrunk t1") {
		t.Fatalf("skip validation = %d %v", res.Code, w.edge.Calls())
	}
	assertVerbatim(t, "invalid_request", res.Body.String(), body)
	if _, ok := w.s.desiredTrunk("t1"); ok {
		t.Fatal("a refused trunk was kept as desired")
	}
	if a := w.audit.Lines(); len(a) != 1 || a[0].Attrs[1].Value.String() != "invalid_request" {
		t.Fatalf("audit = %+v", a)
	}
}

func TestTrunkNewFromTemplates(t *testing.T) {
	w := newWP2(t, nil)
	if len(exampleTrunkTemplates()) < 3 || slices.Contains(w.s.trunkTemplates(), SimTrunkTemplate) {
		t.Fatalf("templates = %v", w.s.trunkTemplates())
	}
	if res := w.get(t, "/trunks/new?template="+SimTrunkTemplate); res.Code != 404 {
		t.Fatalf("simulated trunk template without INSECURE_DEV = %d", res.Code)
	}
	for _, name := range exampleTrunkTemplates() {
		raw, err := readFixtureRawTrunk(name)
		if err != nil {
			t.Fatal(err)
		}
		var b api.TrunkPutRequest
		if err := json.Unmarshal(raw, &b); err != nil {
			t.Fatal(err)
		}
		res := w.get(t, "/trunks/new?template="+name)
		body := res.Body.String()
		if res.Code != 200 || !strings.Contains(body, `value="`+esc(b.Host)+`"`) || !strings.Contains(body, "from "+name) {
			t.Fatalf("%s = %d\n%s", name, res.Code, body)
		}
		if b.Auth.Password != nil && strings.Contains(body, *b.Auth.Password) {
			t.Fatalf("%s: the template's password is rendered", name)
		}
	}
	if res := w.get(t, "/trunks/new?template=../../etc/passwd"); res.Code != 404 {
		t.Fatalf("unknown template = %d", res.Code)
	}
}

// TestSimTrunkTemplateDevOnly: with INSECURE_DEV the trunk pages offer the simulated
// trunk of the dev stack (127.0.0.2:5070, IP auth), and its body passes validation.
func TestSimTrunkTemplateDevOnly(t *testing.T) {
	w := newWP2(t, func(d *Deps) { d.Cfg.InsecureDev = true })
	if res := w.get(t, "/trunks"); !strings.Contains(res.Body.String(), "/trunks/new?template="+SimTrunkTemplate) {
		t.Fatalf("/trunks lacks the simulated trunk template:\n%s", res.Body)
	}
	res := w.get(t, "/trunks/new?template="+SimTrunkTemplate)
	body := res.Body.String()
	for _, want := range []string{`value="127.0.0.2"`, `value="5070"`, `127.0.0.2/32`, `<option selected>ip</option>`,
		`<option selected>e164_plus</option>`, `<option selected>from</option>`, `&#43;91`} {
		if res.Code != 200 || !strings.Contains(body, want) {
			t.Fatalf("simulated trunk form = %d, lacks %s\n%s", res.Code, want, body)
		}
	}
	raw, err := w.s.trunkTemplate(SimTrunkTemplate)
	if err != nil {
		t.Fatal(err)
	}
	var b api.TrunkPutRequest
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	if errs := edge.ValidateTrunk(b); len(errs) != 0 {
		t.Fatalf("simulated trunk template is not valid: %+v", errs)
	}
}

func TestTrunkEditFromEdge(t *testing.T) {
	w := newWP2(t, nil)
	raw := readFixture(t, "trunk-list-response.json")
	w.edge.ListTrunksFn = func(context.Context) (*api.TrunkList, edge.Exchange, error) {
		var l api.TrunkList
		if err := json.Unmarshal(raw, &l); err != nil {
			t.Fatal(err)
		}
		return &l, edge.Exchange{Status: 200}, nil
	}
	var l api.TrunkList
	if err := json.Unmarshal(raw, &l); err != nil || len(l.Items) == 0 {
		t.Fatal(err)
	}
	id := l.Items[0].Id
	res := w.get(t, "/trunks/"+id+"/edit")
	if res.Code != 200 || !strings.Contains(res.Body.String(), `value="`+esc(l.Items[0].Host)+`"`) {
		t.Fatalf("edit = %d\n%s", res.Code, res.Body.String())
	}
	if res := w.get(t, "/trunks/nope/edit"); res.Code != 404 {
		t.Fatalf("unknown trunk = %d", res.Code)
	}
	list := w.get(t, "/trunks").Body.String()
	if !strings.Contains(list, `data-testid="trunk-`+id+`"`) || !strings.Contains(list, string(l.Items[0].State)) {
		t.Fatalf("list:\n%s", list)
	}
}

func TestTrunkNeedsPasswordListed(t *testing.T) {
	w := newWP2(t, nil)
	if err := w.store.PutDesiredTrunk(model.DesiredTrunk{ID: "d1", NeedsPassword: true, Body: api.TrunkPutRequest{Auth: api.TrunkAuthInput{Mode: "digest"}}}); err != nil {
		t.Fatal(err)
	}
	if l := w.get(t, "/trunks").Body.String(); !strings.Contains(l, `data-testid="password-needed"`) {
		t.Fatalf("list:\n%s", l)
	}
	if ed := w.get(t, "/trunks/d1/edit").Body.String(); strings.Contains(ed, "leave empty to keep") {
		t.Fatal("offers to keep a password it does not have")
	}
}

func TestTrunkDeleteAndCheck(t *testing.T) {
	w := newWP2(t, nil)
	if err := w.store.PutDesiredTrunk(model.DesiredTrunk{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	conflict := []byte(`{"error":{"code":"conflict","message":"trunk has DIDs","sip_status":null,"retry_after_s":null,"details":{"did_count":2}}}`)
	w.edge.DeleteTrunkFn = func(_ context.Context, id string) (edge.Exchange, error) {
		return failed("DELETE", "/v1/trunks/"+id, 409, conflict)
	}
	res := w.post(t, "/trunks/t1/delete", nil)
	if res.Code != http.StatusConflict {
		t.Fatalf("delete = %d", res.Code)
	}
	assertVerbatim(t, "did_count", res.Body.String(), conflict)
	if !strings.Contains(res.Body.String(), "{&#34;did_count&#34;:2}") {
		t.Fatalf("did_count not shown:\n%s", res.Body.String())
	}
	if _, ok := w.s.desiredTrunk("t1"); !ok {
		t.Fatal("desired trunk dropped although the edge refused the delete")
	}
	w.edge.DeleteTrunkFn = nil // default 204
	if res := w.post(t, "/trunks/t1/delete", nil); res.Code != 200 {
		t.Fatalf("delete = %d", res.Code)
	}
	if _, ok := w.s.desiredTrunk("t1"); ok {
		t.Fatal("desired trunk kept after delete")
	}

	check := readFixture(t, "trunk-check-response.json")
	w.edge.CheckTrunkFn = func(_ context.Context, id string) (*api.TrunkCheckResult, edge.Exchange, error) {
		var c api.TrunkCheckResult
		if err := json.Unmarshal(check, &c); err != nil {
			t.Fatal(err)
		}
		return &c, edge.Exchange{Method: "POST", Path: "/v1/trunks/" + id + "/check", Status: 200, RespBody: check}, nil
	}
	res = w.post(t, "/trunks/vobiz-mumbai-1/check", nil)
	body := res.Body.String()
	if res.Code != 200 || !strings.Contains(body, `data-testid="check-result"`) || !strings.Contains(body, "<dd>register</dd>") || !strings.Contains(body, esc(string(check))) {
		t.Fatalf("check = %d\n%s", res.Code, body)
	}
	if a := w.audit.Actions(); !slices.Equal(a, []string{"trunk.delete", "trunk.delete", "trunk.check"}) {
		t.Fatalf("audit = %v", a)
	}
}

// TestTrunkEdgeErrorsVerbatim shows every error fixture verbatim on the trunk actions.
func TestTrunkEdgeErrorsVerbatim(t *testing.T) {
	for _, name := range errorFixtures(t) {
		w := newWP2(t, nil)
		body := readFixture(t, name)
		w.edge.PutTrunkFn = func(_ context.Context, id string, _ api.TrunkPutRequest) (*api.Trunk, edge.Exchange, error) {
			x, err := failed("PUT", "/v1/trunks/"+id, 422, body)
			return nil, x, err
		}
		w.edge.DeleteTrunkFn = func(_ context.Context, id string) (edge.Exchange, error) {
			return failed("DELETE", "/v1/trunks/"+id, 409, body)
		}
		w.edge.CheckTrunkFn = func(_ context.Context, id string) (*api.TrunkCheckResult, edge.Exchange, error) {
			x, err := failed("POST", "/v1/trunks/"+id+"/check", 404, body)
			return nil, x, err
		}
		assertVerbatim(t, name+" put", w.post(t, "/trunks/t1", digestForm()).Body.String(), body)
		assertVerbatim(t, name+" delete", w.post(t, "/trunks/t1/delete", nil).Body.String(), body)
		assertVerbatim(t, name+" check", w.post(t, "/trunks/t1/check", nil).Body.String(), body)
	}
}

func TestTrunkTransportError(t *testing.T) {
	w := newWP2(t, nil)
	w.edge.ListTrunksFn = func(context.Context) (*api.TrunkList, edge.Exchange, error) {
		return nil, edge.Exchange{Method: "GET", Path: "/v1/trunks", TransportError: "dial tcp: connection refused"}, context.DeadlineExceeded
	}
	res := w.get(t, "/trunks")
	if res.Code != 200 || !strings.Contains(res.Body.String(), `data-testid="transport-error">transport error: dial tcp: connection refused`) {
		t.Fatalf("list = %d\n%s", res.Code, res.Body.String())
	}
}

// A trunk deleted from the page while a re-push is in flight stays deleted: the DELETE and
// forgetting the desired trunk wait for the push lock, so the re-push cannot PUT the trunk
// again after the edge deleted it.
func TestTrunkDeleteWaitsForRepush(t *testing.T) {
	d := fakeDeps()
	e := d.Edge.(*edge.Fake)
	e.HealthFn = func(context.Context) (*api.Health, edge.Exchange, error) {
		return edge.FakeHealth(), edge.Exchange{Status: 200}, nil
	}
	entered, release := make(chan string, 4), make(chan struct{})
	e.PutTrunkFn = func(_ context.Context, id string, _ api.TrunkPutRequest) (*api.Trunk, edge.Exchange, error) {
		entered <- id
		<-release
		return &api.Trunk{Id: id}, edge.Exchange{Status: 200}, nil
	}
	deleteCalled := make(chan struct{})
	e.DeleteTrunkFn = func(context.Context, string) (edge.Exchange, error) {
		close(deleteCalled)
		return edge.Exchange{Status: 204}, nil
	}
	for _, id := range []string{"alpha", "zeta"} {
		if err := d.Store.PutDesiredTrunk(model.DesiredTrunk{ID: id, Body: api.TrunkPutRequest{Auth: api.TrunkAuthInput{Mode: "ip"}}}); err != nil {
			t.Fatal(err)
		}
	}
	loop, err := repush.New(repush.Options{Edge: e, Store: d.Store})
	if err != nil {
		t.Fatal(err)
	}
	d.Repush = loop
	w := &wp2{d: d, edge: e, store: d.Store.(*model.FakeStore), audit: d.Audit.(*auth.FakeAuditor)}
	w.s = newTestServer(t, d)
	var wg sync.WaitGroup
	wg.Go(func() { loop.Tick(context.Background()) })
	if id := <-entered; id != "alpha" {
		t.Fatalf("first PUT %s", id)
	}
	wg.Go(func() {
		if res := w.post(t, "/trunks/zeta/delete", nil); res.Code != http.StatusOK {
			t.Errorf("delete = %d", res.Code)
		}
	})
	select {
	case <-deleteCalled:
		t.Error("DELETE reached the edge while the re-push held the push lock")
	case <-time.After(100 * time.Millisecond):
	}
	release <- struct{}{} // alpha
	if id := <-entered; id != "zeta" {
		t.Fatalf("second PUT %s", id)
	}
	release <- struct{}{} // zeta: then the delete runs
	wg.Wait()
	calls := e.Calls()
	if slices.Index(calls, "DeleteTrunk zeta") < slices.Index(calls, "PutTrunk zeta") {
		t.Fatalf("the re-push PUT the trunk after it was deleted: %v", calls)
	}
	if _, ok := w.s.desiredTrunk("zeta"); ok {
		t.Fatal("deleted trunk still desired")
	}
}
