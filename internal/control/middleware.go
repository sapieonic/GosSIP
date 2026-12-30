package control

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
)

// RequestIDHeader carries the request id, taken from the request when it is sane and
// generated otherwise, and echoed on the response.
const RequestIDHeader = "X-Request-Id"

// BootIDHeader is set on every response.
const BootIDHeader = "X-Gossip-Boot-Id"

// ExpectedBootIDHeader is the boot id a dial is meant for (optional; ADR 0046).
const ExpectedBootIDHeader = "X-Gossip-Expected-Boot-Id"

// maxBodyBytes bounds request bodies.
const maxBodyBytes = 1 << 20

type requestIDKey struct{}
type requestIDGeneratedKey struct{}
type rawBodyKey struct{}

// RequestIDFrom returns the request id bound to ctx.
func RequestIDFrom(ctx context.Context) string {
	s, _ := ctx.Value(requestIDKey{}).(string)
	return s
}

func validRequestID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// requestIDGenerated reports whether the request id bound to ctx was made by the server.
func requestIDGenerated(ctx context.Context) bool {
	b, _ := ctx.Value(requestIDGeneratedKey{}).(bool)
	return b
}

func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(RequestIDHeader)
		ctx := r.Context()
		if !validRequestID(id) {
			id = newRequestID()
			ctx = context.WithValue(ctx, requestIDGeneratedKey{}, true)
		}
		w.Header().Set(RequestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, requestIDKey{}, id)))
	})
}

// trackingWriter records whether the header has been written, for the recover middleware.
type trackingWriter struct {
	http.ResponseWriter
	wrote bool
}

func (t *trackingWriter) WriteHeader(code int) {
	t.wrote = true
	t.ResponseWriter.WriteHeader(code)
}

func (t *trackingWriter) Write(b []byte) (int, error) {
	t.wrote = true
	return t.ResponseWriter.Write(b)
}

func (t *trackingWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func recoverMiddleware(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tw := &trackingWriter{ResponseWriter: w}
			ctx := r.Context()
			defer func() {
				v := recover()
				if v == nil {
					return
				}
				if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(v)
				}
				log.LogAttrs(ctx, slog.LevelError, "control: handler panic",
					slog.String("request_id", RequestIDFrom(ctx)),
					slog.String("method", r.Method), slog.String("path", r.URL.Path),
					slog.String("panic", fmt.Sprint(v)))
				if !tw.wrote {
					_ = (&Error{Code: core.ErrInternalError}).render().write(tw)
				}
			}()
			next.ServeHTTP(tw, r)
		})
	}
}

func bootIDMiddleware(bootID string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(BootIDHeader, bootID)
			next.ServeHTTP(w, r)
		})
	}
}

// Path parameter patterns (common.json): CallId, TrunkId, E164.
var pathParams = map[string]struct {
	re       *regexp.Regexp
	resource string
}{
	"call_id":  {regexp.MustCompile(`^call_[0-9A-HJKMNP-TV-Z]{26}$`), "call"},
	"trunk_id": {regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`), "trunk"},
	"number":   {regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`), "did"},
}

// checkPathParams validates the path parameters of a matched route. A malformed id names
// nothing that can exist, so it is not_found, except on the PUT operations (which declare
// 400 and create the resource), where it is invalid_request.
func checkPathParams(r *http.Request, pattern string) error {
	method, tmpl, _ := strings.Cut(pattern, " ")
	ps, ts := strings.Split(r.URL.Path, "/"), strings.Split(tmpl, "/")
	if len(ps) != len(ts) {
		return nil
	}
	for i, seg := range ts {
		if !strings.HasPrefix(seg, "{") {
			continue
		}
		name := strings.Trim(seg, "{}")
		rule, ok := pathParams[name]
		if !ok || rule.re.MatchString(ps[i]) {
			continue
		}
		if method == http.MethodPut {
			return &Error{Code: core.ErrInvalidRequest, Message: name + " is malformed",
				Details: map[string]any{"field": name, "problem": "pattern"}}
		}
		return NotFound(rule.resource, ps[i])
	}
	return nil
}

