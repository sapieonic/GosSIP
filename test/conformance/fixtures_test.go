package conformance

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/contract"
)

const apiDir = "../../api"

type indexEntry struct {
	Fixture    string `json:"fixture"`
	Kind       string `json:"kind"`
	Schema     string `json:"schema"`
	OpenAPI    string `json:"openapi"`
	HTTPStatus int    `json:"http_status"`
	Direction  string `json:"direction"`
	Note       string `json:"note"`
}

var knownKinds = map[string]bool{
	"callback": true, "inbound_offer_response": true, "ws_frame": true, "request": true,
	"response": true, "error": true, "signing_vectors": true, "failure_mapping": true,
}

func readIndex(t *testing.T) []indexEntry {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(apiDir, "fixtures", "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var top struct {
		Version  string       `json:"version"`
		About    string       `json:"about"`
		Fixtures []indexEntry `json:"fixtures"`
	}
	if err := dec.Decode(&top); err != nil {
		t.Fatalf("index.json: %v", err)
	}
	if len(top.Fixtures) == 0 {
		t.Fatal("index.json lists no fixtures")
	}
	return top.Fixtures
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(apiDir, "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// validateEntry checks one fixture body against what its index entry names.
func validateEntry(e indexEntry, body []byte) error {
	switch {
	case e.Schema != "":
		return contract.ValidateSchema(e.Schema, body)
	case e.OpenAPI != "":
		return contract.ValidateComponent(e.OpenAPI, body)
	}
	return nil
}

func TestFixturesValidate(t *testing.T) {
	index := readIndex(t)
	byName := map[string]indexEntry{}
	for _, e := range index {
		if _, dup := byName[e.Fixture]; dup {
			t.Errorf("index.json lists %s twice", e.Fixture)
		}
		byName[e.Fixture] = e
	}

	t.Run("index_matches_disk", func(t *testing.T) {
		files, err := filepath.Glob(filepath.Join(apiDir, "fixtures", "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		onDisk := map[string]bool{}
		for _, f := range files {
			if b := filepath.Base(f); b != "index.json" {
				onDisk[b] = true
			}
		}
		for name := range onDisk {
			if _, ok := byName[name]; !ok {
				t.Errorf("%s is on disk but not in index.json", name)
			}
		}
		for name := range byName {
			if !onDisk[name] {
				t.Errorf("%s is in index.json but not on disk", name)
			}
		}
	})

	for _, e := range index {
		t.Run(strings.TrimSuffix(e.Fixture, ".json"), func(t *testing.T) {
			if !knownKinds[e.Kind] {
				t.Fatalf("unknown kind %q", e.Kind)
			}
			body := readFixture(t, e.Fixture)
			if !json.Valid(body) {
				t.Fatal("not valid JSON")
			}
			switch e.Kind {
			case "signing_vectors", "failure_mapping":
				if e.Schema != "" || e.OpenAPI != "" {
					t.Errorf("%s fixtures have no schema", e.Kind)
				}
				return
			case "request", "response":
				if e.OpenAPI == "" {
					t.Fatal("control API fixture without an openapi pointer")
				}
			default:
				if e.Schema == "" {
					t.Fatal("fixture without a schema")
				}
			}
			if (e.Kind == "response" || e.Kind == "error") && e.HTTPStatus == 0 {
				t.Error("response fixture without http_status")
			}
			if err := validateEntry(e, body); err != nil {
				t.Fatal(err)
			}
			// The kind-specific helpers other packages use must agree with the index.
			switch e.Kind {
			case "callback":
				if err := contract.ValidateCallback(body); err != nil {
					t.Errorf("ValidateCallback: %v", err)
				}
			case "ws_frame":
				dir := contract.EdgeToConsumer
				if e.Direction == "consumer_to_edge" {
					dir = contract.ConsumerToEdge
				}
				if err := contract.ValidateFrame(dir, body); err != nil {
					t.Errorf("ValidateFrame: %v", err)
				}
			}
		})
	}

	fm := readFailureMapping(t)

	t.Run("error_code_fixtures", func(t *testing.T) {
		for code, status := range fm.ErrorHTTPStatus {
			name := "error-" + code + ".json"
			e, ok := byName[name]
			if !ok {
				t.Errorf("no fixture %s for error code %s", name, code)
				continue
			}
			if e.HTTPStatus != status {
				t.Errorf("%s: http_status %d, failure mapping says %d", name, e.HTTPStatus, status)
			}
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(readFixture(t, name), &body); err != nil || body.Error.Code != code {
				t.Errorf("%s: error.code is %q, want %q (%v)", name, body.Error.Code, code, err)
			}
		}
		for name, e := range byName {
			if e.Kind == "error" {
				// error-<code>.json, or error-<code>-<variant>.json for a code whose
				// details have a shape of their own (codes never contain '-').
				code, variant, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(name, "error-"), ".json"), "-")
				status, ok := fm.ErrorHTTPStatus[code]
				if !ok {
					t.Errorf("%s: code %q is not in failure-mapping.json", name, code)
					continue
				}
				if variant == "" {
					continue
				}
				if e.HTTPStatus != status {
					t.Errorf("%s: http_status %d, failure mapping says %d", name, e.HTTPStatus, status)
				}
				var body struct {
					Error struct {
						Code    string         `json:"code"`
						Details map[string]any `json:"details"`
					} `json:"error"`
				}
				if err := json.Unmarshal(readFixture(t, name), &body); err != nil || body.Error.Code != code {
					t.Errorf("%s: error.code is %q, want %q (%v)", name, body.Error.Code, code, err)
				}
				if body.Error.Details["reason"] != variant && body.Error.Details["problem"] != variant {
					t.Errorf("%s: details carry neither reason nor problem %q: %v", name, variant, body.Error.Details)
				}
			}
		}
	})

	t.Run("outcomes_in_failure_mapping", func(t *testing.T) {
		type pair struct{ status, reason string }
		known := map[pair]bool{}
		for _, r := range fm.CallOutcomes {
			known[pair{r.ExpectStatus, deref(r.ExpectReason)}] = true
		}
		for name := range byName {
			if !strings.HasPrefix(name, "callback-hangup") && !strings.HasPrefix(name, "callback-inbound-status") {
				continue
			}
			var b struct {
				Status string  `json:"status"`
				Reason *string `json:"reason"`
			}
			if err := json.Unmarshal(readFixture(t, name), &b); err != nil {
				t.Fatal(err)
			}
			if !known[pair{b.Status, deref(b.Reason)}] {
				t.Errorf("%s: (%s, %s) is not a row of failure-mapping.json", name, b.Status, deref(b.Reason))
			}
		}
	})

	t.Run("openapi_external_values_exist", func(t *testing.T) {
		src, err := os.ReadFile(filepath.Join(apiDir, "openapi.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		re := regexp.MustCompile(`externalValue:\s*(\S+?)\s*[}\n]`)
		matches := re.FindAllSubmatch(src, -1)
		if len(matches) == 0 {
			t.Fatal("no externalValue examples found")
		}
		for _, m := range matches {
			if _, err := os.Stat(filepath.Join(apiDir, string(m[1]))); err != nil {
				t.Errorf("externalValue %s: %v", m[1], err)
			}
		}
	})

	t.Run("negative_mutations", func(t *testing.T) {
		for _, m := range mutations {
			t.Run(m.name, func(t *testing.T) {
				e, ok := byName[m.fixture]
				if !ok {
					t.Fatalf("fixture %s not in index", m.fixture)
				}
				var doc map[string]any
				if err := json.Unmarshal(readFixture(t, m.fixture), &doc); err != nil {
					t.Fatal(err)
				}
				m.mutate(doc)
				body, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				err = validateEntry(e, body)
				if m.valid && err != nil {
					t.Fatalf("mutation should still validate: %v", err)
				}
				if !m.valid && err == nil {
					t.Fatal("mutated fixture still validates")
				}
			})
		}
	})
}

type mutation struct {
	name    string
	fixture string
	mutate  func(map[string]any)
	valid   bool // true: the change is allowed by the contract
}

var mutations = []mutation{
	{name: "clear_unknown_field", fixture: "ws-clear.json", mutate: func(d map[string]any) { d["extra"] = 1 }},
	{name: "edge_media_payload_not_160_bytes", fixture: "ws-media-from-edge.json", mutate: func(d map[string]any) {
		p := d["payload"].(string)
		d["payload"] = p[:len(p)-4]
	}},
	{name: "reject_with_3xx", fixture: "inbound-offer-response-reject.json", mutate: func(d map[string]any) { d["sip_status"] = 302 }},
	{name: "stream_url_not_ws", fixture: "inbound-offer-response-stream.json", mutate: func(d map[string]any) { d["stream_url"] = "http://x" }},
	{name: "to_not_e164", fixture: "call-create-request.json", mutate: func(d map[string]any) { d["to"] = "09812345678" }},
	{name: "unknown_request_field", fixture: "call-create-request.json", mutate: func(d map[string]any) { d["sip_headers"] = map[string]any{} }},
	{name: "missing_required_request_field", fixture: "call-create-request.json", mutate: func(d map[string]any) { delete(d, "trunk_id") }},
	{name: "digest_without_password", fixture: "trunk-put-request.json", mutate: func(d map[string]any) {
		d["auth"] = map[string]any{"mode": "digest", "username": "u"}
	}},
	{name: "register_with_ip_auth", fixture: "trunk-put-request.json", mutate: func(d map[string]any) { d["auth"] = map[string]any{"mode": "ip"} }},
	{name: "call_bad_state", fixture: "call-create-response.json", mutate: func(d map[string]any) { d["state"] = "exploded" }},
	{name: "call_missing_nullable_field", fixture: "call-get-response-ended.json", mutate: func(d map[string]any) { delete(d, "sip_status") }},
	{name: "hangup_unknown_status", fixture: "callback-hangup-busy.json", mutate: func(d map[string]any) { d["status"] = "rejected" }},
	{name: "hangup_timestamp_without_ms", fixture: "callback-hangup-busy.json", mutate: func(d map[string]any) { d["occurred_at"] = "2026-12-08T10:15:06Z" }},
	{name: "hangup_sip_status_string", fixture: "callback-hangup-busy.json", mutate: func(d map[string]any) { d["sip_status"] = "486" }},
	{name: "callback_bad_call_id", fixture: "callback-answer.json", mutate: func(d map[string]any) { d["call_id"] = "call_123" }},
	{name: "edge_started_without_boot_id", fixture: "callback-edge-started.json", mutate: func(d map[string]any) { delete(d, "boot_id") }},
	{name: "edge_started_bad_boot_id", fixture: "callback-edge-started.json", mutate: func(d map[string]any) { d["boot_id"] = "boot_1" }},
	{name: "edge_started_other_event_name", fixture: "callback-edge-started.json", mutate: func(d map[string]any) { d["event"] = "hangup" }},
	{name: "unknown_error_code", fixture: "error-not_found.json", mutate: func(d map[string]any) {
		d["error"].(map[string]any)["code"] = "gone"
	}},
	{name: "consumer_mark_with_edge_fields", fixture: "ws-mark-from-consumer.json", mutate: func(d map[string]any) { d["cleared"] = true }},
	{name: "edge_accepts_unknown_callback_field", fixture: "callback-ringing.json", valid: true, mutate: func(d map[string]any) {
		d["unknown_future_field"] = true
	}},
	{name: "edge_accepts_unknown_start_field", fixture: "ws-start.json", valid: true, mutate: func(d map[string]any) {
		d["unknown_future_field"] = "x"
	}},
}

type failureMapping struct {
	ErrorHTTPStatus map[string]int `json:"error_http_status"`
	CallOutcomes    []struct {
		ExpectStatus string  `json:"expect_status"`
		ExpectReason *string `json:"expect_reason"`
	} `json:"call_outcomes"`
}

func readFailureMapping(t *testing.T) failureMapping {
	t.Helper()
	var fm failureMapping
	if err := json.Unmarshal(readFixture(t, "failure-mapping.json"), &fm); err != nil {
		t.Fatal(err)
	}
	if len(fm.ErrorHTTPStatus) == 0 || len(fm.CallOutcomes) == 0 {
		t.Fatal("failure-mapping.json has no error codes or outcomes")
	}
	return fm
}

func deref(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}
