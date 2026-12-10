package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/config"
	"github.com/sapieonic/gossip/internal/testportal/model"
	"github.com/sapieonic/gossip/internal/testportal/store"
)

// TestRepushAuditReachesAuditPageAndSink: a new boot id makes the loop re-push, and its
// audit lines (user=system) reach the /audit ring and the JSONL sink.
func TestRepushAuditReachesAuditPageAndSink(t *testing.T) {
	edgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Gossip-Boot-Id", "boot_01JNEWB00T0000000000000000")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/health":
			_, _ = io.WriteString(w, `{"status":"ok","version":"1.2.3","boot_id":"boot_01JNEWB00T0000000000000000","draining":false}`)
		case "PUT /v1/dids/+919990000001":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"number":"+919990000001","trunk_id":"sim-1","consumer_id":"testportal"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer edgeSrv.Close()
	cfg := config.ForTest()
	cfg.EdgeControlURL = edgeSrv.URL
	cfg.DataDir = t.TempDir()
	a, err := New(cfg, "test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.store.PutDesiredDID(model.DesiredDID{Number: "+919990000001", Body: api.DidPutRequest{TrunkId: "sim-1"}}); err != nil {
		t.Fatal(err)
	}
	a.repush.Tick(context.Background())

	es := a.audit.Entries()
	if len(es) == 0 || es[0].Action != "did.put" || es[0].User != "system" {
		t.Fatalf("audit ring = %+v", es)
	}
	if err := a.store.Close(); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(cfg.DataDir, "*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("sink files = %v", files)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var rec struct {
			Kind string      `json:"kind"`
			Data auth.Record `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Kind == store.KindAudit && rec.Data.Action == "did.put" && rec.Data.User == "system" &&
			rec.Data.Attrs["did"] == "+919990000001" {
			found = true
		}
	}
	if !found || auth.RecordKind != store.KindAudit {
		t.Fatalf("no audit record in the sink:\n%s", b)
	}
}

func TestServeAndShutdown(t *testing.T) {
	a, err := New(config.ForTest(), "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx, ln) }()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Test portal: not for production") {
		t.Fatalf("GET / = %d\n%s", resp.StatusCode, body)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(ShutdownTimeout + time.Second):
		t.Fatal("Serve did not return")
	}
}
