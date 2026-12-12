package web

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

const recCallID = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"

func TestRecordingsList(t *testing.T) {
	w := newWP2(t, nil)
	w.store.UpdateCall(recCallID, func(c *model.CallView) { c.CreatedAt = testNow })
	other := "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y8"
	w.store.UpdateCall(other, func(c *model.CallView) { c.CreatedAt = testNow })
	w.store.AppendEvent(model.Event{CallID: recCallID, At: testNow, Kind: model.EventCallback, Name: "recording", Trusted: true, Sig: model.SigValid,
		Raw: readFixture(t, "callback-recording-truncated.json")})
	w.store.AppendEvent(model.Event{CallID: other, At: testNow, Kind: model.EventCallback, Name: "recording", Trusted: true, Sig: model.SigValid,
		Raw: readFixture(t, "callback-recording-failed.json")})
	w.store.AppendEvent(model.Event{CallID: other, At: testNow, Kind: model.EventCallback, Name: "hangup", Trusted: true})
	// An unverified recording delivery is not listed.
	w.store.AppendEvent(model.Event{CallID: other, At: testNow, Kind: model.EventCallback, Name: "recording", Trusted: false, Sig: model.SigInvalid,
		Raw: []byte(`{"recording":{"status":"forged"}}`)})
	body := w.get(t, "/recordings").Body.String()
	for _, want := range []string{
		`data-testid="recording-` + recCallID + `"`, "<td>uploaded</td>", "48260 ms", "1544364 bytes", "<td>true</td>",
		"<td>failed</td>", "upload_gave_up", `href="/recordings/` + recCallID + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}
	if strings.Contains(body, "forged") || strings.Contains(body, "agency-call-recordings") || strings.Count(body, "<tr data-testid=\"recording-") != 2 {
		t.Fatalf("list:\n%s", body)
	}
}

const presigned = "https://bucket.s3.ap-south-1.amazonaws.com/rec.wav?X-Amz-Signature=deadbeef&X-Amz-Credential=AKIA"

func TestRecordingRedirect(t *testing.T) {
	w := newWP2(t, nil)
	w.edge.RecordingFn = func(_ context.Context, id string) (string, edge.Exchange, error) {
		return presigned, edge.Exchange{Method: "GET", Path: "/v1/calls/" + id + "/recording", Status: 302}, nil
	}
	res := w.get(t, "/recordings/"+recCallID)
	if res.Code != http.StatusFound || res.Header().Get("Location") != presigned || res.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("redirect = %d %v", res.Code, res.Header())
	}
	if strings.Contains(res.Body.String(), "X-Amz") {
		t.Fatal("URL in the body")
	}
	for _, l := range w.audit.Lines() {
		for _, a := range l.Attrs {
			if strings.Contains(a.Value.String(), "X-Amz") {
				t.Fatalf("URL in the audit: %+v", l)
			}
		}
	}
	if res := w.get(t, "/recordings/not-a-call"); res.Code != 404 || w.edgeCalled("RecordingLocation not-a-call") {
		t.Fatalf("bad id = %d", res.Code)
	}
}

// TestRecordingRedirectHTTPSOnly: a Location that is not https is never handed to the browser.
func TestRecordingRedirectHTTPSOnly(t *testing.T) {
	for _, loc := range []string{
		"http://bucket.s3.amazonaws.com/rec.wav?X-Amz-Signature=x",
		"javascript:alert(1)",
		"//evil.example/rec.wav",
		"https://user:pw@bucket.example/rec.wav",
		"",
	} {
		w := newWP2(t, nil)
		w.edge.RecordingFn = func(_ context.Context, id string) (string, edge.Exchange, error) {
			return loc, edge.Exchange{Method: "GET", Path: "/v1/calls/" + id + "/recording", Status: 302}, nil
		}
		res := w.get(t, "/recordings/"+recCallID)
		if res.Code != http.StatusBadGateway || res.Header().Get("Location") != "" {
			t.Errorf("%q: %d Location=%q", loc, res.Code, res.Header().Get("Location"))
		}
		if loc != "" && strings.Contains(res.Body.String(), esc(loc)) {
			t.Errorf("%q rendered", loc)
		}
	}
}

func TestRecordingErrorsVerbatim(t *testing.T) {
	for _, tc := range []struct {
		status int
		name   string
	}{{404, "error-not_found.json"}, {409, "error-conflict.json"}, {500, "error-internal_error.json"}} {
		w := newWP2(t, nil)
		body := readFixture(t, tc.name)
		w.edge.RecordingFn = func(_ context.Context, id string) (string, edge.Exchange, error) {
			x, err := failed("GET", "/v1/calls/"+id+"/recording", tc.status, body)
			return "", x, err
		}
		res := w.get(t, "/recordings/"+recCallID)
		want := tc.status
		if want == 500 {
			want = http.StatusBadGateway
		}
		if res.Code != want || res.Header().Get("Location") != "" {
			t.Fatalf("%s: %d", tc.name, res.Code)
		}
		assertVerbatim(t, tc.name, res.Body.String(), body)
	}
	// Every error fixture renders verbatim.
	for _, name := range errorFixtures(t) {
		w := newWP2(t, nil)
		body := readFixture(t, name)
		w.edge.RecordingFn = func(_ context.Context, id string) (string, edge.Exchange, error) {
			x, err := failed("GET", "/v1/calls/"+id+"/recording", 409, body)
			return "", x, err
		}
		assertVerbatim(t, name, w.get(t, "/recordings/"+recCallID).Body.String(), body)
	}
}
