package fakeconsumer

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/sapieonic/gossip/internal/control/api"
)

const bootID = "boot_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"

// fakeEdgeAPI serves canned control API answers and records the requests it got.
func fakeEdgeAPI(t *testing.T) (*httptest.Server, func() []*http.Request) {
	var (
		mu   sync.Mutex
		reqs []*http.Request
	)
	reply := func(w http.ResponseWriter, status int, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Gossip-Boot-Id", bootID)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/v1/calls/"+callA)
		reply(w, http.StatusCreated, fixture(t, "call-create-response.json"))
	})
	mux.HandleFunc("GET /v1/calls/{id}", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, []byte(`{"id":"call_x"}`)) // breaks the Call schema
	})
	mux.HandleFunc("DELETE /v1/calls/{id}", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusNotFound, fixture(t, "error-not_found.json"))
	})
	mux.HandleFunc("GET /v1/calls/{id}/recording", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://127.0.0.1:1/presigned")
		w.Header().Set("X-Gossip-Boot-Id", bootID)
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("PUT /v1/trunks/{id}", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, fixture(t, "trunk-put-response.json"))
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r.Clone(r.Context()))
		mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []*http.Request {
		mu.Lock()
		defer mu.Unlock()
		return append([]*http.Request(nil), reqs...)
	}
}

func TestControlClient(t *testing.T) {
	srv, reqs := fakeEdgeAPI(t)
	c := New(t, Options{Token: "tok-agency"})
	ctl := c.Control(srv.URL)
	ctx := ctxT(t)

	res, err := ctl.Dial(ctx, api.CallCreateRequest{
		To: "+919812345678", From: "+918045671234", TrunkId: "vobiz-mumbai-1", StreamUrl: c.StreamURL("a"),
	}, "idem-1")
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode() != http.StatusCreated || res.JSON201 == nil || res.JSON201.Id != callA {
		t.Fatalf("dial: %d %s", res.StatusCode(), res.Body)
	}
	r := reqs()[0]
	if r.Header.Get("Authorization") != "Bearer tok-agency" || r.Header.Get("Idempotency-Key") != "idem-1" {
		t.Fatalf("headers %v", r.Header)
	}

	del, err := ctl.Hangup(ctx, callA)
	if err != nil || del.StatusCode() != http.StatusNotFound || del.JSON404 == nil {
		t.Fatalf("hangup: %v %+v", err, del)
	}
	rec, err := ctl.GetRecordingWithResponse(ctx, callA)
	if err != nil || rec.StatusCode() != http.StatusFound {
		t.Fatalf("recording: %v %+v", err, rec)
	}
	tr, err := ctl.PutTrunk(ctx, "vobiz-mumbai-1", api.TrunkPutRequest{})
	if err != nil || tr.StatusCode() != http.StatusOK {
		t.Fatalf("trunk: %v %+v", err, tr)
	}
	if v := c.Violations(); len(v) != 0 {
		t.Fatalf("violations %v", v)
	}

	got, err := ctl.GetCall(ctx, callA)
	if err != nil || got.StatusCode() != http.StatusOK {
		t.Fatalf("get: %v", err)
	}
	vs := c.TakeViolations()
	if len(vs) != 1 || !strings.Contains(vs[0].Msg, "breaks the OpenAPI contract") || !strings.HasPrefix(vs[0].Where, "control GET") {
		t.Fatalf("violations %v", vs)
	}

	code, body, err := c.ControlWithToken(srv.URL, "").Do(ctx, http.MethodPost, "/v1/calls", []byte(`{}`), nil)
	if err != nil || code != http.StatusCreated || len(body) == 0 {
		t.Fatalf("raw: %d %v", code, err)
	}
	if last := reqs()[len(reqs())-1]; last.Header.Get("Authorization") != "" {
		t.Fatal("token sent by an empty-token client")
	}
}
