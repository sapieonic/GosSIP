package sip

import (
	"io"
	"log/slog"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// sipgo's package-level logger is a global: set it once, before any test
	// starts a stack.
	SetLibraryLogger(slog.New(slog.NewTextHandler(logWriter(), &slog.HandlerOptions{Level: slog.LevelDebug})))
	os.Exit(m.Run())
}

// logWriter discards test logs unless SIP_TEST_LOG is set.
func logWriter() io.Writer {
	if os.Getenv("SIP_TEST_LOG") != "" {
		return os.Stderr
	}
	return io.Discard
}
