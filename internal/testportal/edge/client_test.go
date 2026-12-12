package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apifiles "github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

const (
	testToken = "consumer-token-0123456789abcdef0123456789"
	testAdmin = "admin-token-0123456789abcdef0123456789abc"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := fs.ReadFile(apifiles.Files, "fixtures/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeEdge is an httptest edge answering from the fixtures. handlers maps "METHOD /path"
// to a handler; unknown routes answer the not_found fixture.
type fakeEdge struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	handlers map[string]http.HandlerFunc
	auth     []string // Authorization header of every request, in order
}

func newFakeEdge(t *testing.T) *fakeEdge {
	t.Helper()
	e := &fakeEdge{t: t, handlers: map[string]http.HandlerFunc{}}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.auth = append(e.auth, r.Header.Get("Authorization"))
		h := e.handlers[r.Method+" "+r.URL.Path]
		e.mu.Unlock()
		if h == nil {
			jsonAnswer(w, http.StatusNotFound, "boot_A", fixture(t, "error-not_found.json"))
			return
		}
		h(w, r)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *fakeEdge) handle(route string, h http.HandlerFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.handlers[route] = h
}

func (e *fakeEdge) auths() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.auth)
}

func jsonAnswer(w http.ResponseWriter, status int, boot string, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	if boot != "" {
		w.Header().Set(BootIDHeader, boot)
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func newClient(t *testing.T, e *fakeEdge, admin string) *RealClient {
	t.Helper()
	c, err := New(Options{ControlURL: e.srv.URL, OpsURL: e.srv.URL, Token: testToken, AdminToken: admin})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewRefusesBadOptions(t *testing.T) {
	for name, o := range map[string]Options{
		"no token":       {ControlURL: "http://10.0.0.1:8080"},
		"no URL":         {Token: testToken},
		"path-less only": {ControlURL: "ftp://10.0.0.1", Token: testToken},
		"userinfo":       {ControlURL: "http://u:p@10.0.0.1", Token: testToken},
		"bad ops":        {ControlURL: "http://10.0.0.1", OpsURL: "10.0.0.1:9090", Token: testToken},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestBootIDCallback(t *testing.T) {
	e := newFakeEdge(t)
	var boot atomic.Value
	boot.Store("boot_A")
	e.handle("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		jsonAnswer(w, 200, boot.Load().(string), fixture(t, "health-response-consumer.json"))
	})
	c := newClient(t, e, "")
	var mu sync.Mutex
	var seen []string
	c.OnBootID(func(id string) { mu.Lock(); seen = append(seen, id); mu.Unlock() })
	ctx := context.Background()
	for _, b := range []string{"boot_A", "boot_A", "boot_B", "boot_B", "boot_A"} {
		boot.Store(b)
		h, x, err := c.Health(ctx)
		if err != nil || h.Version != "0.1.0" || x.BootID != b || x.Status != 200 || x.Method != "GET" || x.Path != "/v1/health" {
			t.Fatalf("Health = %+v %+v %v", h, x, err)
		}
	}
	// A not-found answer carries a boot id too.
	if _, _, err := c.GetCall(ctx, "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"); err == nil {
		t.Fatal("GetCall: no error")
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"boot_A", "boot_B", "boot_A"}; !slices.Equal(seen, want) {
		t.Fatalf("boot ids notified = %v, want %v", seen, want)
	}
	for _, a := range e.auths() {
		if a != "Bearer "+testToken {
			t.Fatalf("Authorization = %q", a)
		}
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	var fetched atomic.Int32
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetched.Add(1)
		w.WriteHeader(200)
	}))
	t.Cleanup(s3.Close)
	presigned := s3.URL + "/rec.wav?X-Amz-Signature=secret"
	e := newFakeEdge(t)
	id := "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	e.handle("GET /v1/calls/"+id+"/recording", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", presigned)
		w.Header().Set(BootIDHeader, "boot_A")
		w.WriteHeader(http.StatusFound)
		_, _ = io.WriteString(w, `<a href="`+presigned+`">Found</a>`)
	})
	c := newClient(t, e, "")
	loc, x, err := c.RecordingLocation(context.Background(), id)
	if err != nil || loc != presigned || x.Status != http.StatusFound {
		t.Fatalf("RecordingLocation = %q %+v %v", loc, x, err)
	}
	if fetched.Load() != 0 {
		t.Fatal("the presigned URL was fetched")
	}
	if bytes.Contains(x.RespBody, []byte("X-Amz")) || strings.Contains(x.TransportError, "X-Amz") {
		t.Fatalf("exchange holds the presigned URL: %+v", x)
	}

	// 404 and 409 come back as typed errors.
	e.handle("GET /v1/calls/"+id+"/recording", func(w http.ResponseWriter, _ *http.Request) {
		jsonAnswer(w, 409, "boot_A", fixture(t, "error-conflict.json"))
	})
	loc, x, err = c.RecordingLocation(context.Background(), id)
	var se *StatusError
	if loc != "" || !errors.As(err, &se) || se.Status != 409 || x.Err == nil || x.Err.Error.Code != "conflict" {
		t.Fatalf("409: %q %+v %v", loc, x, err)
	}
}

