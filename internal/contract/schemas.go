package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	apifiles "github.com/sapieonic/gossip/api"
)

// schemaBase is the base URL the embedded schemas are registered under. The schemas carry no
// $id; their relative references (common.json#/$defs/...) resolve against this base. Nothing
// is ever fetched from it.
const schemaBase = "https://contract.gossip.invalid/schemas/"

// Direction says who sends a media WebSocket frame.
type Direction int

// Frame directions.
const (
	EdgeToConsumer Direction = iota + 1
	ConsumerToEdge
)

func (d Direction) String() string {
	switch d {
	case EdgeToConsumer:
		return "edge_to_consumer"
	case ConsumerToEdge:
		return "consumer_to_edge"
	default:
		return fmt.Sprintf("Direction(%d)", int(d))
	}
}

// frameDefs lists, per frame event and direction, the schema that frame must match.
var frameDefs = map[string]map[Direction]string{
	"start": {EdgeToConsumer: "ws-start.json"},
	"media": {EdgeToConsumer: "ws-media.json#/$defs/from_edge", ConsumerToEdge: "ws-media.json#/$defs/from_consumer"},
	"dtmf":  {EdgeToConsumer: "ws-dtmf.json"},
	"mark":  {EdgeToConsumer: "ws-mark.json#/$defs/from_edge", ConsumerToEdge: "ws-mark.json#/$defs/from_consumer"},
	"clear": {ConsumerToEdge: "ws-clear.json"},
	"stop":  {EdgeToConsumer: "ws-stop.json"},
}

// SchemaSet is a compiled set of JSON Schemas, addressed by file name with an optional
// "#/$defs/<name>" fragment, for example "callback-hangup.json" or
// "ws-mark.json#/$defs/from_edge". It is safe for concurrent use.
type SchemaSet struct {
	byName map[string]*jsonschema.Schema
}

// NewSchemaSet compiles every *.json schema in fsys (top level) and each of its $defs.
func NewSchemaSet(fsys fs.FS) (*SchemaSet, error) {
	names, err := fs.Glob(fsys, "*.json")
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, errors.New("contract: no schemas found")
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	defs := map[string][]string{}
	for _, n := range names {
		raw, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("contract: schema %s: %w", n, err)
		}
		if err := c.AddResource(schemaBase+n, doc); err != nil {
			return nil, fmt.Errorf("contract: schema %s: %w", n, err)
		}
		var top struct {
			Defs map[string]json.RawMessage `json:"$defs"`
		}
		if err := json.Unmarshal(raw, &top); err != nil {
			return nil, fmt.Errorf("contract: schema %s: %w", n, err)
		}
		for d := range top.Defs {
			defs[n] = append(defs[n], d)
		}
	}
	s := &SchemaSet{byName: map[string]*jsonschema.Schema{}}
	for _, n := range names {
		keys := []string{n}
		for _, d := range defs[n] {
			keys = append(keys, n+"#/$defs/"+d)
		}
		for _, k := range keys {
			sch, err := c.Compile(schemaBase + k)
			if err != nil {
				return nil, fmt.Errorf("contract: compiling %s: %w", k, err)
			}
			s.byName[k] = sch
		}
	}
	return s, nil
}

