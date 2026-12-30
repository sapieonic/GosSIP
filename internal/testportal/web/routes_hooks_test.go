package web

import (
	"bytes"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"

	apifiles "github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/internal/signing"
	"github.com/sapieonic/gossip/internal/testportal/config"
	"github.com/sapieonic/gossip/internal/testportal/repush"
)

// TestEdgeStartedWakesTheRepushLoop: a signed edge-started callback, over the portal's real
// route, makes the boot-id loop check the edge now instead of at its next interval.
func TestEdgeStartedWakesTheRepushLoop(t *testing.T) {
	d := fakeDeps()
	s := newTestServer(t, d)
	body, err := fs.ReadFile(apifiles.Files, "fixtures/callback-edge-started.json")
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, config.CallbackPath, bytes.NewReader(body))
	signing.SetHeaders(r.Header, d.Cfg.CallbackSecrets, http.MethodPost, d.Cfg.PublicURL+config.CallbackPath, d.Cfg.ConsumerID, testNow, body)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d %s", w.Code, w.Body)
	}
	if n := d.Repush.(*repush.Fake).Triggers(); n != 1 {
		t.Errorf("%d triggers of the loop, want 1", n)
	}
}
