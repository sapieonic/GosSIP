package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"path"
	"strings"
	"sync/atomic"
)

// Redacted replaces a secret value.
const Redacted = "[redacted]"

// mediaPrefix is the portal's MediaURLPrefix (SetMediaURLPrefix); "" until set.
var mediaPrefix atomic.Pointer[string]

// SetMediaURLPrefix tells Redact the portal's stream URL prefix
// (wss://host/gossip/media/), so a stream URL found in any string, under any key, loses
// its stream id (the secret part). Call it once at start-up; "" turns this off.
func SetMediaURLPrefix(prefix string) {
	mediaPrefix.Store(&prefix)
}

func mediaURLPrefix() string {
	if p := mediaPrefix.Load(); p != nil {
		return *p
	}
	return ""
}

// redactStreamURL keeps the scheme, host and the directory of the path of a stream URL and
// replaces the rest (the stream id, query, fragment and userinfo): wss://h/gossip/media/x?y
// becomes wss://h/gossip/media/[redacted]. A value that is not an absolute URL becomes
// "[redacted]".
func redactStreamURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return Redacted
	}
	dir := path.Dir(u.Path)
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	return u.Scheme + "://" + u.Host + dir + Redacted
}

// redactPrefixed replaces the stream id (and anything after it up to a space, quote or
// bracket) of every occurrence of the media URL prefix in s.
func redactPrefixed(s string) (string, bool) {
	p := mediaURLPrefix()
	if p == "" || !strings.Contains(s, p) {
		return s, false
	}
	var b strings.Builder
	for {
		i := strings.Index(s, p)
		if i < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:i+len(p)])
		s = s[i+len(p):]
		end := strings.IndexAny(s, " \t\r\n\"'<>`,;()[]{}")
		if end < 0 {
			end = len(s)
		}
		if end > 0 {
			b.WriteString(Redacted)
		}
		s = s[end:]
	}
	return b.String(), true
}

// maxRedactDepth bounds the recursion; deeper JSON is replaced as a whole.
const maxRedactDepth = 64

// Redact returns a copy of raw JSON with trunk passwords and stream URLs redacted:
//
//   - in any object that has a key "auth" whose value is an object with a key "password",
//     that password (unless null) becomes "[redacted]", at any depth;
//   - every string value under a key "stream_url", at any depth, keeps only its scheme,
//     host and path directory (wss://h/gossip/media/[redacted]): the stream id is the
//     secret, so it never survives, nor does a query, fragment or userinfo;
//   - in every other string value, any stream URL that starts with the media URL prefix
//     (SetMediaURLPrefix) loses its stream id, e.g. details.url of url_not_allowed.
//
// Key order and unchanged values are kept byte for byte; objects that contain a change are
// written compactly. Input that is not valid JSON is copied with only the prefix rule
// applied; input nested deeper than 64 levels becomes "[redacted]".
func Redact(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		if s, changed := redactPrefixed(string(raw)); changed {
			return []byte(s)
		}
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
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, false, err
		}
		r := s
		switch {
		case key == "stream_url":
			r = redactStreamURL(s)
		default:
			r, _ = redactPrefixed(s)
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
