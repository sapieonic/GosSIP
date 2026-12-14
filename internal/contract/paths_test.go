package contract

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	verrors "github.com/pb33f/libopenapi-validator/errors"

	controlapi "github.com/sapieonic/gossip/internal/control/api"
)

// TestNewSchemaSetErrors: a broken schema directory is refused with the file named, never
// half-loaded.
func TestNewSchemaSetErrors(t *testing.T) {
	ok := `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object"}`
	tests := []struct {
		name string
		fs   fstest.MapFS
		want string
	}{
		{"empty", fstest.MapFS{}, "no schemas found"},
		{"not json", fstest.MapFS{"a.json": {Data: []byte("{")}}, "a.json"},
		{"defs not an object", fstest.MapFS{"a.json": {Data: []byte(`{"$defs":[1]}`)}}, "a.json"},
		{"dangling ref", fstest.MapFS{"a.json": {Data: []byte(`{"$ref":"missing.json"}`)}}, "compiling a.json"},
		{"bad def", fstest.MapFS{
			"a.json": {Data: []byte(ok)},
			"b.json": {Data: []byte(`{"$defs":{"x":{"$ref":"nowhere.json#/y"}}}`)},
		}, "b.json#/$defs/x"},
		{"bad glob pattern dir", fstest.MapFS{"sub/a.json": {Data: []byte(ok)}}, "no schemas found"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewSchemaSet(tc.fs)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NewSchemaSet = %v, %v; want error with %q", s, err, tc.want)
			}
		})
	}
}

func TestSchemaSetNamesAndLookups(t *testing.T) {
	s, err := Schemas()
	if err != nil {
		t.Fatal(err)
	}
	names := s.Names()
	for i := 1; i < len(names); i++ {
		if names[i-1] >= names[i] {
			t.Fatalf("names not sorted: %q before %q", names[i-1], names[i])
		}
	}
	for _, want := range []string{"callback-hangup.json", "ws-mark.json#/$defs/from_edge", "common.json#/$defs/E164"} {
		found := false
		for _, n := range names {
			found = found || n == want
		}
		if !found {
			t.Errorf("Names lacks %q", want)
		}
	}
	if err := ValidateSchema("nope.json", []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "unknown schema") {
		t.Errorf("unknown schema: %v", err)
	}
	if err := ValidateSchema("schemas/common.json#/$defs/E164", []byte(`"+919812345678"`)); err != nil {
		t.Errorf("schemas/ prefix: %v", err)
	}
	var ce *Error
	if err := ValidateSchema("common.json#/$defs/E164", []byte(`"+9`)); !errors.As(err, &ce) || !strings.Contains(ce.Detail(), "not valid JSON") || ce.First().Rule != RuleInvalidJSON {
		t.Errorf("invalid instance: %v", err)
	}
	// The envelope schema is not a callback of its own.
	if err := ValidateCallback([]byte(`{"event":"envelope"}`)); err == nil || !strings.Contains(Detail(err), "unknown callback event") {
		t.Errorf("envelope as a callback: %v", err)
	}
	for _, body := range []string{`[]`, `{}`, `{"event":"teleport"}`} {
		if err := ValidateCallback([]byte(body)); err == nil {
			t.Errorf("callback %s accepted", body)
		}
		if err := ValidateFrame(EdgeToConsumer, []byte(body)); err == nil {
			t.Errorf("frame %s accepted", body)
		}
	}
	if err := ValidateFrame(EdgeToConsumer, []byte(`{"event":"clear"}`)); err == nil || !strings.Contains(Detail(err), "edge_to_consumer") {
		t.Errorf("clear from the edge: %v", err)
	}
	if Direction(9).String() != "Direction(9)" || ConsumerToEdge.String() != "consumer_to_edge" {
		t.Error("Direction.String")
	}
}

