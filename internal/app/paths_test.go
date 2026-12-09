package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/control"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
)

func startApp(t *testing.T, mutate func(*Options)) *App {
	t.Helper()
	opts := testOptions()
	if mutate != nil {
		mutate(&opts)
	}
	a, err := New(testConfig(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	return a
}

// TestAccessorsAndDrain: the diagnostics accessors return the live components, and Drain
// is what POST /v1/admin/drain does (health and the drain gauge follow).
func TestAccessorsAndDrain(t *testing.T) {
	a := startApp(t, nil)
	if a.Metrics() == nil || a.Trunks() == nil || a.Calls() == nil {
		t.Fatal("accessor returned nil")
	}
	rec := httptest.NewRecorder()
	a.MetricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("healthz %d", rec.Code)
	}
	st := a.Drain(time.Now().Add(time.Minute))
	if st.ActiveCalls != 0 || st.StartedAt.IsZero() {
		t.Errorf("drain status %+v", st)
	}
	code, body := do(t, http.MethodGet, a.ControlURL()+"/v1/health", adminTok, "")
	if code != 200 || !strings.Contains(body, `"draining":true`) {
		t.Errorf("health while draining: %d %s", code, body)
	}
	if _, body := do(t, http.MethodGet, a.OpsURL()+"/metrics", "", ""); !strings.Contains(body, `sip_drain_state{consumer="none"} 1`) {
		t.Errorf("drain gauge not 1:\n%s", body)
	}
}

// TestTrunkAndDIDAdaptersPaging: the control adapters page through the registry and the
// DID table with cursors, delete, and report a missing DID as not found.
func TestTrunkAndDIDAdaptersPaging(t *testing.T) {
	a := startApp(t, nil)
	tapi, dapi := trunkAPI{r: a.trunks}, didAPI{t: a.dids}
	ctx := context.Background()
	port := 5099
	for i := range 5 {
		if _, created, err := tapi.Put(ctx, "agency", fmt.Sprintf("t%d", i), api.TrunkPutRequest{
			Host: "127.0.0.1", Port: &port, Transport: "udp", Auth: api.TrunkAuthInput{Mode: "ip"},
			NumberFormat: "e164_plus", CallerIdHeader: "from", MaxChannels: 1, Cps: 1,
			Options: &api.TrunkOptions{Enabled: new(bool)},
		}); err != nil || !created {
			t.Fatalf("put t%d: %v %v", i, err, created)
		}
	}
	var ids []string
	cursor := ""
	for pages := 0; ; pages++ {
		l, err := tapi.List(ctx, "agency", control.Page{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, tr := range l.Items {
			ids = append(ids, tr.Id)
		}
		if l.NextCursor == nil {
			break
		}
		cursor = *l.NextCursor
		if pages > 5 {
			t.Fatal("paging does not end")
		}
	}
	if strings.Join(ids, ",") != "t0,t1,t2,t3,t4" {
		t.Errorf("paged trunks %v", ids)
	}
	if _, err := tapi.List(ctx, "agency", control.Page{Limit: 2, Cursor: "garbage"}); err == nil {
		t.Error("bad cursor accepted")
	}
	if h := tapi.Health(ctx, "agency", false); len(h) != 5 {
		t.Errorf("consumer health view %d trunks", len(h))
	}
	if h := tapi.Health(ctx, "voice-core", false); len(h) != 0 {
		t.Errorf("another consumer's health view %d trunks", len(h))
	}
	if h := tapi.Health(ctx, "", true); len(h) != 5 {
		t.Errorf("admin health view %d trunks", len(h))
	}
	if _, err := tapi.Check(ctx, "agency", "missing"); !isCode(err, core.ErrNotFound) {
		t.Errorf("check missing: %v", err)
	}
	if err := tapi.Delete(ctx, "agency", "t4"); err != nil {
		t.Fatal(err)
	}
	if err := tapi.Delete(ctx, "agency", "t4"); !isCode(err, core.ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}

	offer := "http://127.0.0.1:1/offer"
	if _, created, err := dapi.Put(ctx, "agency", "+918000000001", api.DidPutRequest{TrunkId: "t0", OfferUrl: &offer}); err != nil || !created {
		t.Fatalf("put DID: %v", err)
	}
	if err := tapi.Delete(ctx, "agency", "t0"); !isCode(err, core.ErrConflict) {
		t.Errorf("delete of a trunk with a DID: %v", err)
	}
	if _, err := dapi.Get(ctx, "voice-core", "+918000000001"); !isCode(err, core.ErrNotFound) {
		t.Errorf("another consumer's DID: %v", err)
	}
	if _, err := dapi.List(ctx, "agency", control.DIDFilter{Limit: 10, Cursor: "garbage"}); err == nil {
		t.Error("bad DID cursor accepted")
	}
	if err := dapi.Delete(ctx, "agency", "+918000000001"); err != nil {
		t.Fatal(err)
	}
	if err := dapi.Delete(ctx, "agency", "+918000000001"); !isCode(err, core.ErrNotFound) {
		t.Errorf("second DID delete: %v", err)
	}
}

func isCode(err error, c core.ErrorCode) bool {
	var ce *control.Error
	return errors.As(err, &ce) && ce.Code == c
}

type storeObs struct {
	nopObserver
	failed int
}

func (s *storeObs) StoreFailed(callbacks.StoreOp, callbacks.Delivery, error) { s.failed++ }

// TestShutdownDropsForwardsStoreFailures: outbox failures reach an observer that counts
// them, and are ignored by one that does not.
func TestShutdownDropsForwardsStoreFailures(t *testing.T) {
	so := &storeObs{}
	(&shutdownDrops{next: so}).StoreFailed(callbacks.StoreSave, callbacks.Delivery{}, errors.New("disk"))
	if so.failed != 1 {
		t.Errorf("store failures forwarded %d", so.failed)
	}
	(&shutdownDrops{next: &nopObserver{}}).StoreFailed(callbacks.StoreSave, callbacks.Delivery{}, errors.New("disk"))
}

// TestRecodeErrors: a value that cannot be converted is an error, not a zero value.
func TestRecodeErrors(t *testing.T) {
	if _, err := recode[api.Trunk](make(chan int)); err == nil {
		t.Error("unmarshalable input accepted")
	}
	if _, err := recode[api.Trunk](map[string]any{"max_channels": "many"}); err == nil {
		t.Error("mismatched shape accepted")
	}
}

// TestNewWithDefaultObjectStore builds the production S3 store when no ObjectStore is
// given; nothing is contacted until a recording is uploaded.
func TestNewWithDefaultObjectStore(t *testing.T) {
	t.Setenv("AWS_REGION", "ap-south-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	opts := testOptions()
	opts.ObjectStore = nil
	a, err := New(testConfig(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	if a.store == nil {
		t.Error("no object store")
	}
	_ = a.Stop(context.Background())
}
