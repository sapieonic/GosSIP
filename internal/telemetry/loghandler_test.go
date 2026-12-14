package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/telemetry/otlptest"
)

// memExporter is an in-memory sdklog exporter.
type memExporter struct {
	mu   sync.Mutex
	recs []sdklog.Record
}

func (e *memExporter) Export(_ context.Context, recs []sdklog.Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range recs {
		e.recs = append(e.recs, r.Clone())
	}
	return nil
}

func (e *memExporter) Shutdown(context.Context) error   { return nil }
func (e *memExporter) ForceFlush(context.Context) error { return nil }

func (e *memExporter) records() []sdklog.Record {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]sdklog.Record(nil), e.recs...)
}

// memOTel returns an *OTel whose logs go synchronously to an in-memory exporter.
func memOTel(t *testing.T) (*OTel, *memExporter) {
	t.Helper()
	exp := &memExporter{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exp)))
	t.Cleanup(func() { _ = lp.Shutdown(context.Background()) })
	return &OTel{lp: lp}, exp
}

func attrsOf(r sdklog.Record) map[string]attribute.Value {
	out := map[string]attribute.Value{}
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		out[string(kv.Key)] = kv.Value
		return true
	})
	return out
}

func stdoutLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("not JSON: %q", line)
		}
		out = append(out, rec)
	}
	return out
}