// Names lists the schema names the set knows, sorted.
func (s *SchemaSet) Names() []string {
	out := make([]string, 0, len(s.byName))
	for k := range s.byName {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Validate checks doc (JSON) against the named schema. A leading "schemas/" in name is
// ignored, so the schema paths used in api/fixtures/index.json work as is.
func (s *SchemaSet) Validate(name string, doc []byte) error {
	name = strings.TrimPrefix(name, "schemas/")
	sch, ok := s.byName[name]
	if !ok {
		return fmt.Errorf("contract: unknown schema %q", name)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
	if err != nil {
		return &Error{Subject: name, Violations: []Violation{{Rule: RuleInvalidJSON, Reason: "not valid JSON: " + err.Error()}}}
	}
	if err := sch.Validate(inst); err != nil {
		var ve *jsonschema.ValidationError
		if errors.As(err, &ve) {
			return &Error{Subject: name, Violations: violationsFrom(ve)}
		}
		return &Error{Subject: name, Violations: []Violation{{Rule: RuleInvalid, Reason: err.Error()}}}
	}
	return nil
}

// ValidateCallback checks a callback body against callback-<event>.json, taking the event
// name from the body's "event" field.
func (s *SchemaSet) ValidateCallback(body []byte) error {
	ev, err := eventOf(body)
	if err != nil {
		return &Error{Subject: "callback", Violations: []Violation{{Location: "/event", Rule: RuleInvalid, Reason: err.Error()}}}
	}
	name := "callback-" + ev + ".json"
	if _, ok := s.byName[name]; !ok || ev == "envelope" {
		return &Error{Subject: "callback", Violations: []Violation{{Location: "/event", Rule: RuleUnknownEvent, Reason: fmt.Sprintf("unknown callback event %q", ev)}}}
	}
	return s.Validate(name, body)
}

// ValidateFrame checks a media WebSocket text frame sent in direction dir against its
// schema, chosen by the frame's "event" field. A frame that may not travel in dir (for
// example "clear" from the edge) is invalid.
func (s *SchemaSet) ValidateFrame(dir Direction, frame []byte) error {
	ev, err := eventOf(frame)
	if err != nil {
		return &Error{Subject: "ws frame", Violations: []Violation{{Location: "/event", Rule: RuleInvalid, Reason: err.Error()}}}
	}
	name, ok := frameDefs[ev][dir]
	if !ok {
		return &Error{Subject: "ws frame", Violations: []Violation{{Location: "/event", Rule: RuleWrongDirection, Reason: fmt.Sprintf("event %q is not sent %s", ev, dir)}}}
	}
	return s.Validate(name, frame)
}

func eventOf(doc []byte) (string, error) {
	var head struct {
		Event *string `json:"event"`
	}
	if err := json.Unmarshal(doc, &head); err != nil {
		return "", fmt.Errorf("not a JSON object: %w", err)
	}
	if head.Event == nil {
		return "", errors.New("missing event")
	}
	return *head.Event, nil
}

var printer = message.NewPrinter(language.English)

// violationsFrom flattens a jsonschema error tree into its leaf causes.
func violationsFrom(ve *jsonschema.ValidationError) []Violation {
	var out []Violation
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			loc := ""
			if len(e.InstanceLocation) > 0 {
				loc = "/" + strings.Join(escapeAll(e.InstanceLocation), "/")
			}
			rule := RuleInvalid
			if kw := e.ErrorKind.KeywordPath(); len(kw) > 0 {
				rule = ruleWord(kw[len(kw)-1])
			}
			out = append(out, Violation{Location: loc, Rule: rule, Reason: e.ErrorKind.LocalizedString(printer)})
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)
	return out
}

var defaultSchemas = sync.OnceValues(func() (*SchemaSet, error) {
	sub, err := fs.Sub(apifiles.Files, "schemas")
	if err != nil {
		return nil, err
	}
	return NewSchemaSet(sub)
})

// Schemas returns the schema set compiled from the embedded api/schemas.
func Schemas() (*SchemaSet, error) { return defaultSchemas() }

// ValidateSchema checks doc against an embedded schema; see SchemaSet.Validate for names.
func ValidateSchema(name string, doc []byte) error {
	s, err := defaultSchemas()
	if err != nil {
		return err
	}
	return s.Validate(name, doc)
}

// ValidateCallback checks a callback body against the embedded schema for its event.
func ValidateCallback(body []byte) error {
	s, err := defaultSchemas()
	if err != nil {
		return err
	}
	return s.ValidateCallback(body)
}

// ValidateFrame checks a media WebSocket frame against the embedded schema for its event and
// direction.
func ValidateFrame(dir Direction, frame []byte) error {
	s, err := defaultSchemas()
	if err != nil {
		return err
	}
	return s.ValidateFrame(dir, frame)
}
