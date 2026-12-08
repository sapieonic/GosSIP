package telemetry

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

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
		log := NewLogger(&buf, tt.level)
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
	log := NewLogger(&buf, slog.LevelDebug)
	s := core.Secret(val)
	log.Info("x", "token", s, "list", []core.Secret{s}, "nested", struct{ T core.Secret }{s})
	if strings.Contains(buf.String(), val) {
		t.Fatalf("secret leaked: %s", buf.String())
	}
}
