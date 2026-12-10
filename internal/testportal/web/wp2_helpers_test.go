package web

import (
	"html/template"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	apifiles "github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/deploy/trunks"
	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
	"github.com/sapieonic/gossip/internal/testportal/repush"
)

// wp2 is a server over the fakes with typed access to them.
type wp2 struct {
	d     Deps
	s     *Server
	edge  *edge.Fake
	store *model.FakeStore
	push  *repush.Fake
	audit *auth.FakeAuditor
}

func newWP2(t *testing.T, mod func(*Deps)) *wp2 {
	t.Helper()
	d := fakeDeps()
	if mod != nil {
		mod(&d)
	}
	f, ok := d.Edge.(*edge.Fake)
	if h, isH := d.Edge.(*historyEdge); isH {
		f, ok = h.Fake, true
	}
	if !ok {
		t.Fatal("newWP2 needs a fake edge")
	}
	w := &wp2{d: d, edge: f, store: d.Store.(*model.FakeStore), push: d.Repush.(*repush.Fake), audit: d.Audit.(*auth.FakeAuditor)}
	w.s = newTestServer(t, d)
	return w
}

func (w *wp2) get(t *testing.T, target string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, w.s, http.MethodGet, target, nil)
}

// post submits a form with the CSRF token.
func (w *wp2) post(t *testing.T, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	if form == nil {
		form = url.Values{}
	}
	form.Set(auth.CSRFField, auth.FakeCSRF)
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	w.s.ServeHTTP(rec, r)
	return rec
}

func (w *wp2) edgeCalled(prefix string) bool {
	for _, c := range w.edge.Calls() {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := fs.ReadFile(apifiles.Files, "fixtures/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func errorFixtures(t *testing.T) []string {
	t.Helper()
	names, err := fs.Glob(apifiles.Files, "fixtures/error-*.json")
	if err != nil || len(names) == 0 {
		t.Fatalf("error fixtures: %v %v", names, err)
	}
	for i := range names {
		names[i] = strings.TrimPrefix(names[i], "fixtures/")
	}
	return names
}

// failed builds the exchange and error the real client returns for an error body.
func failed(method, path string, status int, body []byte) (edge.Exchange, error) {
	x := edge.Exchange{Method: method, Path: path, Status: status, RespBody: body, BootID: edge.FakeBootID, Err: edge.DecodeError(body)}
	return x, &edge.StatusError{Status: status, Err: x.Err}
}

// assertVerbatim checks that every field of the error body appears in the page, escaped as
// html/template escapes it.
func assertVerbatim(t *testing.T, name, page string, body []byte) {
	t.Helper()
	e := edge.DecodeError(body)
	if e == nil {
		t.Fatalf("%s: not an error body", name)
	}
	a := answerOf(edge.Exchange{Err: e})
	for what, want := range map[string]string{
		"code":    `data-testid="error-code">` + esc(string(e.Error.Code)) + `<`,
		"message": `data-testid="error-message">` + esc(e.Error.Message) + `<`,
		"sip":     `data-testid="error-sip-status">` + a.SIPStatus + `<`,
		"retry":   `data-testid="error-retry-after">` + a.RetryAfterS + `<`,
		"details": `data-testid="error-details">` + esc(a.Details) + `<`,
		"raw":     `data-testid="raw-body">` + esc(string(body)) + `<`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("%s: %s not shown verbatim (want %q)", name, what, want)
		}
	}
}

func readMetricsText(t *testing.T) *edge.MetricsSnapshot {
	t.Helper()
	f, err := os.Open("../edge/testdata/metrics.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s, err := edge.ParseMetrics(f, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// historyEdge is a fake edge that also keeps a metrics history, like the real client.
type historyEdge struct {
	*edge.Fake
	hist []edge.MetricsSnapshot
}

func (h *historyEdge) MetricsHistory() []edge.MetricsSnapshot { return h.hist }


// esc escapes s as html/template does in element text.
func esc(s string) string {
	var b strings.Builder
	if err := template.Must(template.New("").Parse("{{.}}")).Execute(&b, s); err != nil {
		panic(err)
	}
	return b.String()
}

func readFixtureRaw(name string) ([]byte, error) { return fs.ReadFile(apifiles.Files, "fixtures/"+name) }

func readFixtureRawTrunk(name string) ([]byte, error) { return fs.ReadFile(trunks.Files, name+".json") }