func TestLoggerFanout(t *testing.T) {
	for _, tt := range []struct {
		name         string
		stdout, otlp bool
	}{
		{"both", true, true},
		{"stdout only", true, false},
		{"otlp only", false, true},
		{"neither", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			opts := LogOptions{Level: slog.LevelInfo}
			if tt.stdout {
				opts.Stdout = &buf
			}
			var exp *memExporter
			if tt.otlp {
				opts.OTel, exp = memOTel(t)
			}
			log := NewLogger(opts)
			log.Info("hello", "k", "v")
			if got := len(stdoutLines(t, &buf)); got != b2i(tt.stdout) {
				t.Errorf("stdout lines = %d, want %d", got, b2i(tt.stdout))
			}
			if tt.otlp {
				recs := exp.records()
				if len(recs) != 1 || recs[0].Body().AsString() != "hello" || attrsOf(recs[0])["k"].AsString() != "v" {
					t.Errorf("OTLP records = %v", recs)
				}
			}
			if !tt.stdout && !tt.otlp && log.Enabled(context.Background(), slog.LevelError) {
				t.Error("a logger with no sink is enabled")
			}
		})
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestLoggerDisabledOTelHasNoOTLPSink(t *testing.T) {
	var buf bytes.Buffer
	h := NewLogger(LogOptions{Stdout: &buf, OTel: nil}).Handler().(*fanoutHandler)
	if h.otlp != nil {
		t.Fatal("OTLP sink built for a nil *OTel")
	}
	if NewLogger(LogOptions{OTel: &OTel{}}).Handler() != slog.DiscardHandler {
		t.Fatal("an *OTel with logs off and no stdout must discard")
	}
}

// Every record of both sinks carries the build version, also from derived loggers (With,
// WithGroup, LoggerWithSpan), at the top level and once; without LogOptions.Version none.
func TestLoggerVersionOnEveryRecord(t *testing.T) {
	var buf bytes.Buffer
	o, exp := memOTel(t)
	base := NewLogger(LogOptions{Stdout: &buf, Level: slog.LevelInfo, OTel: o, Version: "v1.2.3"})
	if _, ok := base.Handler().(*fanoutHandler); !ok {
		t.Fatalf("handler is %T, want *fanoutHandler", base.Handler())
	}
	base.Info("plain")
	WithCall(base, "call_1", "voice-core").Info("call")
	base.WithGroup("g").Info("grouped", "x", 1)
	LoggerWithSpan(base, testSpanContext(t, true)).Info("span")

	lines := stdoutLines(t, &buf)
	recs := exp.records()
	if len(lines) != 4 || len(recs) != 4 {
		t.Fatalf("stdout %d lines, OTLP %d records; want 4 each", len(lines), len(recs))
	}
	for i, l := range lines {
		if l[KeyVersion] != "v1.2.3" {
			t.Errorf("stdout line %d (%v): version %v", i, l["msg"], l[KeyVersion])
		}
		if n := strings.Count(buf.String(), `"version":`); n != 4 {
			t.Fatalf("stdout has %d version fields, want one per line", n)
		}
		if v := attrsOf(recs[i])[KeyVersion]; v.AsString() != "v1.2.3" {
			t.Errorf("OTLP record %d: version %v", i, v)
		}
	}

	buf.Reset()
	NewLogger(LogOptions{Stdout: &buf, Level: slog.LevelInfo}).Info("unversioned")
	if l := stdoutLines(t, &buf); len(l) != 1 || l[0][KeyVersion] != nil {
		t.Errorf("version without LogOptions.Version: %v", l)
	}
	if NewLogger(LogOptions{Version: "v1.2.3"}).Handler() != slog.DiscardHandler {
		t.Error("no sink must still discard when a version is set")
	}
}

func TestLoggerLevelShared(t *testing.T) {
	var buf bytes.Buffer
	o, exp := memOTel(t)
	log := NewLogger(LogOptions{Stdout: &buf, Level: slog.LevelWarn, OTel: o})
	log.Info("dropped")
	log.Warn("kept")
	lines := stdoutLines(t, &buf)
	recs := exp.records()
	if len(lines) != 1 || lines[0]["msg"] != "kept" {
		t.Errorf("stdout = %v", lines)
	}
	if len(recs) != 1 || recs[0].Body().AsString() != "kept" {
		t.Errorf("OTLP = %d records", len(recs))
	}
	if log.Enabled(context.Background(), slog.LevelInfo) {
		t.Error("info enabled at warn")
	}
}

func TestLoggerTraceIDs(t *testing.T) {
	sc := testSpanContext(t, true)
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	var buf bytes.Buffer
	o, exp := memOTel(t)
	base := NewLogger(LogOptions{Stdout: &buf, Level: slog.LevelInfo, OTel: o})

	base.Info("outside")
	base.InfoContext(ctx, "inside ctx")
	LoggerWithSpan(base, sc).Info("bound")
	LoggerWithSpan(base.With("a", 1).WithGroup("g").With("b", 2), sc).Info("grouped", "c", 3)
	unsampled := testSpanContext(t, false)
	LoggerWithSpan(base, unsampled).Info("unsampled")

	lines := stdoutLines(t, &buf)
	recs := exp.records()
	if len(lines) != 5 || len(recs) != 5 {
		t.Fatalf("stdout %d lines, OTLP %d records; want 5 each", len(lines), len(recs))
	}
	if _, ok := lines[0][KeyTraceID]; ok {
		t.Errorf("trace_id outside a span: %v", lines[0])
	}
	if recs[0].TraceID().IsValid() {
		t.Error("OTLP trace id outside a span")
	}
	for i := 1; i < 5; i++ {
		want := sc
		if i == 4 {
			want = unsampled
		}
		if lines[i][KeyTraceID] != want.TraceID().String() || lines[i][KeySpanID] != want.SpanID().String() {
			t.Errorf("line %d (%v): ids %v/%v, want %s/%s", i, lines[i]["msg"], lines[i][KeyTraceID],
				lines[i][KeySpanID], want.TraceID(), want.SpanID())
		}
		if recs[i].TraceID() != want.TraceID() || recs[i].SpanID() != want.SpanID() {
			t.Errorf("record %d: OTLP ids %s/%s", i, recs[i].TraceID(), recs[i].SpanID())
		}
	}
	// The grouped line keeps its group and puts the ids at the top level.
	g, _ := lines[3]["g"].(map[string]any)
	if lines[3]["a"] != float64(1) || g["b"] != float64(2) || g["c"] != float64(3) || g[KeyTraceID] != nil {
		t.Errorf("grouped line: %v", lines[3])
	}
}

func TestLoggerSeverity(t *testing.T) {
	o, exp := memOTel(t)
	log := NewLogger(LogOptions{Level: slog.Level(-8), OTel: o})
	cases := []struct {
		level slog.Level
		sev   otellog.Severity
		text  string
	}{
		{slog.LevelDebug, 5, "DEBUG"},
		{slog.LevelInfo, 9, "INFO"},
		{slog.LevelWarn, 13, "WARN"},
		{slog.LevelError, 17, "ERROR"},
		{slog.LevelInfo + 2, 11, "INFO+2"},
		{slog.LevelDebug - 2, 3, "DEBUG-2"},
	}
	for _, c := range cases {
		log.Log(context.Background(), c.level, "m")
	}
	recs := exp.records()
	if len(recs) != len(cases) {
		t.Fatalf("%d records, want %d", len(recs), len(cases))
	}
	for i, c := range cases {
		if recs[i].Severity() != c.sev || recs[i].SeverityText() != c.text {
			t.Errorf("level %v: severity %d %q, want %d %q", c.level, recs[i].Severity(), recs[i].SeverityText(), c.sev, c.text)
		}
	}
}

type status string

type point struct {
	X, Y int
	Tag  string `json:"tag,omitempty"`
}

func TestLoggerOTLPValues(t *testing.T) {
	var buf bytes.Buffer
	o, exp := memOTel(t)
	log := NewLogger(LogOptions{Stdout: &buf, Level: slog.LevelInfo, OTel: o})
	log.With("pre", 5*time.Second).WithGroup("call").Info("values",
		"dur", 10*time.Minute,
		"err", errors.New("boom"),
		"named", status("ok"),
		"pt", point{X: 1, Y: 2},
		"ints", []int{1, 2},
		"nilptr", (*point)(nil),
		slog.Group("inner", "n", 7, "s", "x"),
	)
	if !strings.Contains(buf.String(), `"dur":"10m0s"`) || !strings.Contains(buf.String(), `"pre":"5s"`) {
		t.Errorf("stdout durations: %s", buf.String())
	}
	recs := exp.records()
	if len(recs) != 1 {
		t.Fatalf("%d records", len(recs))
	}
	a := attrsOf(recs[0])
	if a["pre"].AsString() != "5s" {
		t.Errorf("pre = %v", a["pre"])
	}
	call := map[string]attribute.Value{}
	for _, kv := range a["call"].AsMap() {
		call[string(kv.Key)] = kv.Value
	}
	checks := map[string]string{
		"dur":   "10m0s",
		"err":   "boom",
		"named": "ok",
	}
	for k, want := range checks {
		if got := call[k].AsString(); got != want {
			t.Errorf("call.%s = %v, want %q", k, call[k], want)
		}
	}
	if got := call["pt"].String(); !strings.Contains(got, "X") || !strings.Contains(got, "1") {
		t.Errorf("call.pt = %s", got)
	}
	if s := call["ints"].AsSlice(); len(s) != 2 || s[1].AsInt64() != 2 {
		t.Errorf("call.ints = %v", call["ints"])
	}
	inner := call["inner"].AsMap()
	if len(inner) != 2 || inner[0].Value.AsInt64() != 7 {
		t.Errorf("call.inner = %v", inner)
	}
}

// TestLoggerStdoutGolden pins the stdout encoding: unchanged outside spans, two extra
// fields at the end of the line inside one.
func TestLoggerStdoutGolden(t *testing.T) {
	var buf bytes.Buffer
	log := NewLogger(LogOptions{Stdout: &buf, Level: slog.LevelInfo})
	callLog := WithCall(log, "call_1", "acme").With(KeyTrunk, "t1")
	callLog.Info("call ended", "status", "completed", "talk_ms", 1200, "token", core.Secret("hunter2"),
		"drain_deadline", 10*time.Minute)
	LoggerWithSpan(callLog, testSpanContext(t, true)).Warn("ending call", "ending", "bye")
	sc := testSpanContext(t, true)
	got := regexp.MustCompile(`"time":"[^"]*",`).ReplaceAllString(buf.String(), "")
	want := `{"level":"INFO","msg":"call ended","call_id":"call_1","consumer":"acme","trunk":"t1","status":"completed","talk_ms":1200,"token":"[REDACTED]","drain_deadline":"10m0s"}
{"level":"WARN","msg":"ending call","call_id":"call_1","consumer":"acme","trunk":"t1","ending":"bye","trace_id":"` +
		sc.TraceID().String() + `","span_id":"` + sc.SpanID().String() + `"}
`
	if got != want {
		t.Errorf("stdout:\n%s\nwant:\n%s", got, want)
	}
}

func TestLoggerNoStdoutWritesNothing(t *testing.T) {
	o, exp := memOTel(t)
	log := NewLogger(LogOptions{Stdout: nil, Level: slog.LevelInfo, OTel: o})
	log.Info("only otlp")
	if len(exp.records()) != 1 {
		t.Fatal("record not exported")
	}
}

type secretHolder struct {
	Name  string
	Token core.Secret
}

type secretValuer struct{ s core.Secret }

func (v secretValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.Any("inner", []core.Secret{v.s}))
}

