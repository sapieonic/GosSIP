package app

import (
	"fmt"
	"log/slog"

	"github.com/sapieonic/gossip/internal/core"
)

// These types keep a core.Secret in an unexported field (directly or inside another value),
// where fmt and slog text output cannot reach its redaction: they print as their name only
// (ADR 0040; core.TestNoSecretInUnexportedField).

// Format implements fmt.Formatter: app.App never prints its fields.
func (*App) Format(f fmt.State, _ rune) { core.FormatHolder(f, "app.App") }

// LogValue implements slog.LogValuer.
func (*App) LogValue() slog.Value { return core.HolderLogValue("app.App") }
