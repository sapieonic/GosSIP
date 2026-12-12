package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The "export failing" line names the endpoint by scheme and host only, keeps at most
// 200 bytes of the collector's answer, and scrubs the credential of a Basic header in
// every form: encoded, decoded, and the instance id and token on their own.
func TestExportFailureLogRedactsEndpointBodyAndBasicParts(t *testing.T) {
	const id, token = "test-instance", "test-token-secret" // testAuth decoded
	var logBuf syncWriter
	o := &OTel{signals: map[string]*signalState{}, secrets: headerSecrets(map[string]string{"Authorization": testAuth})}
	st := &signalState{signal: SignalLogs}
	o.signals[SignalLogs] = st
	o.SetWarnLogger(slog.New(slog.NewJSONHandler(&logBuf, nil)), nil)

	body := "invalid credentials for " + id + ":" + token + " (instance " + id + ", token " + token + ") " + strings.Repeat("x", 400)
	fails := []error{
		errors.New("failed to send logs to https://otlp.example.net/otlp/tenant-path/v1/logs?q=1: 401 Unauthorized (body: " + body + ")"),
		&url.Error{Op: "Post", URL: "https://otlp.example.net/otlp/tenant-path/v1/logs", Err: errors.New("dial tcp: connection refused")},
		fmt.Errorf("retry-able request failure: body: %s", body),
	}
	for _, err := range fails {
		st.lastWarn = time.Time{}
		o.exportFailed(st, err)
	}
	lines := strings.Split(strings.TrimSpace(logBuf.String()), "\n")
	if len(lines) != len(fails) {
		t.Fatalf("%d lines:\n%s", len(lines), logBuf.String())
	}
	for i, line := range lines {
		for _, leak := range []string{"tenant-path", "/v1/logs", "q=1", id, token, testAuth, "dGVzdC1pbnN0YW5jZTp0ZXN0LXRva2VuLXNlY3JldA"} {
			if strings.Contains(line, leak) {
				t.Errorf("line %d contains %q: %s", i, leak, line)
			}
		}
		var rec struct{ Error string }
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rec.Error, "https://otlp.example.net") && !strings.Contains(rec.Error, "body:") {
			t.Errorf("line %d lost the endpoint host: %s", i, rec.Error)
		}
		if j := strings.Index(rec.Error, "body: "); j >= 0 {
			if n := len(rec.Error) - j - len("body: "); n > 200+len("…") {
				t.Errorf("line %d: body excerpt of %d bytes: %s", i, n, rec.Error)
			}
		}
	}
}
