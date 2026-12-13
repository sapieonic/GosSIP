package control

import (
	"fmt"
	"log/slog"

	"github.com/sapieonic/gossip/internal/core"
)

// These types keep a core.Secret in an unexported field (directly or inside another value),
// where fmt and slog text output cannot reach its redaction: they print as their name only
// (ADR 0040; core.TestNoSecretInUnexportedField).

// Format implements fmt.Formatter: control.Server never prints its fields.
func (*Server) Format(f fmt.State, _ rune) { core.FormatHolder(f, "control.Server") }

// LogValue implements slog.LogValuer.
func (*Server) LogValue() slog.Value { return core.HolderLogValue("control.Server") }

// Format implements fmt.Formatter: control.authenticator never prints its fields.
func (*authenticator) Format(f fmt.State, _ rune) { core.FormatHolder(f, "control.authenticator") }

// LogValue implements slog.LogValuer.
func (*authenticator) LogValue() slog.Value { return core.HolderLogValue("control.authenticator") }
