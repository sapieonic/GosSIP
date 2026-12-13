package session

import (
	"fmt"
	"log/slog"

	"github.com/sapieonic/gossip/internal/core"
)

// These types keep a core.Secret in an unexported field (directly or inside another value),
// where fmt and slog text output cannot reach its redaction: they print as their name only
// (ADR 0040; core.TestNoSecretInUnexportedField).

// Format implements fmt.Formatter: session.Manager never prints its fields.
func (*Manager) Format(f fmt.State, _ rune) { core.FormatHolder(f, "session.Manager") }

// LogValue implements slog.LogValuer.
func (*Manager) LogValue() slog.Value { return core.HolderLogValue("session.Manager") }

// Format implements fmt.Formatter: session.call never prints its fields.
func (*call) Format(f fmt.State, _ rune) { core.FormatHolder(f, "session.call") }

// LogValue implements slog.LogValuer.
func (*call) LogValue() slog.Value { return core.HolderLogValue("session.call") }

// Format implements fmt.Formatter: session.inboundState never prints its fields.
func (*inboundState) Format(f fmt.State, _ rune) { core.FormatHolder(f, "session.inboundState") }

// LogValue implements slog.LogValuer.
func (*inboundState) LogValue() slog.Value { return core.HolderLogValue("session.inboundState") }