func TestErrorDecoding(t *testing.T) {
	names, err := fs.Glob(apifiles.Files, "fixtures/error-*.json")
	if err != nil || len(names) < 10 {
		t.Fatalf("fixtures: %v %v", names, err)
	}
	e := newFakeEdge(t)
	c := newClient(t, e, "")
	for _, n := range names {
		body := fixture(t, strings.TrimPrefix(n, "fixtures/"))
		var want api.Error
		if err := json.Unmarshal(body, &want); err != nil {
			t.Fatal(err)
		}
		e.handle("PUT /v1/trunks/t1", func(w http.ResponseWriter, _ *http.Request) {
			jsonAnswer(w, http.StatusBadRequest, "boot_A", body)
		})
		tr, x, err := c.PutTrunk(context.Background(), "t1", api.TrunkPutRequest{})
		var se *StatusError
		if tr != nil || !errors.As(err, &se) || se.Status != 400 {
			t.Fatalf("%s: %v %v", n, tr, err)
		}
		if x.Err == nil || x.Err.Error.Code != want.Error.Code || x.Err.Error.Message != want.Error.Message ||
			se.Err.Error.Code != want.Error.Code || !bytes.Equal(x.RespBody, body) || x.Status != 400 {
			t.Fatalf("%s: exchange %+v", n, x)
		}
	}
	// A body that is not an error leaves Err nil but keeps the raw body.
	e.handle("DELETE /v1/trunks/t1", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "upstream says no")
	})
	x, err := c.DeleteTrunk(context.Background(), "t1")
	if err == nil || x.Err != nil || string(x.RespBody) != "upstream says no" || x.Status != 502 {
		t.Fatalf("non-JSON error: %+v %v", x, err)
	}
}

func TestTransportError(t *testing.T) {
	e := newFakeEdge(t)
	c := newClient(t, e, "")
	e.srv.Close()
	_, x, err := c.Health(context.Background())
	if err == nil || x.TransportError == "" || x.Status != 0 {
		t.Fatalf("closed edge: %+v %v", x, err)
	}
}

func TestRequestBodyRedacted(t *testing.T) {
	e := newFakeEdge(t)
	var got []byte
	e.handle("PUT /v1/trunks/vobiz", func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		jsonAnswer(w, 201, "boot_A", fixture(t, "trunk-put-response.json"))
	})
	c := newClient(t, e, "")
	var body api.TrunkPutRequest
	if err := json.Unmarshal(fixture(t, "trunk-put-request.json"), &body); err != nil {
		t.Fatal(err)
	}
	tr, x, err := c.PutTrunk(context.Background(), "vobiz", body)
	if err != nil || tr == nil || x.Status != 201 {
		t.Fatalf("PutTrunk = %v %+v %v", tr, x, err)
	}
	if !bytes.Contains(got, []byte("s3cret-for-tests-only")) {
		t.Fatal("the edge did not get the password")
	}
	if bytes.Contains(x.ReqBody, []byte("s3cret")) || !bytes.Contains(x.ReqBody, []byte(`"[redacted]"`)) {
		t.Fatalf("ReqBody not redacted: %s", x.ReqBody)
	}
}