func TestOpenAPIDocument(t *testing.T) {
	if _, err := NewOpenAPI([]byte("not: [valid")); err == nil {
		t.Error("invalid YAML accepted")
	}
	o, err := ControlAPI()
	if err != nil {
		t.Fatal(err)
	}
	if o.Model() == nil || o.Model().Paths == nil || o.Document() == nil {
		t.Fatal("model or document missing")
	}
	if err := o.ValidateDocument(); err != nil {
		t.Errorf("embedded document invalid: %v", err)
	}
	if err := o.ValidateComponent("NoSuchSchema", []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "unknown component") {
		t.Errorf("unknown component: %v", err)
	}
	if err := ValidateComponent("#/components/schemas/DrainRequest", []byte(`{"deadline_s":-1}`)); err == nil {
		t.Error("negative deadline_s accepted")
	}

	bad, err := NewOpenAPI([]byte(`openapi: 3.1.0
info: {title: x, version: "1"}
paths: {}
components: {}
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.ValidateComponent("X", []byte(`{}`)); err == nil {
		t.Errorf("document without schemas: %v", err)
	}
	broken, err := NewOpenAPI([]byte(`openapi: 3.1.0
info: {title: x}
paths: {"/x": {get: {responses: {"200": {description: 5}}}}}
`))
	if err == nil {
		if err := broken.ValidateDocument(); err == nil {
			t.Error("document missing info.version validated")
		}
	}
	_ = controlapi.Spec
}

// TestFromValidatorErrors: every shape of validator error becomes a located violation; nil
// entries are skipped.
func TestFromValidatorErrors(t *testing.T) {
	e := fromValidatorErrors("GET /v1/x", []*verrors.ValidationError{
		nil,
		{Message: "missing header", Reason: "header X is required", ParameterName: "X", ValidationSubType: "header"},
		{Message: "same", Reason: "same"},
		{ParameterName: "limit", ValidationSubType: "query", SchemaValidationErrors: []*verrors.SchemaValidationFailure{
			nil,
			{Reason: "must be >= 1"},
		}},
		{SchemaValidationErrors: []*verrors.SchemaValidationFailure{
			{Reason: "bad", InstancePath: []string{"a/b", "c~d"}},
			{Reason: "field", FieldPath: "$.x"},
			{Reason: "'x?token=t' does not match", InstancePath: []string{"u"}, KeywordLocation: "/properties/u/$ref/pattern"},
			{Reason: "odd", InstancePath: []string{"v"}, KeywordLocation: "/properties/v/'quoted value'"},
		}},
		{Message: "POST Path '/v1/./x' not found", ValidationType: "path", ValidationSubType: "missing"},
		{Message: "bad type", ValidationType: "request", ValidationSubType: "contentType"},
	})
	want := []Violation{
		{Location: "header X", Rule: RuleInvalid, Reason: "missing header: header X is required"},
		{Location: "", Rule: RuleInvalid, Reason: "same"},
		{Location: "query limit", Rule: RuleInvalid, Reason: "must be >= 1"},
		{Location: "/a~1b/c~0d", Rule: RuleInvalid, Reason: "bad"},
		{Location: "$.x", Rule: RuleInvalid, Reason: "field"},
		{Location: "/u", Rule: "pattern", Reason: "'x?token=t' does not match"},
		{Location: "/v", Rule: RuleInvalid, Reason: "odd"},
		{Location: "path", Rule: RuleUnknownPath, Reason: "POST Path '/v1/./x' not found"},
		{Location: "", Rule: RuleContentType, Reason: "bad type"},
	}
	if len(e.Violations) != len(want) {
		t.Fatalf("violations %+v", e.Violations)
	}
	for i := range want {
		if e.Violations[i] != want[i] {
			t.Errorf("violation %d = %+v, want %+v", i, e.Violations[i], want[i])
		}
	}
	// Error never holds a Reason (they quote values); Detail does. "u" is not a property
	// name of the contract, so Error shows it as "*".
	if strings.Contains(e.Error(), "token") || strings.Contains(e.Error(), "not found") ||
		!strings.Contains(e.Error(), "/*: pattern") || !strings.Contains(e.Detail(), "token=t") {
		t.Errorf("Error %q / Detail %q", e.Error(), e.Detail())
	}
}

// TestHTTPValidatorParameterErrors: request parameters (path, query, header) that break
// the document are reported with their location, not only body errors.
func TestHTTPValidatorParameterErrors(t *testing.T) {
	v, err := NewControlAPIValidator()
	if err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"/v1/trunks?limit=0", "/v1/trunks?limit=abc", "/v1/calls/not-a-call-id"} {
		r, _ := http.NewRequest(http.MethodGet, "http://edge"+url, nil)
		err := v.ValidateRequest(r)
		var ce *Error
		if !errors.As(err, &ce) || len(ce.Violations) == 0 {
			t.Errorf("GET %s: %v", url, err)
			continue
		}
		if ce.First().Reason == "" {
			t.Errorf("GET %s: violation without a reason: %+v", url, ce)
		}
	}
}

// Error, which is logged, names a location only by the contract's own property names and
// array indexes: a key the client chose in a map-shaped field (stream_params) is shown as
// "*", and Detail, for tests, keeps it (review nit 10, ADR 0040).
func TestErrorLocationHidesClientChosenKeys(t *testing.T) {
	e := &Error{Subject: "POST /v1/calls", Violations: []Violation{
		{Location: "/stream_params/sk_live_SECRET~1x", Rule: "maxLength", Reason: "too long"},
		{Location: "/callback_urls/default", Rule: "format", Reason: "bad"},
		{Location: "/codecs/0", Rule: "enum", Reason: "bad"},
		{Location: "$.stream_params.sk_live_SECRET", Rule: "maxLength", Reason: "too long"},
		{Location: "query limit", Rule: RuleInvalid, Reason: "bad"},
	}}
	got := e.Error()
	if strings.Contains(got, "SECRET") {
		t.Fatalf("Error %q carries a client-chosen key", got)
	}
	for _, want := range []string{"/stream_params/*: maxLength", "/callback_urls/default: format", "/codecs/0: enum",
		"$.stream_params.*: maxLength", "query limit: invalid"} {
		if !strings.Contains(got, want) {
			t.Errorf("Error %q lacks %q", got, want)
		}
	}
	if !strings.Contains(e.Detail(), "sk_live_SECRET") {
		t.Errorf("Detail %q lost the location", e.Detail())
	}
}
