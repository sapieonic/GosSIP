package contract

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	apifiles "github.com/sapieonic/gossip/api"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := fs.ReadFile(apifiles.Files, "fixtures/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestValidateSchema(t *testing.T) {
	tests := []struct {
		name    string
		schema  string
		doc     string
		wantErr string // substring; "" means valid
	}{
		{"fixture ok", "callback-ringing.json", string(fixture(t, "callback-ringing.json")), ""},
		{"schemas prefix ok", "schemas/callback-ringing.json", string(fixture(t, "callback-ringing.json")), ""},
		{"defs fragment", "ws-mark.json#/$defs/from_consumer", `{"event":"mark","name":"a"}`, ""},
		{"defs fragment rejects", "ws-mark.json#/$defs/from_consumer", `{"event":"mark","name":""}`, "/name"},
		{"common def", "common.json#/$defs/E164", `"+919812345678"`, ""},
		{"common def rejects", "common.json#/$defs/E164", `"0981"`, "does not match pattern"},
		{"unknown schema", "nope.json", `{}`, "unknown schema"},
		{"not json", "ws-clear.json", `{`, "not valid JSON"},
		{"trailing garbage", "ws-clear.json", `{"event":"clear"} x`, "not valid JSON"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSchema(tc.schema, []byte(tc.doc))
			checkErr(t, err, tc.wantErr)
		})
	}
}

func TestValidateCallback(t *testing.T) {
	tests := []struct {
		name, doc, wantErr string
	}{
		{"hangup", string(fixture(t, "callback-hangup-busy.json")), ""},
		{"inbound offer", string(fixture(t, "callback-inbound-offer.json")), ""},
		{"missing event", `{"a":1}`, "missing event"},
		{"unknown event", `{"event":"exploded"}`, "unknown callback event"},
		{"envelope is not an event", `{"event":"envelope"}`, "unknown callback event"},
		{"not an object", `[1]`, "not a JSON object"},
		{"invalid body", `{"event":"ringing"}`, "callback-ringing.json"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checkErr(t, ValidateCallback([]byte(tc.doc)), tc.wantErr)
		})
	}
}

func TestValidateFrame(t *testing.T) {
	tests := []struct {
		name    string
		dir     Direction
		doc     string
		wantErr string
	}{
		{"start from edge", EdgeToConsumer, string(fixture(t, "ws-start.json")), ""},
		{"media from consumer", ConsumerToEdge, string(fixture(t, "ws-media-from-consumer.json")), ""},
		{"media from edge", EdgeToConsumer, string(fixture(t, "ws-media-from-edge.json")), ""},
		{"edge media sent as consumer", ConsumerToEdge, string(fixture(t, "ws-media-from-edge.json")), "additional"},
		{"clear from edge", EdgeToConsumer, `{"event":"clear"}`, "not sent edge_to_consumer"},
		{"start from consumer", ConsumerToEdge, string(fixture(t, "ws-start.json")), "not sent consumer_to_edge"},
		{"unknown event", ConsumerToEdge, `{"event":"hello"}`, "not sent"},
		{"bad direction", Direction(9), `{"event":"clear"}`, "Direction(9)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checkErr(t, ValidateFrame(tc.dir, []byte(tc.doc)), tc.wantErr)
		})
	}
}

func TestValidateComponent(t *testing.T) {
	checkErr(t, ValidateComponent("#/components/schemas/Call", fixture(t, "call-create-response.json")), "")
	checkErr(t, ValidateComponent("TrunkPutRequest", fixture(t, "trunk-put-request.json")), "")
	checkErr(t, ValidateComponent("Call", []byte(`{"id":"x"}`)), "#/components/schemas/Call")
	checkErr(t, ValidateComponent("Nope", []byte(`{}`)), "unknown component")
}

func TestErrorFormatting(t *testing.T) {
	err := ValidateSchema("ws-clear.json", []byte(`{"event":"clear","extra":1}`))
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("got %T, want *Error", err)
	}
	if ce.Subject != "ws-clear.json" || len(ce.Violations) == 0 {
		t.Fatalf("unexpected error %+v", ce)
	}
	if !strings.HasPrefix(err.Error(), "contract: ws-clear.json: ") {
		t.Errorf("Error() = %q", err.Error())
	}
	if (&Error{Subject: "x"}).Error() != "contract: x: invalid" {
		t.Error("empty violations not reported as invalid")
	}
	if (&Error{}).First() != (Violation{}) {
		t.Error("First of empty error not zero")
	}
}

func newCreateCall(t *testing.T, body []byte) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/calls", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer test-token")
	r.Header.Set("Idempotency-Key", "dial-lead-48213-attempt-1")
	return r
}

func TestHTTPValidator(t *testing.T) {
	v, err := NewControlAPIValidator()
	if err != nil {
		t.Fatal(err)
	}
	good := fixture(t, "call-create-request.json")

	t.Run("request ok and body still readable", func(t *testing.T) {
		r := newCreateCall(t, good)
		if err := v.ValidateRequest(r); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(r.Body); err != nil || !bytes.Equal(buf.Bytes(), good) {
			t.Fatalf("body not restored (%v)", err)
		}
	})
	t.Run("request unknown field", func(t *testing.T) {
		bad := bytes.Replace(good, []byte(`{`), []byte(`{"extra":1,`), 1)
		checkErr(t, v.ValidateRequest(newCreateCall(t, bad)), "POST /v1/calls")
	})
	t.Run("response ok", func(t *testing.T) {
		req := newCreateCall(t, good)
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		rec.Header().Set("X-Gossip-Boot-Id", "boot_01KBZ3V8Q6W2M5N7P9R1T3X5Y7")
		rec.WriteHeader(http.StatusCreated)
		_, _ = rec.Write(fixture(t, "call-create-response.json"))
		res := rec.Result()
		defer func() { _ = res.Body.Close() }()
		if err := v.ValidateResponse(req, res); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("response bad body", func(t *testing.T) {
		req := newCreateCall(t, good)
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		rec.WriteHeader(http.StatusCreated)
		_, _ = rec.Write([]byte(`{"id":"call_x"}`))
		res := rec.Result()
		defer func() { _ = res.Body.Close() }()
		checkErr(t, v.ValidateResponse(req, res), "response")
	})
}

func TestMiddleware(t *testing.T) {
	v, err := NewControlAPIValidator()
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu      sync.Mutex
		reached int
		invalid []*Error
	)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		reached++
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	h := v.Middleware(func(w http.ResponseWriter, _ *http.Request, e *Error) {
		mu.Lock()
		invalid = append(invalid, e)
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
	})(next)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newCreateCall(t, fixture(t, "call-create-request.json")))
	if rec.Code != http.StatusNoContent || reached != 1 {
		t.Fatalf("valid request: code %d, reached %d", rec.Code, reached)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, newCreateCall(t, []byte(`{"to":"x"}`)))
	if rec.Code != http.StatusBadRequest || reached != 1 || len(invalid) != 1 {
		t.Fatalf("invalid request: code %d, reached %d, invalid %d", rec.Code, reached, len(invalid))
	}
	if invalid[0].First().Reason == "" {
		t.Errorf("no reason in %v", invalid[0])
	}
}

func checkErr(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("no error, want one containing %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err.Error(), want)
	}
}

// Validators are built concurrently by edges started side by side (e2e) and must not race
// on the shared document model.
func TestNewControlAPIValidatorConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, err := NewControlAPIValidator(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}