// TestDialExchangeHidesStreamID: the exchange of POST /v1/calls keeps no stream id, neither
// in the request body (stream_url) nor in an error answer that echoes it (details.url).
func TestDialExchangeHidesStreamID(t *testing.T) {
	const prefix = "wss://portal.test/gossip/media/"
	const sid = "0123456789abcdef0123456789abcdef"
	model.SetMediaURLPrefix(prefix)
	t.Cleanup(func() { model.SetMediaURLPrefix("") })
	e := newFakeEdge(t)
	var got []byte
	e.handle("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		jsonAnswer(w, 400, "boot_A", []byte(`{"error":{"code":"url_not_allowed","message":"stream_url is not allowed","sip_status":null,"retry_after_s":null,"details":{"url":"`+prefix+sid+`"}}}`))
	})
	c := newClient(t, e, "")
	_, x, err := c.Dial(context.Background(), api.CallCreateRequest{To: "+919990000001", TrunkId: "sim", StreamUrl: prefix + sid}, "")
	if err == nil || !bytes.Contains(got, []byte(sid)) {
		t.Fatalf("Dial: %v, sent %s", err, got)
	}
	if bytes.Contains(x.ReqBody, []byte(sid)) || bytes.Contains(x.RespBody, []byte(sid)) {
		t.Fatalf("exchange holds the stream id:\n%s\n%s", x.ReqBody, x.RespBody)
	}
}

func TestAdminCalls(t *testing.T) {
	e := newFakeEdge(t)
	e.handle("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		jsonAnswer(w, 200, "boot_A", fixture(t, "health-response-consumer.json"))
	})
	e.handle("POST /v1/admin/drain", func(w http.ResponseWriter, _ *http.Request) {
		jsonAnswer(w, 202, "boot_A", fixture(t, "admin-drain-response.json"))
	})
	ctx := context.Background()
	if _, _, err := newClient(t, e, "").AdminHealth(ctx); !errors.Is(err, ErrNoAdmin) {
		t.Fatalf("AdminHealth without token: %v", err)
	}
	if _, _, err := newClient(t, e, "").Drain(ctx, api.DrainRequest{}); !errors.Is(err, ErrNoAdmin) {
		t.Fatalf("Drain without token: %v", err)
	}
	c := newClient(t, e, testAdmin)
	if h, _, err := c.AdminHealth(ctx); err != nil || len(*h.Trunks) != 2 {
		t.Fatalf("AdminHealth = %v %v", h, err)
	}
	if d, _, err := c.Drain(ctx, api.DrainRequest{}); err != nil || d == nil {
		t.Fatalf("Drain = %v %v", d, err)
	}
	if _, _, err := c.Health(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Bearer " + testAdmin, "Bearer " + testAdmin, "Bearer " + testToken}; !slices.Equal(e.auths(), want) {
		t.Fatalf("Authorization headers = %v", e.auths())
	}
}

