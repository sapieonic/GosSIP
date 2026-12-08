package conformance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	"github.com/sapieonic/gossip/internal/contract"
)

// wantFrames is the media WebSocket frame set (api/asyncapi.yaml table, ADR 0005): frame
// name → direction → schema reference relative to api/.
var wantFrames = map[string]map[contract.Direction]string{
	"start": {contract.EdgeToConsumer: "schemas/ws-start.json"},
	"media": {
		contract.EdgeToConsumer: "schemas/ws-media.json#/$defs/from_edge",
		contract.ConsumerToEdge: "schemas/ws-media.json#/$defs/from_consumer",
	},
	"dtmf": {contract.EdgeToConsumer: "schemas/ws-dtmf.json"},
	"mark": {
		contract.EdgeToConsumer: "schemas/ws-mark.json#/$defs/from_edge",
		contract.ConsumerToEdge: "schemas/ws-mark.json#/$defs/from_consumer",
	},
	"clear": {contract.ConsumerToEdge: "schemas/ws-clear.json"},
	"stop":  {contract.EdgeToConsumer: "schemas/ws-stop.json"},
}

type asyncRef struct {
	Ref string `yaml:"$ref"`
}

type asyncMessage struct {
	Name        string `yaml:"name"`
	ContentType string `yaml:"contentType"`
	Payload     struct {
		SchemaFormat string   `yaml:"schemaFormat"`
		Schema       asyncRef `yaml:"schema"`
	} `yaml:"payload"`
	Examples []struct {
		Name    string `yaml:"name"`
		Payload any    `yaml:"payload"`
	} `yaml:"examples"`
}

type asyncDoc struct {
	AsyncAPI string `yaml:"asyncapi"`
	Channels map[string]struct {
		Messages map[string]asyncRef `yaml:"messages"`
	} `yaml:"channels"`
	Operations map[string]struct {
		Action   string     `yaml:"action"`
		Channel  asyncRef   `yaml:"channel"`
		Messages []asyncRef `yaml:"messages"`
	} `yaml:"operations"`
	Components struct {
		Messages map[string]asyncMessage `yaml:"messages"`
	} `yaml:"components"`
}

func readAsyncAPI(t *testing.T) asyncDoc {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(apiDir, "asyncapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc asyncDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("asyncapi.yaml does not parse: %v", err)
	}
	return doc
}

// resolveSchemaRef checks that ref ("./schemas/x.json" with an optional "#/json/pointer")
// names an existing file in api/schemas and, with a fragment, an existing node in it.
func resolveSchemaRef(ref string) (string, error) {
	file, frag, _ := strings.Cut(strings.TrimPrefix(ref, "./"), "#")
	if !strings.HasPrefix(file, "schemas/") || strings.Contains(file, "..") {
		return "", &refError{ref, "not a file under api/schemas"}
	}
	raw, err := os.ReadFile(filepath.Join(apiDir, filepath.FromSlash(file)))
	if err != nil {
		return "", &refError{ref, err.Error()}
	}
	var node any
	if err := json.Unmarshal(raw, &node); err != nil {
		return "", &refError{ref, "schema is not JSON: " + err.Error()}
	}
	if frag != "" {
		for _, tok := range strings.Split(strings.TrimPrefix(frag, "/"), "/") {
			tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
			m, ok := node.(map[string]any)
			if !ok {
				return "", &refError{ref, "pointer leaves an object at " + tok}
			}
			if node, ok = m[tok]; !ok {
				return "", &refError{ref, "pointer token " + tok + " not found"}
			}
		}
	}
	norm := file
	if frag != "" {
		norm += "#" + frag
	}
	return norm, nil
}

type refError struct{ ref, msg string }

func (e *refError) Error() string { return e.ref + ": " + e.msg }

