package telemetry

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"log/slog"
	"math"
	"reflect"
	"sort"
	"strconv"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Log attribute keys the stdout sink adds to every record made inside a span (ADR 0033 §3).
const (
	KeyTraceID = "trace_id"
	KeySpanID  = "span_id"
)

// fanoutHandler passes each record, after one shared level check, to the stdout JSON
// handler and to the OTLP handler (ADR 0033 §2). Either may be nil, not both.
//
// The stdout side adds trace_id and span_id at the top level of the line. Since a record's
// attributes land inside any group opened with WithGroup, the handler keeps the stdout
// handler as it was before the first group (pre) and the steps taken since (post), and
// rebuilds the chain for a record made inside a span while a group is open. Nothing in
// GosSIP opens groups on the process logger today, so that path is rare.
type fanoutHandler struct {
	level slog.Leveler //nolint:misspell // stdlib identifier

	stdout slog.Handler // nil: no stdout sink; every attr and group applied
	pre    slog.Handler // stdout before the first WithGroup
	post   []handlerStep

	otlp slog.Handler // nil: no OTLP sink; attrs pre-converted (otlpAttrs)
}

// handlerStep is one WithAttrs (group == "") or WithGroup call.
type handlerStep struct {
	group string
	attrs []slog.Attr
}

func newFanoutHandler(level slog.Leveler, stdout, otlp slog.Handler) *fanoutHandler { //nolint:misspell // stdlib identifier
	if level == nil {
		level = slog.LevelInfo
	}
	return &fanoutHandler{level: level, stdout: stdout, pre: stdout, otlp: otlp}
}

func (h *fanoutHandler) Enabled(ctx context.Context, l slog.Level) bool {
	if l < h.level.Level() {
		return false
	}
	return h.stdout != nil || h.otlp.Enabled(orBackground(ctx), l)
}

func (h *fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	ctx = orBackground(ctx)
	var err error
	if h.stdout != nil {
		err = h.handleStdout(ctx, r)
	}
	// Without a stdout sink, Enabled has already asked the OTLP side.
	if h.otlp != nil && (h.stdout == nil || h.otlp.Enabled(ctx, r.Level)) {
		// The OTLP side never blocks: GosSIP's own batcher (otel_batch.go) enqueues and
		// drops when full (ADR 0032). Its error, if any, is not the caller's concern.
		_ = h.otlp.Handle(ctx, otlpRecord(r))
	}
	return err
}

func (h *fanoutHandler) handleStdout(ctx context.Context, r slog.Record) error {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return h.stdout.Handle(ctx, r)
	}
	ids := []slog.Attr{
		slog.String(KeyTraceID, sc.TraceID().String()),
		slog.String(KeySpanID, sc.SpanID().String()),
	}
	if len(h.post) == 0 {
		r = r.Clone()
		r.AddAttrs(ids...)
		return h.stdout.Handle(ctx, r)
	}
	sh := h.pre.WithAttrs(ids)
	for _, s := range h.post {
		if s.group != "" {
			sh = sh.WithGroup(s.group)
		} else {
			sh = sh.WithAttrs(s.attrs)
		}
	}
	return sh.Handle(ctx, r)
}

func (h *fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	c := *h
	if c.stdout != nil {
		c.stdout = c.stdout.WithAttrs(attrs)
		if len(c.post) == 0 {
			c.pre = c.stdout
		} else {
			c.post = append(c.post[:len(c.post):len(c.post)], handlerStep{attrs: attrs})
		}
	}
	if c.otlp != nil {
		c.otlp = c.otlp.WithAttrs(otlpAttrs(attrs))
	}
	return &c
}

func (h *fanoutHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	if c.stdout != nil {
		c.stdout = c.stdout.WithGroup(name)
		c.post = append(c.post[:len(c.post):len(c.post)], handlerStep{group: name})
	}
	if c.otlp != nil {
		c.otlp = c.otlp.WithGroup(name)
	}
	return &c
}

func orBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// newOTLPHandler returns the otelslog bridge on o's logger provider, or nil when o does not
// export logs.
func newOTLPHandler(o *OTel) slog.Handler {
	if !o.LogsEnabled() {
		return nil
	}
	return otelslog.NewHandler(ScopeName, otelslog.WithLoggerProvider(o.LoggerProvider()))
}

// otlpRecord is r with every attribute converted by safeValue (ADR 0033 §5), or r itself
// when no attribute needs converting.
func otlpRecord(r slog.Record) slog.Record {
	plain := true
	r.Attrs(func(a slog.Attr) bool {
		plain = !needsConversion(a.Value)
		return plain
	})
	if plain {
		return r
	}
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(otlpAttr(a))
		return true
	})
	return out
}

