package ws

import (
	"fmt"
	"log/slog"

	"github.com/sapieonic/gossip/internal/core"
)

// These types keep a core.Secret in an unexported field (directly or inside another value),
// where fmt and slog text output cannot reach its redaction: they print as their name only
// (ADR 0040; core.TestNoSecretInUnexportedField).

// Format implements fmt.Formatter: ws.Conn never prints its fields.
func (*Conn) Format(f fmt.State, _ rune) { core.FormatHolder(f, "ws.Conn") }

// LogValue implements slog.LogValuer.
func (*Conn) LogValue() slog.Value { return core.HolderLogValue("ws.Conn") }
