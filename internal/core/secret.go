package core

import (
	"crypto/subtle"
	"fmt"
	"log/slog"
)

// redacted is what a Secret prints as in every textual form.
const redacted = "[REDACTED]"

// Secret is a credential (token, callback signing secret, trunk password) held
// in memory only. Every formatting path (fmt verbs, slog, JSON, text
// marshalling) prints "[REDACTED]"; the value is only reachable through
// Reveal, which call sites use to compute an HMAC or a digest response.
type Secret string

// Reveal returns the secret value. Never log or store its result.
func (s Secret) Reveal() string { return string(s) }

// Len reports the length of the secret value in bytes.
func (s Secret) Len() int { return len(s) }

// IsZero reports whether the secret is empty.
func (s Secret) IsZero() bool { return s == "" }

// Matches compares candidate with the secret in constant time (for equal
// lengths). An empty secret never matches.
func (s Secret) Matches(candidate string) bool {
	if s == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(s), []byte(candidate)) == 1
}

// String implements fmt.Stringer and always returns "[REDACTED]".
func (s Secret) String() string { return redacted }

// GoString implements fmt.GoStringer (the %#v verb).
func (s Secret) GoString() string { return `core.Secret("` + redacted + `")` }

// Format implements fmt.Formatter so that no verb (%s, %q, %x, %d, ...) can
// print the value.
func (s Secret) Format(f fmt.State, verb rune) {
	if verb == 'v' && f.Flag('#') {
		_, _ = f.Write([]byte(s.GoString()))
		return
	}
	_, _ = f.Write([]byte(redacted))
}

// LogValue implements slog.LogValuer.
func (s Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText implements encoding.TextMarshaler. Note that encoding/json
// uses a string-kinded map key as is, so never key a map by Secret.
func (s Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// MarshalJSON implements json.Marshaler.
func (s Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// FormatHolder writes name and "{[REDACTED]}" for every verb. A struct that keeps a Secret
// in an unexported field, directly or inside another value, implements fmt.Formatter
// with it: fmt cannot call Secret's own methods through an unexported field and would
// print the value raw (ADR 0040; TestNoSecretInUnexportedField).
func FormatHolder(f fmt.State, name string) {
	_, _ = f.Write([]byte(name + "{" + redacted + "}"))
}

// HolderLogValue is the slog.LogValuer counterpart of FormatHolder.
func HolderLogValue(name string) slog.Value { return slog.StringValue(name + "{" + redacted + "}") }
