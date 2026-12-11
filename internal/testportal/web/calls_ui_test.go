package web

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// TestCallActionsPostWithHTMX: every call action form posts with htmx into #call-messages
// and refreshes #call-detail out of band, so a reload never stops the browser audio; the
// page loads calls.js, which lets the 4xx/5xx answers (the edge's error) be swapped.
func TestCallActionsPostWithHTMX(t *testing.T) {
	d := fakeDeps()
	recordedCall(t, d.Store)
	body := do(t, newTestServer(t, d), http.MethodGet, "/calls/"+callID, nil).Body.String()
	forms := regexp.MustCompile(`<form [^\n]*action="/calls/[^"]+/(hangup|recording|clear|mark|media)"[^\n]*`).FindAllString(body, -1)
	if len(forms) != 5 {
		t.Fatalf("%d action forms, want 5:\n%s", len(forms), body)
	}
	for _, f := range forms {
		action := regexp.MustCompile(`action="([^"]+)"`).FindStringSubmatch(f)[1]
		for _, want := range []string{`hx-post="` + action + `"`, `hx-target="#call-messages"`, `hx-select="#call-messages > *"`,
			`hx-swap="innerHTML"`, `hx-select-oob="#call-detail"`, "data-call-action"} {
			if !strings.Contains(f, want) {
				t.Errorf("%s lacks %s", f, want)
			}
		}
	}
	for _, want := range []string{`<div id="call-messages" aria-live="polite">`, `<script src="/static/js/calls.`, `id="call-detail"`} {
		if !strings.Contains(body, want) {
			t.Errorf("detail lacks %s", want)
		}
	}
	// A failed action's page carries the error inside #call-messages.
	w := postForm(t, newTestServer(t, d), "/calls/"+callID+"/media", url.Values{"mode": {"nope"}})
	if w.Code != http.StatusUnprocessableEntity || !regexp.MustCompile(`(?s)<div id="call-messages"[^>]*>\s*<section class="error" data-testid="action-error">`).MatchString(w.Body.String()) {
		t.Fatalf("failed mark = %d, no error in #call-messages:\n%s", w.Code, w.Body.String())
	}
}
