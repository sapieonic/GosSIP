package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	capi "github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

const testTraceID = "0af7651916cd43dd8448eb211c80319c"

// TestCallDetailShowsTraceID: the dial's trace id is kept with the call and shown on its
// page, as a link when GOSSIP_TESTPORTAL_TRACE_URL_TEMPLATE is set.
func TestCallDetailShowsTraceID(t *testing.T) {
	for _, tmpl := range []string{"", "https://grafana.example.com/explore?trace={trace_id}&x=1"} {
		d := fakeDeps()
		d.Cfg.TraceURLTemplate = tmpl
		_ = d.Store.PutDesiredTrunk(model.DesiredTrunk{ID: "sim-1"})
		var rec dialRecorder
		ok := rec.ok("call_01TRACE")
		d.Edge.(*edge.Fake).DialFn = func(ctx context.Context, req capi.CallCreateRequest, key string) (*capi.Call, edge.Exchange, error) {
			c, x, err := ok(ctx, req, key)
			x.TraceID = testTraceID
			return c, x, err
		}
		s := newTestServer(t, d)
		if w := postForm(t, s, "/dial", dialValues()); w.Code >= 400 {
			t.Fatalf("POST /dial = %d\n%s", w.Code, w.Body.String())
		}
		if c, _, _ := d.Store.Call("call_01TRACE"); c.TraceID != testTraceID {
			t.Fatalf("stored trace id %q", c.TraceID)
		}
		body := do(t, s, http.MethodGet, "/calls/call_01TRACE", nil).Body.String()
		if !strings.Contains(body, `data-testid="call-trace"`) || !strings.Contains(body, "<code>"+testTraceID+"</code>") {
			t.Fatalf("template %q: detail lacks the trace id:\n%s", tmpl, body)
		}
		link := `href="https://grafana.example.com/explore?trace=` + testTraceID + `&amp;x=1"`
		if strings.Contains(body, link) != (tmpl != "") || strings.Contains(body, `data-testid="call-trace-link"`) != (tmpl != "") {
			t.Errorf("template %q: link %s shown = %v", tmpl, link, strings.Contains(body, link))
		}
		var j CallJSON
		w := do(t, s, http.MethodGet, "/calls/call_01TRACE", map[string]string{"Accept": "application/json"})
		if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil || j.TraceID != testTraceID {
			t.Fatalf("JSON trace_id %q, %v", j.TraceID, err)
		}
	}
}

// TestCallDetailWithoutTraceID: no trace line for a call without a (valid) trace id.
func TestCallDetailWithoutTraceID(t *testing.T) {
	d := fakeDeps()
	d.Cfg.TraceURLTemplate = "https://grafana.example.com/{trace_id}"
	recordedCall(t, d.Store)
	d.Store.UpdateCall(callID, func(c *model.CallView) { c.TraceID = `"><script>` })
	body := do(t, newTestServer(t, d), http.MethodGet, "/calls/"+callID, nil).Body.String()
	if strings.Contains(body, `data-testid="call-trace"`) || strings.Contains(body, "<script>") {
		t.Fatalf("detail shows an invalid trace id:\n%s", body)
	}
}
