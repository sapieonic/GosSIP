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

// TestServeOnUnixSocket: with LISTEN_ADDR=unix:…, a stale socket is replaced, the socket
// gets SocketMode, requests over it are served, and their client address is the last
// X-Forwarded-For entry (the peer is Caddy). A path that is not a socket is refused.
func TestServeOnUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "tp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "portal.sock")
	stale, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = stale.Close()

	cfg := config.ForTest()
	cfg.ListenAddr = config.UnixPrefix + sock
	a, err := New(cfg, "test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := Listen(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != SocketMode {
		t.Fatalf("socket mode: %v %v", fi.Mode(), err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx, ln) }()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://portal.test/login", strings.NewReader("username=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if es := a.audit.Entries(); resp.StatusCode != http.StatusForbidden || len(es) == 0 || es[0].IP != "203.0.113.9" {
		t.Fatalf("POST /login = %d, audit %+v", resp.StatusCode, es)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	plain := filepath.Join(dir, "file")
	if err := os.WriteFile(plain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.ListenAddr = config.UnixPrefix + plain
	if _, err := Listen(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("listening over a file: %v", err)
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
