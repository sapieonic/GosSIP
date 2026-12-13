package contract

import (
	"encoding/json"
	"io/fs"
	"strings"

	"go.yaml.in/yaml/v4"

	apifiles "github.com/sapieonic/gossip/api"
)

// hiddenKey stands in, in Error, for a location segment that is not one of the contract's
// property names: a key the client chose in a map-shaped field such as stream_params.
const hiddenKey = "*"

// propertyNames is every name under a "properties" object in the embedded contract (the
// OpenAPI document and the JSON Schemas), read once when the package loads (a few
// milliseconds) rather than in the first Error call.
var propertyNames = loadPropertyNames()

// pointerUnescape decodes a JSON pointer segment (RFC 6901).
var pointerUnescape = strings.NewReplacer("~1", "/", "~0", "~")

func loadPropertyNames() map[string]bool {
	names := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				if k == "properties" {
					if props, ok := x.(map[string]any); ok {
						for name := range props {
							names[name] = true
						}
					}
				}
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	// The embedded documents are fixed at build time and the contract tests parse them;
	// one that does not read or parse adds no names, which only hides more of a location.
	schemas, _ := fs.Glob(apifiles.Files, "schemas/*.json")
	for _, path := range append([]string{"openapi.yaml", "asyncapi.yaml"}, schemas...) {
		b, err := fs.ReadFile(apifiles.Files, path)
		if err != nil {
			continue
		}
		var doc any
		if strings.HasSuffix(path, ".json") {
			err = json.Unmarshal(b, &doc)
		} else {
			err = yaml.Unmarshal(b, &doc)
		}
		if err == nil {
			walk(doc)
		}
	}
	return names
}

// safeLocation is loc with every segment of a JSON pointer ("/a/b") or a JSONPath
// ("$.a.b") that is neither an array index nor a property name of the contract replaced by
// hiddenKey (review nit 10, ADR 0040): such a segment is a key the client chose. Other
// locations ("header X", "query limit", "path") name parts of the contract and are kept.
func safeLocation(loc string) string {
	var sep byte
	var prefix string
	switch {
	case strings.HasPrefix(loc, "/"):
		sep, prefix = '/', "/"
	case strings.HasPrefix(loc, "$."):
		sep, prefix = '.', "$."
	default:
		return loc
	}
	var b strings.Builder
	b.Grow(len(loc))
	b.WriteString(prefix)
	first := true
	for p := range strings.SplitSeq(loc[len(prefix):], string(sep)) {
		if !first {
			b.WriteByte(sep)
		}
		first = false
		name := p
		if sep == '/' && strings.IndexByte(p, '~') >= 0 {
			name = pointerUnescape.Replace(p)
		}
		if !isIndex(name) && !propertyNames[name] { // guard:M56 — no client-chosen key in a logged location
			p = hiddenKey
		}
		b.WriteString(p)
	}
	return b.String()
}

func isIndex(s string) bool {
	if s == "" || len(s) > 9 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