func TestDialTimeoutLonger(t *testing.T) {
	e := newFakeEdge(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(150 * time.Millisecond):
		case <-r.Context().Done():
			return
		case <-release:
			return
		}
		jsonAnswer(w, 201, "boot_A", fixture(t, "call-create-response.json"))
	}
	e.handle("POST /v1/calls", slow)
	e.handle("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		slow(w, r)
	})
	c, err := New(Options{ControlURL: e.srv.URL, Token: testToken, Timeout: 50 * time.Millisecond, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	var req api.CallCreateRequest
	if err := json.Unmarshal(fixture(t, "call-create-request.json"), &req); err != nil {
		t.Fatal(err)
	}
	if call, x, err := c.Dial(context.Background(), req, "idem-1"); err != nil || call == nil || x.Status != 201 {
		t.Fatalf("Dial = %v %+v %v", call, x, err)
	}
	if _, x, err := c.Health(context.Background()); err == nil || x.TransportError == "" {
		t.Fatalf("Health over its timeout: %+v %v", x, err)
	}
}

func TestListFollowsCursor(t *testing.T) {
	e := newFakeEdge(t)
	e.handle("GET /v1/dids", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") != "500" {
			t.Errorf("limit = %q", r.URL.Query().Get("limit"))
		}
		if r.URL.Query().Get("cursor") == "" {
			jsonAnswer(w, 200, "boot_A", []byte(`{"items":[{"number":"+918000000001","trunk_id":"sim","consumer":"testportal","offer_url":null,"fallback_clip_id":null,"created_at":"2026-12-08T10:15:30.123Z","updated_at":"2026-12-08T10:15:30.123Z"}],"next_cursor":"c2"}`))
			return
		}
		jsonAnswer(w, 200, "boot_A", []byte(`{"items":[{"number":"+918000000002","trunk_id":"sim","consumer":"testportal","offer_url":null,"fallback_clip_id":null,"created_at":"2026-12-08T10:15:30.123Z","updated_at":"2026-12-08T10:15:30.123Z"}],"next_cursor":null}`))
	})
	l, _, err := newClient(t, e, "").ListDIDs(context.Background())
	if err != nil || len(l.Items) != 2 || l.Items[1].Number != "+918000000002" {
		t.Fatalf("ListDIDs = %+v %v", l, err)
	}
}

func TestValidationStopsBadTrunk(t *testing.T) {
	var good api.TrunkPutRequest
	if err := json.Unmarshal(fixture(t, "trunk-put-request.json"), &good); err != nil {
		t.Fatal(err)
	}
	if errs := ValidateTrunk(good); len(errs) != 0 {
		t.Fatalf("fixture refused: %v", errs)
	}
	bad := good
	bad.Host = ""
	bad.Cps = 0
	bad.Auth = api.TrunkAuthInput{Mode: "digest"}
	errs := ValidateTrunk(bad)
	fields := map[string]bool{}
	for _, e := range errs {
		fields[e.Field] = true
	}
	for _, f := range []string{"host", "cps", "auth"} {
		if !fields[f] {
			t.Errorf("no error for %s in %v", f, errs)
		}
	}
	var did api.DidPutRequest
	if err := json.Unmarshal(fixture(t, "did-put-request.json"), &did); err != nil {
		t.Fatal(err)
	}
	if errs := ValidateDID(did); len(errs) != 0 {
		t.Fatalf("DID fixture refused: %v", errs)
	}
	did.TrunkId = "bad id!"
	if errs := ValidateDID(did); len(errs) == 0 || errs[0].Field != "trunk_id" {
		t.Fatalf("bad DID: %v", errs)
	}
	var call api.CallCreateRequest
	if err := json.Unmarshal(fixture(t, "call-create-request.json"), &call); err != nil {
		t.Fatal(err)
	}
	if errs := ValidateCall(call); len(errs) != 0 {
		t.Fatalf("call fixture refused: %v", errs)
	}
	call.To = "12345"
	if errs := ValidateCall(call); len(errs) == 0 || errs[0].Field != "to" {
		t.Fatalf("bad call: %v", errs)
	}
}

