package dids

import (
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

// With operator-set DID prefixes (ADR 0039) the order of PUTs after a restart no longer
// decides who owns a number: a claim outside the consumer's prefixes is refused before the
// ownership check (so it says nothing about the owner), and the owner's claim succeeds.
// Without prefixes any number may be claimed, as before.
func TestDIDPrefixes(t *testing.T) {
	prefixes := map[core.ConsumerID][]string{agency: {"+91800010"}, voiceCore: {"+91800020", "+91800021"}}
	var results []PutResult
	tbl := New(Config{
		Trunks:          fakeTrunks{{Consumer: agency, ID: "main"}: true, {Consumer: voiceCore, ID: "main"}: true},
		AllowedPrefixes: func(c core.ConsumerID) []string { return prefixes[c] },
		OnPut:           func(_ core.ConsumerID, r PutResult) { results = append(results, r) },
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	_, _, err := tbl.Put(agency, "+918000200123", Spec{TrunkID: "main"})
	var pe *PrefixError
	if !errors.As(err, &pe) || pe.Number != "+918000200123" || !slices.Equal(pe.Prefixes, prefixes[agency]) {
		t.Fatalf("agency claim of voice-core's number: %v", err)
	}
	if _, created, err := tbl.Put(voiceCore, "+918000200123", Spec{TrunkID: "main"}); err != nil || !created {
		t.Fatalf("voice-core claim of its own number: %v", err)
	}
	if _, _, err := tbl.Put(agency, "+918000200123", Spec{TrunkID: "main"}); !errors.As(err, &pe) {
		t.Fatalf("agency claim of an owned number outside its prefixes: %v, want PrefixError (not 409)", err)
	}
	if _, _, err := tbl.Put(voiceCore, "+918000210001", Spec{TrunkID: "main"}); err != nil {
		t.Fatalf("second prefix: %v", err)
	}
	if want := []PutResult{PutNotAllowed, PutCreated, PutNotAllowed, PutCreated}; !slices.Equal(results, want) {
		t.Fatalf("results %v, want %v", results, want)
	}
	delete(prefixes, agency) // no prefixes: any number, as before ADR 0039
	if _, _, err := tbl.Put(agency, "+447700900123", Spec{TrunkID: "main"}); err != nil {
		t.Fatalf("consumer without prefixes: %v", err)
	}
}