// TestAsyncAPIDocument checks api/asyncapi.yaml: an AsyncAPI 3.0 YAML document whose message
// payloads all point at existing schemas, whose references resolve, and whose operations
// describe exactly the frame set the edge implements, in the right directions; every
// example validates against the schema the edge uses for that frame and direction.
func TestAsyncAPIDocument(t *testing.T) {
	doc := readAsyncAPI(t)
	if !regexp.MustCompile(`^3\.0\.\d+$`).MatchString(doc.AsyncAPI) {
		t.Fatalf("asyncapi: %q, want 3.0.x", doc.AsyncAPI)
	}
	if len(doc.Components.Messages) == 0 {
		t.Fatal("no components.messages")
	}

	// Every message payload points at an existing schema.
	schemaOf := map[string]string{} // component message key → normalised schema ref
	for key, m := range doc.Components.Messages {
		if m.Payload.Schema.Ref == "" {
			t.Errorf("message %s: payload.schema has no $ref", key)
			continue
		}
		if !strings.HasPrefix(m.Payload.SchemaFormat, "application/schema+json;version=draft-2020-12") {
			t.Errorf("message %s: schemaFormat %q", key, m.Payload.SchemaFormat)
		}
		if m.ContentType != "application/json" {
			t.Errorf("message %s: contentType %q", key, m.ContentType)
		}
		norm, err := resolveSchemaRef(m.Payload.Schema.Ref)
		if err != nil {
			t.Errorf("message %s: %v", key, err)
			continue
		}
		schemaOf[key] = norm
	}

	// Channel messages reference component messages.
	channelMsg := map[string]string{} // "#/channels/<ch>/messages/<k>" → component key
	for ch, c := range doc.Channels {
		for k, r := range c.Messages {
			comp, ok := strings.CutPrefix(r.Ref, "#/components/messages/")
			if _, exists := doc.Components.Messages[comp]; !ok || !exists {
				t.Errorf("channel %s message %s: unresolved $ref %q", ch, k, r.Ref)
				continue
			}
			channelMsg["#/channels/"+ch+"/messages/"+k] = comp
		}
	}

	// Operations (from the edge's point of view) give each frame its direction.
	got := map[string]map[contract.Direction]string{}
	used := map[string]bool{}
	for op, o := range doc.Operations {
		var dir contract.Direction
		switch o.Action {
		case "send":
			dir = contract.EdgeToConsumer
		case "receive":
			dir = contract.ConsumerToEdge
		default:
			t.Errorf("operation %s: action %q", op, o.Action)
			continue
		}
		ch, ok := strings.CutPrefix(o.Channel.Ref, "#/channels/")
		if _, exists := doc.Channels[ch]; !ok || !exists {
			t.Errorf("operation %s: unresolved channel %q", op, o.Channel.Ref)
		}
		for _, r := range o.Messages {
			comp, ok := channelMsg[r.Ref]
			if !ok || !strings.HasPrefix(r.Ref, o.Channel.Ref+"/messages/") {
				t.Errorf("operation %s: message %q is not a message of its channel", op, r.Ref)
				continue
			}
			used[comp] = true
			m := doc.Components.Messages[comp]
			if got[m.Name] == nil {
				got[m.Name] = map[contract.Direction]string{}
			}
			if prev, dup := got[m.Name][dir]; dup {
				t.Errorf("frame %s %s described twice (%s, %s)", m.Name, dir, prev, schemaOf[comp])
			}
			got[m.Name][dir] = schemaOf[comp]

			for _, ex := range m.Examples {
				body, err := json.Marshal(ex.Payload)
				if err != nil {
					t.Errorf("message %s example %q: %v", comp, ex.Name, err)
					continue
				}
				if err := contract.ValidateFrame(dir, body); err != nil {
					t.Errorf("message %s example %q: %v", comp, ex.Name, err)
				}
			}
		}
	}
	for comp := range doc.Components.Messages {
		if !used[comp] {
			t.Errorf("message %s is used by no operation", comp)
		}
	}

	names := func(m map[string]map[contract.Direction]string) []string {
		var out []string
		for n, dirs := range m {
			for d, s := range dirs {
				out = append(out, n+" "+d.String()+" "+s)
			}
		}
		sort.Strings(out)
		return out
	}
	if g, w := names(got), names(wantFrames); strings.Join(g, "\n") != strings.Join(w, "\n") {
		t.Errorf("frames in asyncapi.yaml:\n  %s\nwant:\n  %s", strings.Join(g, "\n  "), strings.Join(w, "\n  "))
	}
}
