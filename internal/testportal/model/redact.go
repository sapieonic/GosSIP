package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/sapieonic/gossip/internal/urlpolicy"
)

// Redacted replaces a secret value.
const Redacted = "[redacted]"

// maxRedactDepth bounds the recursion; deeper JSON is replaced as a whole.
const maxRedactDepth = 64

// Redact returns a copy of raw JSON with trunk passwords and stream URLs redacted:
//
//   - in any object that has a key "auth" whose value is an object with a key "password",
//     that password (unless null) becomes "[redacted]", at any depth;
//   - every string value under a key "stream_url", at any depth, goes through
//     urlpolicy.Redact (no query, fragment or userinfo), or becomes "[redacted]" when it
//     cannot be parsed.
//
// Key order and unchanged values are kept byte for byte; objects that contain a change are
// written compactly. Input that is not valid JSON is returned as an unchanged copy (there
// are no fields to find); input nested deeper than 64 levels becomes "[redacted]".
func Redact(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return bytes.Clone(raw)
	}
	out, changed, err := redactValue(trimmed, "", 0)
	if err != nil {
		return []byte(`"` + Redacted + `"`)
	}
	if !changed {
		return bytes.Clone(raw)
	}
	return out
}

var errTooDeep = errors.New("json too deep")

// redactValue rewrites one JSON value. key is the object key the value sits under ("" for
// array elements and the top level).
func redactValue(v []byte, key string, depth int) ([]byte, bool, error) {
	if depth > maxRedactDepth {
		return nil, false, errTooDeep
	}
	switch v[0] {
	case '{':
		return redactObject(v, depth)
	case '[':
		return redactArray(v, depth)
	case '"':
		if key != "stream_url" {
			return v, false, nil
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, false, err
		}
		r := urlpolicy.Redact(s)
		if r == "" && s != "" {
			r = Redacted
		}
		if r == s {
			return v, false, nil
		}
		b, err := json.Marshal(r)
		return b, true, err
	default:
		return v, false, nil
	}
}

type member struct {
	key string
	val json.RawMessage
}

func readObject(v []byte) ([]member, error) {
	dec := json.NewDecoder(bytes.NewReader(v))
	if _, err := dec.Token(); err != nil { // '{'
		return nil, err
	}
	var ms []member
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := t.(string)
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		ms = append(ms, member{k, val})
	}
	if _, err := dec.Token(); err != nil && !errors.Is(err, io.EOF) { // '}'
		return nil, err
	}
	return ms, nil
}

func redactObject(v []byte, depth int) ([]byte, bool, error) {
	ms, err := readObject(v)
	if err != nil {
		return nil, false, err
	}
	changed := false
	for i := range ms {
		val, c, err := redactValue(ms[i].val, ms[i].key, depth+1)
		if err != nil {
			return nil, false, err
		}
		if ms[i].key == "auth" && len(val) > 0 && val[0] == '{' {
			var pc bool
			val, pc, err = redactPassword(val)
			if err != nil {
				return nil, false, err
			}
			c = c || pc
		}
		if c {
			ms[i].val, changed = val, true
		}
	}
	if !changed {
		return v, false, nil
	}
	b, err := writeObject(ms)
	return b, true, err
}

// redactPassword replaces the "password" member of an auth object.
func redactPassword(v []byte) ([]byte, bool, error) {
	ms, err := readObject(v)
	if err != nil {
		return nil, false, err
	}
	changed := false
	for i := range ms {
		if ms[i].key == "password" && string(ms[i].val) != "null" && string(ms[i].val) != `"`+Redacted+`"` {
			ms[i].val = json.RawMessage(`"` + Redacted + `"`)
			changed = true
		}
	}
	if !changed {
		return v, false, nil
	}
	b, err := writeObject(ms)
	return b, true, err
}

func redactArray(v []byte, depth int) ([]byte, bool, error) {
	var elems []json.RawMessage
	if err := json.Unmarshal(v, &elems); err != nil {
		return nil, false, err
	}
	changed := false
	for i := range elems {
		e, c, err := redactValue(elems[i], "", depth+1)
		if err != nil {
			return nil, false, err
		}
		if c {
			elems[i], changed = e, true
		}
	}
	if !changed {
		return v, false, nil
	}
	var b bytes.Buffer
	b.WriteByte('[')
	for i, e := range elems {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(e)
	}
	b.WriteByte(']')
	return b.Bytes(), true, nil
}

func writeObject(ms []member) ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range ms {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(m.key)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(m.val)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}
