package dialog

import (
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sip"
)

// Test timers: T1 = 50 ms makes Timer B and the 64*T1 guards 3.2 s, so
// retransmission paths run quickly on loopback.
const (
	testT1 = 50 * time.Millisecond
	testT2 = 400 * time.Millisecond
	testT4 = 500 * time.Millisecond
)

func TestMain(m *testing.M) {
	// sipgo keeps its timers and default logger in package globals: set
	// them once, before any stack or peer exists.
	siplib.SetTimers(testT1, testT2, testT4)
	// Peers answer explicitly; no automatic 100 Trying after 200 ms.
	siplib.Timer_1xx = time.Hour
	sip.SetLibraryLogger(testLogger())
	os.Exit(m.Run())
}

// testLogger discards logs unless DIALOG_TEST_LOG is set.
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(logWriter(), &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func logWriter() io.Writer {
	if os.Getenv("DIALOG_TEST_LOG") != "" {
		return os.Stderr
	}
	return io.Discard
}
