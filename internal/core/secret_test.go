package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

const testSecret = "s3cr3t-value-that-must-never-leak-0123456789"

func TestSecretNeverFormatted(t *testing.T) {
	s := Secret(testSecret)
	type holder struct {
		Name  string
		Token Secret
		List  []Secret
		Ptr   *Secret
	}
	h := holder{Name: "x", Token: s, List: []Secret{s, s}, Ptr: &s}
	verbs := []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%10s", "%-10v"}
	for _, verb := range verbs {
		for _, arg := range []any{s, h, &h, []Secret{s}, map[string]Secret{"k": s}} {
			out := fmt.Sprintf(verb, arg)
			if strings.Contains(out, testSecret) || strings.Contains(out, fmt.Sprintf("%x", testSecret)) {
				t.Errorf("verb %s on %T leaked: %s", verb, arg, out)
			}
		}
	}
	if got := s.String(); got != redacted {
		t.Errorf("String() = %q", got)
	}
}

func TestSecretNeverLogged(t *testing.T) {
	s := Secret(testSecret)
	type holder struct {
		Token Secret
		List  []Secret
	}
	for name, h := range map[string]func(*bytes.Buffer) slog.Handler{
		"json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
		"text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
	} {
		var buf bytes.Buffer
		log := slog.New(h(&buf))
		log.Info("msg", "secret", s, "holder", holder{Token: s, List: []Secret{s}}, slog.Any("any", s),
			slog.Group("g", "inner", s), "ptr", &s)
		if strings.Contains(buf.String(), testSecret) {
			t.Errorf("%s handler leaked: %s", name, buf.String())
		}
		if !strings.Contains(buf.String(), redacted) {
			t.Errorf("%s handler did not show redaction marker: %s", name, buf.String())
		}
	}
}

func TestSecretJSON(t *testing.T) {
	b, err := json.Marshal(map[string]any{"v": Secret(testSecret), "l": []Secret{Secret(testSecret)}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), testSecret) {
		t.Errorf("json leaked: %s", b)
	}
}

func TestSecretMatches(t *testing.T) {
	s := Secret(testSecret)
	tests := []struct {
		name string
		s    Secret
		in   string
		want bool
	}{
		{"equal", s, testSecret, true},
		{"different", s, testSecret + "x", false},
		{"prefix", s, testSecret[:5], false},
		{"empty candidate", s, "", false},
		{"empty secret", "", "", false},
	}
	for _, tt := range tests {
		if got := tt.s.Matches(tt.in); got != tt.want {
			t.Errorf("%s: Matches = %v, want %v", tt.name, got, tt.want)
		}
	}
	if s.Reveal() != testSecret || s.Len() != len(testSecret) || s.IsZero() || !Secret("").IsZero() {
		t.Error("Reveal/Len/IsZero mismatch")
	}
}