func TestMetricsParse(t *testing.T) {
	raw, err := os.ReadFile("testdata/metrics.txt")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s, err := ParseMetrics(bytes.NewReader(raw), at)
	if err != nil {
		t.Fatal(err)
	}
	mine := map[string]string{"consumer": "testportal"}
	if got := Select(s.CallsActive, map[string]string{"consumer": "testportal", "direction": "outbound"}); len(got) != 1 || got[0].Value != 2 {
		t.Errorf("calls active = %+v", got)
	}
	if got := Select(s.TrunkUp, mine); len(got) != 1 || got[0].Labels["trunk"] != "sim" || got[0].Value != 1 {
		t.Errorf("trunk up = %+v", got)
	}
	for name, n := range map[string]int{
		"registration": len(Select(s.RegistrationState, mine)), "final": len(Select(s.FinalResponses, mine)),
		"ended": len(Select(s.CallsEnded, mine)), "cb dropped": len(Select(s.CallbacksDropped, mine)),
		"ws dropped": len(Select(s.MediaWSDroppedFrames, mine)), "refusals": len(Select(s.LimitRefusals, mine)),
		"trunks": len(s.Trunks), "dids": len(s.DIDs),
	} {
		want := map[string]int{"registration": 1, "final": 2, "ended": 2, "cb dropped": 1, "ws dropped": 1, "refusals": 1, "trunks": 2, "dids": 2}[name]
		if n != want {
			t.Errorf("%s: %d series, want %d", name, n, want)
		}
	}
	if s.BuildInfo["version"] != "0.1.0" || s.DrainState != 0 || !s.At.Equal(at) {
		t.Errorf("build info %v drain %v at %v", s.BuildInfo, s.DrainState, s.At)
	}
	if _, err := ParseMetrics(strings.NewReader("not { metrics"), at); err == nil {
		t.Error("garbage parsed")
	}
}

