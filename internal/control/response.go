package control

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// response is a fully rendered HTTP response. It implements every Visit*Response method of
// the generated strict server, so handlers return it for success and error outcomes alike,
// and the idempotency store can keep and replay it byte for byte.
type response struct {
	status int
	header http.Header // extra headers; Content-Type is added when body is set
	body   []byte      // nil for 204 and 302
	// errCode is the API error code of an error response ("" otherwise), reported to the
	// tracing middleware as the span's error.type.
	errCode string
}

// jsonResponse renders v as the JSON body of a response with the given status.
func jsonResponse(status int, v any) (*response, error) {
	b, err := encodeJSON(v)
	if err != nil {
		return nil, err
	}
	return &response{status: status, header: http.Header{}, body: b}, nil
}

func (r *response) write(w http.ResponseWriter) error {
	if r.errCode != "" {
		noteErrorCode(w, r.errCode)
	}
	h := w.Header()
	for k, vs := range r.header {
		h[k] = append([]string(nil), vs...)
	}
	if r.body != nil {
		h.Set("Content-Type", "application/json")
	}
	w.WriteHeader(r.status)
	if r.body == nil {
		return nil
	}
	_, err := w.Write(r.body) //nolint:gosec // G705: JSON body with Content-Type application/json, not HTML
	return err
}

// clone returns a deep copy, so a stored response is never shared with a writer.
func (r *response) clone() *response {
	return &response{status: r.status, header: r.header.Clone(), body: bytes.Clone(r.body), errCode: r.errCode}
}

func (r *response) VisitCheckTrunkResponse(w http.ResponseWriter) error     { return r.write(w) }
func (r *response) VisitCreateCallResponse(w http.ResponseWriter) error     { return r.write(w) }
func (r *response) VisitDeleteDidResponse(w http.ResponseWriter) error      { return r.write(w) }
func (r *response) VisitDeleteTrunkResponse(w http.ResponseWriter) error    { return r.write(w) }
func (r *response) VisitGetCallResponse(w http.ResponseWriter) error        { return r.write(w) }
func (r *response) VisitGetDidResponse(w http.ResponseWriter) error         { return r.write(w) }
func (r *response) VisitGetHealthResponse(w http.ResponseWriter) error      { return r.write(w) }
func (r *response) VisitGetRecordingResponse(w http.ResponseWriter) error   { return r.write(w) }
func (r *response) VisitGetTrunkResponse(w http.ResponseWriter) error       { return r.write(w) }
func (r *response) VisitHandoffCallResponse(w http.ResponseWriter) error    { return r.write(w) }
func (r *response) VisitHangUpCallResponse(w http.ResponseWriter) error     { return r.write(w) }
func (r *response) VisitListDidsResponse(w http.ResponseWriter) error       { return r.write(w) }
func (r *response) VisitListTrunksResponse(w http.ResponseWriter) error     { return r.write(w) }
func (r *response) VisitPutDidResponse(w http.ResponseWriter) error         { return r.write(w) }
func (r *response) VisitPutTrunkResponse(w http.ResponseWriter) error       { return r.write(w) }
func (r *response) VisitStartDrainResponse(w http.ResponseWriter) error     { return r.write(w) }
func (r *response) VisitStartRecordingResponse(w http.ResponseWriter) error { return r.write(w) }

// timestampLayout is common.json#/$defs/Timestamp: UTC with exactly three fractional digits.
const timestampLayout = "2006-01-02T15:04:05.000Z"

// encodeJSON marshals v and rewrites every timestamp to the contract form. The generated
// models use time.Time, whose JSON form (RFC 3339 with 0–9 fractional digits, any offset)
// does not match the contract pattern; every timestamp field of the control API ends in
// "_at", and no other field does, so string values under such keys are normalised to
// timestampLayout. Numbers keep their exact text.
func encodeJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return nil, err
	}
	tree = normaliseTimestamps(tree)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(tree); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func normaliseTimestamps(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if s, ok := child.(string); ok && strings.HasSuffix(k, "_at") {
				if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
					t[k] = ts.UTC().Format(timestampLayout)
				}
				continue
			}
			t[k] = normaliseTimestamps(child)
		}
	case []any:
		for i, child := range t {
			t[i] = normaliseTimestamps(child)
		}
	}
	return v
}