// needsConversion reports whether safeValue would change v: a LogValuer, a duration or a
// KindAny value, at the top level or inside a group.
func needsConversion(v slog.Value) bool {
	switch v.Kind() {
	case slog.KindAny, slog.KindDuration, slog.KindLogValuer:
		return true
	case slog.KindGroup:
		for _, a := range v.Group() {
			if needsConversion(a.Value) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func otlpAttrs(attrs []slog.Attr) []slog.Attr {
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = otlpAttr(a)
	}
	return out
}

// otlpAttr converts a's value before it reaches otelslog (ADR 0033 §5). otelslog converts
// slog.KindAny values by reflection and copies the string-kinded elements of slices,
// maps and pointers out raw, so a []core.Secret would reach the OTLP payload unredacted.
// Every value must pass through safeValue.
func otlpAttr(a slog.Attr) slog.Attr {
	a.Value = safeValue(a.Value) // guard:M31 — a core.Secret never reaches the OTLP payload
	return a
}

// safeValue resolves LogValuers, recurses into groups, writes durations as the stdout sink
// does ("10m0s"), and replaces every KindAny value with what the stdout JSON handler would
// write for it, as an OTel attribute value otelslog passes through untouched.
func safeValue(v slog.Value) slog.Value {
	v = v.Resolve()
	switch v.Kind() {
	case slog.KindGroup:
		g := v.Group()
		out := make([]slog.Attr, len(g))
		for i, a := range g {
			out[i] = slog.Attr{Key: a.Key, Value: safeValue(a.Value)}
		}
		return slog.GroupValue(out...)
	case slog.KindDuration:
		return slog.StringValue(v.Duration().String())
	case slog.KindAny:
		return slog.AnyValue(anyToAttribute(v.Any()))
	default:
		return v
	}
}

// anyToAttribute mirrors slog.JSONHandler: an error that is not a json.Marshaler becomes
// its Error() text; anything else is encoded with encoding/json (so MarshalJSON,
// MarshalText and fmt-free struct encoding apply, exactly as on stdout) and the JSON is
// decoded back into attribute values.
func anyToAttribute(x any) attribute.Value {
	if x == nil {
		return attribute.Value{}
	}
	if isPlainError(x) {
		return attribute.StringValue(x.(error).Error())
	}
	// guard:M31 — map keys encoding/json would write raw
	if hasRawSecretKeys(x) {
		return attribute.StringValue(redacted)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(x); err != nil {
		return attribute.StringValue("!ERROR:" + err.Error())
	}
	dec := json.NewDecoder(&buf)
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return attribute.StringValue("!ERROR:" + err.Error())
	}
	return jsonToAttribute(decoded)
}

// isPlainError reports whether x is an error that is not a json.Marshaler, which
// slog.JSONHandler writes as its Error() text instead of encoding it.
func isPlainError(x any) bool {
	_, isErr := x.(error)
	_, jm := x.(json.Marshaler)
	return isErr && !jm
}

// jsonToAttribute converts a value decoded by encoding/json (with UseNumber).
func jsonToAttribute(x any) attribute.Value {
	switch v := x.(type) {
	case nil:
		return attribute.Value{}
	case string:
		return attribute.StringValue(v)
	case bool:
		return attribute.BoolValue(v)
	case json.Number:
		if i, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			return attribute.Int64Value(i)
		}
		if f, err := strconv.ParseFloat(string(v), 64); err == nil && !math.IsInf(f, 0) {
			return attribute.Float64Value(f)
		}
		return attribute.StringValue(string(v))
	case []any:
		items := make([]attribute.Value, len(v))
		for i, e := range v {
			items[i] = jsonToAttribute(e)
		}
		return attribute.SliceValue(items...)
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		kvs := make([]attribute.KeyValue, len(keys))
		for i, k := range keys {
			kvs[i] = attribute.KeyValue{Key: attribute.Key(k), Value: jsonToAttribute(v[k])}
		}
		return attribute.MapValue(kvs...)
	default:
		// encoding/json decodes into nothing else.
		return attribute.Value{}
	}
}

// redacted replaces a whole value that encoding/json would not redact.
const redacted = "[REDACTED]"

// maxKeyScanDepth bounds hasRawSecretKeys; deeper values are treated as unsafe.
const maxKeyScanDepth = 32

var (
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
	logValuerType     = reflect.TypeFor[slog.LogValuer]()
)

// hasRawSecretKeys reports whether x holds, anywhere, a map whose key type is a string
// kind with a MarshalText or LogValue method (such as core.Secret). encoding/json writes
// such keys as their raw string, ignoring both methods, so the value cannot be encoded
// safely. Values nested deeper than maxKeyScanDepth count as unsafe.
func hasRawSecretKeys(x any) bool {
	return rawKeys(reflect.ValueOf(x), maxKeyScanDepth)
}

func rawKeys(v reflect.Value, depth int) bool {
	if !v.IsValid() {
		return false
	}
	if depth == 0 {
		return true
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return false
		}
		return rawKeys(v.Elem(), depth-1)
	case reflect.Struct:
		for i := range v.NumField() {
			if rawKeys(v.Field(i), depth-1) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		if !mayHoldMap(v.Type().Elem()) {
			return false
		}
		for i := range v.Len() {
			if rawKeys(v.Index(i), depth-1) {
				return true
			}
		}
	case reflect.Map:
		kt := v.Type().Key()
		if kt.Kind() == reflect.String && (kt.Implements(textMarshalerType) || kt.Implements(logValuerType)) && v.Len() > 0 {
			return true
		}
		if !mayHoldMap(v.Type().Elem()) {
			return false
		}
		for it := v.MapRange(); it.Next(); {
			if rawKeys(it.Value(), depth-1) {
				return true
			}
		}
	default:
	}
	return false
}

// mayHoldMap reports whether a value of type t can contain a map.
func mayHoldMap(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Interface, reflect.Pointer, reflect.Struct, reflect.Slice, reflect.Array, reflect.Map:
		return true
	default:
		return false
	}
}