func TestMetricsScrapeAndDeltas(t *testing.T) {
	raw, err := os.ReadFile("testdata/metrics.txt")
	if err != nil {
		t.Fatal(err)
	}
	e := newFakeEdge(t)
	var body atomic.Value
	body.Store(raw)
	e.handle("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = w.Write(body.Load().([]byte))
	})
	e.handle("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		jsonAnswer(w, 503, "", []byte(`{"status":"not_ready","checks":{"sip":"fail"}}`))
	})
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	c, err := New(Options{ControlURL: e.srv.URL, OpsURL: e.srv.URL, Token: testToken, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, rb, err := c.Readyz(ctx)
	if err != nil || st != 503 || !strings.Contains(string(rb), "not_ready") {
		t.Fatalf("Readyz = %d %s %v", st, rb, err)
	}
	if _, err := c.Metrics(ctx); err != nil {
		t.Fatal(err)
	}
	advance(5 * time.Second)
	if _, err := c.Metrics(ctx); err != nil { // cached: no new snapshot
		t.Fatal(err)
	}
	if n := len(c.MetricsHistory()); n != 1 {
		t.Fatalf("history after cached read = %d", n)
	}
	// 70 s later, 3 more 200s and the 486 counter reset to 1.
	advance(70 * time.Second)
	next := strings.Replace(string(raw), `trunk="sim"} 5`, `trunk="sim"} 8`, 1)
	next = strings.Replace(next, `code="486",consumer="testportal",direction="outbound",otel_scope_name="gossip",trunk="sim"} 2`,
		`code="486",consumer="testportal",direction="outbound",otel_scope_name="gossip",trunk="sim"} 1`, 1)
	body.Store([]byte(next))
	if _, err := c.Metrics(ctx); err != nil {
		t.Fatal(err)
	}
	d := FinalResponseDeltas(c.MetricsHistory(), RecentWindow)
	got := map[string]float64{}
	for _, s := range d {
		got[s.Labels["consumer"]+"/"+s.Labels["code"]] = s.Value
	}
	if len(got) != 2 || got["testportal/200"] != 3 || got["testportal/486"] != 1 {
		t.Fatalf("deltas = %v", got)
	}
	// Each Authorization went to the control API only: ops requests carry none.
	for _, a := range e.auths() {
		if a != "" {
			t.Fatalf("ops request with Authorization %q", a)
		}
	}
	// The ring keeps MetricsKeep snapshots.
	for range MetricsKeep + 5 {
		advance(MetricsInterval)
		if _, err := c.Metrics(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(c.MetricsHistory()); n != MetricsKeep {
		t.Fatalf("ring holds %d", n)
	}
}

func TestMetricsBodyLimit(t *testing.T) {
	e := newFakeEdge(t)
	e.handle("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		chunk := bytes.Repeat([]byte("# padding padding padding padding\n"), 1024)
		for written := 0; written <= MaxMetricsBody; written += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	if _, err := newClient(t, e, "").Metrics(context.Background()); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Fatalf("oversized metrics: %v", err)
	}
	c, err := New(Options{ControlURL: e.srv.URL, Token: testToken})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Metrics(context.Background()); !errors.Is(err, ErrNoOps) {
		t.Fatalf("no ops URL: %v", err)
	}
	if _, _, err := c.Readyz(context.Background()); !errors.Is(err, ErrNoOps) {
		t.Fatalf("no ops URL: %v", err)
	}
}

func TestFinalResponseDeltasShortHistory(t *testing.T) {
	if d := FinalResponseDeltas(nil, time.Minute); d != nil {
		t.Fatalf("empty history: %v", d)
	}
	one := []MetricsSnapshot{{FinalResponses: []Sample{{Labels: map[string]string{"code": "200"}, Value: 1}}}}
	if d := FinalResponseDeltas(one, time.Minute); d != nil {
		t.Fatalf("one snapshot: %v", d)
	}
}

// TestListTrunksFollowsCursor: ListTrunks asks for full pages and follows next_cursor.
func TestListTrunksFollowsCursor(t *testing.T) {
	e := newFakeEdge(t)
	page := func(id string, next string) []byte {
		var l api.TrunkList
		if err := json.Unmarshal(fixture(t, "trunk-list-response.json"), &l); err != nil {
			t.Fatal(err)
		}
		l.Items[0].Id = id
		if next != "" {
			l.NextCursor = &next
		}
		b, _ := json.Marshal(l)
		return b
	}
	var cursors []string
	e.handle("GET /v1/trunks", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") != "500" {
			t.Errorf("limit = %q", r.URL.Query().Get("limit"))
		}
		c := r.URL.Query().Get("cursor")
		cursors = append(cursors, c)
		switch c {
		case "":
			jsonAnswer(w, 200, "boot_A", page("t1", "c2"))
		case "c2":
			jsonAnswer(w, 200, "boot_A", page("t2", "c3"))
		default:
			jsonAnswer(w, 200, "boot_A", page("t3", ""))
		}
	})
	l, x, err := newClient(t, e, "").ListTrunks(context.Background())
	if err != nil || len(l.Items) != 3 || l.Items[0].Id != "t1" || l.Items[2].Id != "t3" || l.NextCursor != nil || x.Status != 200 {
		t.Fatalf("ListTrunks = %+v %+v %v", l, x, err)
	}
	if !slices.Equal(cursors, []string{"", "c2", "c3"}) {
		t.Fatalf("cursors = %q", cursors)
	}
}

// TestEdgeCalls covers the remaining control calls against the httptest edge: the method,
// path and decoded answer of each, and the typed 409 errors.
func TestEdgeCalls(t *testing.T) {
	const id = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	e := newFakeEdge(t)
	e.handle("POST /v1/trunks/vobiz-mumbai-1/check", func(w http.ResponseWriter, _ *http.Request) {
		jsonAnswer(w, 200, "boot_A", fixture(t, "trunk-check-response.json"))
	})
	var didBody []byte
	e.handle("PUT /v1/dids/+918047112233", func(w http.ResponseWriter, r *http.Request) {
		didBody, _ = io.ReadAll(r.Body)
		jsonAnswer(w, 201, "boot_A", fixture(t, "did-put-response.json"))
	})
	e.handle("DELETE /v1/dids/+918047112233", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	e.handle("DELETE /v1/trunks/airtel-pri-1", func(w http.ResponseWriter, _ *http.Request) {
		jsonAnswer(w, 409, "boot_A", []byte(`{"error":{"code":"conflict","message":"trunk is used by DIDs","sip_status":null,"retry_after_s":null,"details":{"did_count":2}}}`))
	})
	e.handle("DELETE /v1/calls/"+id, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	e.handle("POST /v1/calls/"+id+"/recording", func(w http.ResponseWriter, _ *http.Request) {
		jsonAnswer(w, 202, "boot_A", fixture(t, "call-recording-start-response.json"))
	})
	const busy = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y8"
	e.handle("POST /v1/calls/"+busy+"/recording", func(w http.ResponseWriter, _ *http.Request) {
		jsonAnswer(w, 409, "boot_A", fixture(t, "error-conflict.json"))
	})
	c := newClient(t, e, "")
	ctx := context.Background()

	cr, x, err := c.CheckTrunk(ctx, "vobiz-mumbai-1")
	if err != nil || cr.Result != "ok" || cr.TrunkId != "vobiz-mumbai-1" || x.Method != "POST" || x.Path != "/v1/trunks/vobiz-mumbai-1/check" {
		t.Fatalf("CheckTrunk = %+v %+v %v", cr, x, err)
	}
	d, x, err := c.PutDID(ctx, "+918047112233", api.DidPutRequest{TrunkId: "airtel-pri-1"})
	if err != nil || d.Number != "+918047112233" || x.Status != 201 || !bytes.Contains(didBody, []byte(`"trunk_id":"airtel-pri-1"`)) ||
		!bytes.Equal(x.ReqBody, didBody) {
		t.Fatalf("PutDID = %+v %+v %v (sent %s)", d, x, err, didBody)
	}
	if x, err := c.DeleteDID(ctx, "+918047112233"); err != nil || x.Status != 204 || x.Method != "DELETE" {
		t.Fatalf("DeleteDID = %+v %v", x, err)
	}
	// 409 conflict with details.did_count (DELETE /v1/trunks/{id} while DIDs use it).
	x, err = c.DeleteTrunk(ctx, "airtel-pri-1")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 409 || x.Err == nil || x.Err.Error.Code != "conflict" ||
		x.Err.Error.Details["did_count"] != float64(2) {
		t.Fatalf("DeleteTrunk 409 = %+v %v", x, err)
	}
	if x, err := c.Hangup(ctx, id); err != nil || x.Status != 202 || x.Path != "/v1/calls/"+id {
		t.Fatalf("Hangup = %+v %v", x, err)
	}
	rec, x, err := c.StartRecording(ctx, id)
	if err != nil || rec == nil || rec.Status != "recording" || x.Status != 202 {
		t.Fatalf("StartRecording = %+v %+v %v", rec, x, err)
	}
	// 409 with retry_after_s.
	rec, x, err = c.StartRecording(ctx, busy)
	if rec != nil || !errors.As(err, &se) || se.Status != 409 || x.Err == nil || x.Err.Error.RetryAfterS == nil ||
		*x.Err.Error.RetryAfterS != 10 {
		t.Fatalf("StartRecording 409 = %+v %+v %v", rec, x, err)
	}
}

// TestRunScraperTicks: with an injected interval, RunScraper scrapes repeatedly into the
// history and returns when its context ends.
func TestRunScraperTicks(t *testing.T) {
	e := newFakeEdge(t)
	var scrapes atomic.Int32
	metrics, err := os.ReadFile("testdata/metrics.txt")
	if err != nil {
		t.Fatal(err)
	}
	e.handle("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		scrapes.Add(1)
		_, _ = w.Write(metrics)
	})
	c, err := New(Options{ControlURL: e.srv.URL, OpsURL: e.srv.URL, Token: testToken, ScrapeInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.RunScraper(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(c.MetricsHistory()) < 3 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	cancel()
	<-done
	if n := len(c.MetricsHistory()); n < 3 || scrapes.Load() < 3 {
		t.Fatalf("history %d, scrapes %d", n, scrapes.Load())
	}
}
