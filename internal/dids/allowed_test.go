package dids

import (
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
)

// newPrefixTable is newTestTable with DID prefixes: agency owns +9180456, voice-core +9122.
func newPrefixTable(t *testing.T) (*Table, *putCounts) {
	t.Helper()
	cfg := config.Config{Consumers: map[core.ConsumerID]config.Consumer{
		agency:    {ID: agency, DIDPrefixes: []string{"+9180456"}},
		voiceCore: {ID: voiceCore, DIDPrefixes: []string{"+9122"}},
	}}
	counts := &putCounts{}
	tbl := New(Config{
		Trunks: fakeTrunks{
			{Consumer: agency, ID: "main"}:    true,
			{Consumer: voiceCore, ID: "main"}: true,
		},
		Allowed: cfg.DIDAllowed,
		OnPut:   counts.record,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return tbl, counts
}

// TestPrefixAllowlist: a consumer cannot claim a number of another consumer's range, even
// first (M5), and keeps claiming its own.
func TestPrefixAllowlist(t *testing.T) {
	tbl, counts := newPrefixTable(t)
	const bNumber = "+912212345678"

	_, _, err := tbl.Put(agency, bNumber, Spec{TrunkID: "main"})
	if !errors.Is(err, ErrNumberNotAllowed) {
		t.Fatalf("agency claiming voice-core's number: %v, want ErrNumberNotAllowed", err)
	}
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.First().Field != "number" || ve.First().Problem != ProblemNotAllowed {
		t.Fatalf("error %#v, want a ValidationError on number/not_allowed", err)
	}
	if counts.get(agency, PutNotAllowed) != 1 {
		t.Fatalf("refusal not counted: %+v", counts.n)
	}
	if _, ok := tbl.Lookup(bNumber); ok {
		t.Fatal("refused number was stored")
	}
	// Outside every range.
	if _, _, err := tbl.Put(agency, "+15551234567", Spec{TrunkID: "main"}); !errors.Is(err, ErrNumberNotAllowed) {
		t.Fatalf("agency claiming an unlisted number: %v", err)
	}
	// The rightful owner claims it, and agency still claims its own range.
	if _, created, err := tbl.Put(voiceCore, bNumber, Spec{TrunkID: "main"}); err != nil || !created {
		t.Fatalf("voice-core claiming its number: %v %v", err, created)
	}
	if _, created, err := tbl.Put(agency, "+918045600001", Spec{TrunkID: "main"}); err != nil || !created {
		t.Fatalf("agency claiming its number: %v %v", err, created)
	}
	// A schema error is reported before the allowlist.
	if _, _, err := tbl.Put(agency, "12345", Spec{TrunkID: "main"}); errors.Is(err, ErrNumberNotAllowed) || !errors.As(err, &ve) {
		t.Fatalf("malformed number: %v, want a pattern error", err)
	}
}

// TestNilAllowlistKeepsFirstCome: without Allowed every number may be claimed and the
// single-owner check alone decides.
func TestNilAllowlistKeepsFirstCome(t *testing.T) {
	tbl, _, _ := newTestTable(t)
	if _, _, err := tbl.Put(agency, "+912212345678", Spec{TrunkID: "main"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tbl.Put(voiceCore, "+912212345678", Spec{TrunkID: "main"}); !errors.Is(err, ErrOwnedByOther) {
		t.Fatalf("second claim: %v, want ErrOwnedByOther", err)
	}
}
