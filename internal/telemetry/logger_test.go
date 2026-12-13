package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

func TestNewLoggerJSONAndLevel(t *testing.T) {
	tests := []struct {
		level   slog.Level
		logged  []string
		dropped []string
	}{
		{slog.LevelInfo, []string{"info", "warn", "error"}, []string{"debug"}},
		{slog.LevelDebug, []string{"debug", "info"}, nil},
		{slog.LevelError, []string{"error"}, []string{"info", "warn"}},
	}
	for _, tt := range tests {
		var buf bytes.Buffer
		log := newJSONLogger(&buf, tt.level)
		log.Debug("debug")
		log.Info("info")
		log.Warn("warn")
		log.Error("error")
		var msgs []string
		for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("not JSON: %q", line)
			}
			msgs = append(msgs, rec["msg"].(string))
		}
		joined := strings.Join(msgs, ",")
		for _, m := range tt.logged {
			if !strings.Contains(joined, m) {
				t.Errorf("level %v: %q not logged (%s)", tt.level, m, joined)
			}
		}
		for _, m := range tt.dropped {
			if strings.Contains(joined, m) {
				t.Errorf("level %v: %q logged (%s)", tt.level, m, joined)
			}
		}
	}
}

func TestNewLoggerRedactsSecrets(t *testing.T) {
	const val = "never-print-this-secret-value-0123456789"
	var buf bytes.Buffer
	log := newJSONLogger(&buf, slog.LevelDebug)
	s := core.Secret(val)
	log.Info("x", "token", s, "list", []core.Secret{s}, "nested", struct{ T core.Secret }{s})
	if strings.Contains(buf.String(), val) {
		t.Fatalf("secret leaked: %s", buf.String())
	}
}

func TestCallScopedLoggers(t *testing.T) {
	var buf bytes.Buffer
	base := newJSONLogger(&buf, slog.LevelInfo)
	tests := []struct {
		name string
		log  *slog.Logger
		want map[string]string
	}{
		{"with call", WithCall(base, "c-1", "acme"), map[string]string{KeyCallID: "c-1", KeyConsumer: "acme"}},
		{"with consumer", WithConsumer(base, "acme"), map[string]string{KeyConsumer: "acme"}},
		{"from context", LoggerFrom(ContextWithLogger(context.Background(), WithCall(base, "c-2", "b")), nil),
			map[string]string{KeyCallID: "c-2", KeyConsumer: "b"}},
		{"context fallback", LoggerFrom(context.Background(), WithConsumer(base, "f")), map[string]string{KeyConsumer: "f"}},
	}
	for _, tt := range tests {
		buf.Reset()
		tt.log.Info("m")
		var rec map[string]any
		if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		for k, v := range tt.want {
			if rec[k] != v {
				t.Errorf("%s: %s = %v, want %s", tt.name, k, rec[k], v)
			}
		}
	}
	if WithCall(nil, "x", "y") == nil || LoggerFrom(context.Background(), nil) != slog.Default() {
		t.Error("nil logger handling")
	}
}

func TestLoggerWritesReadableDurations(t *testing.T) {
	var buf bytes.Buffer
	newJSONLogger(&buf, slog.LevelInfo).Info("x", "drain_deadline", 10*time.Minute)
	if !strings.Contains(buf.String(), `"drain_deadline":"10m0s"`) {
		t.Fatalf("duration not readable: %s", buf.String())
	}
}

// newJSONLogger is the stdout sink of NewLogger alone, at the given minimum level.
func newJSONLogger(w io.Writer, level slog.Leveler) *slog.Logger { //nolint:misspell // stdlib identifier
	return NewLogger(LogOptions{Stdout: w, Level: level})
}