// routeMiddleware answers requests for which no operation exists with 404 not_found, and
// checks path parameters, before validation (which would otherwise report them as invalid
// requests, a status most operations do not declare).
func routeMiddleware(mux *http.ServeMux) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, pattern := mux.Handler(r)
			if pattern == "" {
				writeError(w, r, &Error{Code: core.ErrNotFound, Message: "no such operation",
					Details: map[string]any{"resource": "route", "id": r.Method + " " + r.URL.Path}})
				return
			}
			if ri := reqInfoFrom(r.Context()); ri != nil {
				ri.route = pattern
			}
			if err := checkPathParams(r, pattern); err != nil {
				writeError(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// bodyMiddleware bounds the body and keeps a copy of it in the context (the idempotency
// store hashes the exact JSON the client sent).
func bodyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		_ = r.Body.Close()
		if err != nil {
			writeError(w, r, &Error{Code: core.ErrInvalidRequest, Message: "request body unreadable or too large",
				Details: map[string]any{"field": "body", "problem": "too_large_or_unreadable"}, Err: err})
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		r.ContentLength = int64(len(raw))
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), rawBodyKey{}, raw)))
	})
}

func rawBodyFrom(ctx context.Context) []byte {
	b, _ := ctx.Value(rawBodyKey{}).([]byte)
	return b
}

// invalidRequest turns a contract validation failure into invalid_request with
// details.field and details.problem from its first violation. The problem is the rule
// that failed ("pattern", "format", "required", "unknown_path", ...), never the
// validator's text, which quotes the submitted value (ADR 0022: a stream URL is never
// echoed; ADR 0040) and names the library.
func invalidRequest(ce *contract.Error) *Error {
	v := ce.First()
	field := fieldName(v.Location)
	problem := v.Rule // guard:M48 — never the validator's text
	if problem == "" {
		problem = contract.RuleInvalid
	}
	return &Error{
		Code:    core.ErrInvalidRequest,
		Message: field + ": " + problem,
		Details: map[string]any{"field": field, "problem": problem},
		Err:     ce,
	}
}

// invalidParameter maps an error of the generated router's parameter binding to
// invalid_request with the parameter's name and a short problem, never the library's text
// (which quotes the value).
func invalidParameter(err error) *Error {
	field, problem := "parameter", contract.RuleInvalid
	var (
		format   *api.InvalidParamFormatError
		required *api.RequiredParamError
		header   *api.RequiredHeaderError
		many     *api.TooManyValuesForParamError
		unmarsh  *api.UnmarshalingParamError
		cookie   *api.UnescapedCookieParamError
	)
	switch {
	case errors.As(err, &many):
		field, problem = many.ParamName, "multiple_values"
	case errors.As(err, &format):
		field, problem = format.ParamName, "format"
	case errors.As(err, &required):
		field, problem = required.ParamName, "required"
	case errors.As(err, &header):
		field, problem = header.ParamName, "required"
	case errors.As(err, &unmarsh):
		field, problem = unmarsh.ParamName, "format"
	case errors.As(err, &cookie):
		field, problem = cookie.ParamName, "format"
	}
	return &Error{Code: core.ErrInvalidRequest, Message: field + ": " + problem,
		Details: map[string]any{"field": field, "problem": problem}, Err: err}
}

// fieldName turns a violation location into a dotted field name: "/callback_urls/default"
// → "callback_urls.default", "query limit" → "limit", "" → "body".
func fieldName(loc string) string {
	if strings.HasPrefix(loc, "/") {
		parts := strings.Split(strings.TrimPrefix(loc, "/"), "/")
		r := strings.NewReplacer("~1", "/", "~0", "~")
		for i, p := range parts {
			parts[i] = r.Replace(p)
		}
		return strings.Join(parts, ".")
	}
	if _, after, ok := strings.Cut(loc, " "); ok && after != "" {
		return after
	}
	if loc == "" {
		return "body"
	}
	return loc
}

// writeError renders err (see toError) on w.
func writeError(w http.ResponseWriter, _ *http.Request, err error) {
	_ = toError(err).render().write(w)
}