// TestSecretNeverInOTLP sends a core.Secret in every shape through the real OTLP/HTTP log
// exporter to an in-process receiver (mutation guard M31).
func TestSecretNeverInOTLP(t *testing.T) {
	const val = "never-export-this-secret-9f8e7d6c5b4a"
	s := core.Secret(val)
	r := otlptest.NewReceiver(t)
	exp, err := otlploghttp.New(t.Context(),
		otlploghttp.WithEndpointURL(r.URL()+"/v1/logs"),
		otlploghttp.WithHTTPClient(r.HTTPClient()))
	if err != nil {
		t.Fatal(err)
	}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)))
	t.Cleanup(func() { _ = lp.Shutdown(context.Background()) })

	var stdout bytes.Buffer
	log := NewLogger(LogOptions{Stdout: &stdout, Level: slog.LevelDebug, OTel: &OTel{lp: lp}})
	log.With("bound", []core.Secret{s}).Info("shapes",
		"attr", s,
		"slice", []core.Secret{s, s},
		"map", map[string]core.Secret{"k": s},
		"struct", secretHolder{Name: "n", Token: s},
		"ptr", &s,
		"structptr", &secretHolder{Token: s},
		"nested", []map[string][]core.Secret{{"k": {s}}},
		"anyslice", []any{s, map[string]any{"x": s}},
		slog.Group("grp", "slice", []core.Secret{s}, slog.Group("deeper", "map", map[string]core.Secret{"k": s})),
		"valuer", secretValuer{s},
		"err", fmt.Errorf("dial failed with %v", s),
	)
	log.WithGroup("g").With("m", map[core.Secret]core.Secret{s: s}).Error("grouped", "s", []core.Secret{s})
	if err := lp.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.WaitFor(t, 5*time.Second, func() bool { return len(r.LogRecords()) >= 2 })

	found := false
	for _, body := range r.Raw() {
		if bytes.Contains(body, []byte(val)) {
			t.Fatalf("secret in OTLP payload: %q", body)
		}
		found = found || bytes.Contains(body, []byte("[REDACTED]"))
	}
	if !found {
		t.Fatal("no [REDACTED] in the OTLP payload: the attributes were lost")
	}
	if strings.Contains(stdout.String(), val) {
		t.Fatalf("secret on stdout: %s", stdout.String())
	}
}

// TestLoggerNeverBlocksOnExport logs through GosSIP's own pipeline (NewOTel, its log
// batcher and the OTLP/HTTP exporter) to a collector that never answers: logging never
// waits, and every record that cannot be queued is counted as a drop. Export warnings go
// to the same logger, as in cmd/gossip.
func TestLoggerNeverBlocksOnExport(t *testing.T) {
	r := otlptest.NewReceiver(t)
	r.SetBlackhole(true)
	opts := testOTelOptions(r)
	opts.Traces, opts.Metrics = false, false
	opts.LogQueue, opts.MaxBatch, opts.LogInterval = 64, 16, time.Millisecond
	opts.ExportTimeout = time.Minute
	o := newTestOTel(t, opts)
	log := NewLogger(LogOptions{Stdout: io.Discard, Level: slog.LevelInfo, OTel: o})
	o.SetWarnLogger(log, nil)
	const lines = 20000
	start := time.Now()
	for i := range lines {
		log.Info("line", "i", i)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("%d lines took %v with a stuck collector", lines, d)
	}
	s := o.Stats()[0]
	if s.Signal != SignalLogs {
		t.Fatalf("stats %+v", s)
	}
	if s.Dropped[DropQueueFull] < lines-64-16 {
		t.Errorf("queue_full = %d, want at least %d", s.Dropped[DropQueueFull], lines-64-16)
	}
	// Every record is accounted for: dropped, waiting or in the stuck export (the
	// "telemetry dropping" warning is one more record).
	var total uint64
	for _, n := range s.Dropped {
		total += n
	}
	total += s.Exported + uint64(s.Queued)
	if total != lines+1 {
		t.Errorf("accounted %d records, want %d: %+v", total, lines+1, s)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_ = o.Shutdown(ctx)
}

func BenchmarkLoggerFanout(b *testing.B) {
	exp := &discardExporter{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)))
	b.Cleanup(func() { _ = lp.Shutdown(context.Background()) })
	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	for _, bc := range []struct {
		name string
		o    *OTel
	}{
		{"stdout", nil},
		{"both", &OTel{lp: lp}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			log := LoggerWithSpan(WithCall(NewLogger(LogOptions{Stdout: io.Discard, Level: slog.LevelInfo, OTel: bc.o}),
				"call_1", "acme"), sc)
			b.ReportAllocs()
			for b.Loop() {
				log.Info("call ended", "status", "completed", "talk_ms", 1200, "sip_status", 200,
					"ring_ms", 3*time.Second, "answered", true)
			}
		})
	}
}

type discardExporter struct{}

func (discardExporter) Export(context.Context, []sdklog.Record) error { return nil }
func (discardExporter) Shutdown(context.Context) error                { return nil }
func (discardExporter) ForceFlush(context.Context) error              { return nil }
