package dids

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

const num = "+918047112233"

func TestPutCreateAndReplace(t *testing.T) {
	tbl, clock, counts := newTestTable(t)
	d, created, err := tbl.Put(agency, num, Spec{TrunkID: "main"})
	if err != nil || !created {
		t.Fatalf("create: %v created=%v", err, created)
	}
	want := DID{Number: num, Consumer: agency, TrunkID: "main", CreatedAt: t0, UpdatedAt: t0}
	if d != want {
		t.Fatalf("created %+v, want %+v", d, want)
	}
	clock.Set(t0.Add(time.Minute))
	d, created, err = tbl.Put(agency, num, Spec{TrunkID: "backup", OfferURL: ptr("https://a.example/offer"), FallbackClipID: ptr("busy-hi-en")})
	if err != nil || created {
		t.Fatalf("replace: %v created=%v", err, created)
	}
	want = DID{Number: num, Consumer: agency, TrunkID: "backup", OfferURL: "https://a.example/offer",
		FallbackClipID: "busy-hi-en", CreatedAt: t0, UpdatedAt: t0.Add(time.Minute)}
	if d != want {
		t.Fatalf("replaced %+v, want %+v", d, want)
	}
	// Full replace: optional fields left out are cleared.
	d, _, _ = tbl.Put(agency, num, Spec{TrunkID: "backup"})
	if d.OfferURL != "" || d.FallbackClipID != "" {
		t.Fatalf("PUT did not replace fully: %+v", d)
	}
	if got, ok := tbl.Get(agency, num); !ok || got != d {
		t.Fatalf("Get = %+v %v", got, ok)
	}
	if d.Trunk() != (core.TrunkKey{Consumer: agency, ID: "backup"}) {
		t.Fatalf("Trunk() = %v", d.Trunk())
	}
	if counts.get(agency, PutCreated) != 1 || counts.get(agency, PutReplaced) != 2 {
		t.Fatalf("counts %+v", counts.n)
	}
}

func TestPutErrors(t *testing.T) {
	long := "https://a.example/" + string(make([]byte, MaxOfferURLLength))
	tests := []struct {
		name    string
		c       core.ConsumerID
		number  string
		spec    Spec
		field   string // validation field, or ""
		problem string
		err     error
		result  PutResult
	}{
		{"no plus", agency, "918047112233", Spec{TrunkID: "main"}, "number", trunks.ProblemPattern, nil, PutInvalid},
		{"leading zero", agency, "+018047112233", Spec{TrunkID: "main"}, "number", trunks.ProblemPattern, nil, PutInvalid},
		{"too short", agency, "+91804", Spec{TrunkID: "main"}, "number", trunks.ProblemPattern, nil, PutInvalid},
		{"too long", agency, "+9180471122334455", Spec{TrunkID: "main"}, "number", trunks.ProblemPattern, nil, PutInvalid},
		{"space for plus", agency, " 918047112233", Spec{TrunkID: "main"}, "number", trunks.ProblemPattern, nil, PutInvalid},
		{"encoded plus", agency, "%2B918047112233", Spec{TrunkID: "main"}, "number", trunks.ProblemPattern, nil, PutInvalid},
		{"no trunk", agency, num, Spec{}, "trunk_id", trunks.ProblemRequired, nil, PutInvalid},
		{"bad trunk id", agency, num, Spec{TrunkID: "-x"}, "trunk_id", trunks.ProblemPattern, nil, PutInvalid},
		{"offer url scheme", agency, num, Spec{TrunkID: "main", OfferURL: ptr("ftp://x")}, "offer_url", trunks.ProblemPattern, nil, PutInvalid},
		{"offer url empty", agency, num, Spec{TrunkID: "main", OfferURL: ptr("")}, "offer_url", trunks.ProblemPattern, nil, PutInvalid},
		{"offer url long", agency, num, Spec{TrunkID: "main", OfferURL: &long}, "offer_url", trunks.ProblemMaxLength, nil, PutInvalid},
		{"clip pattern", agency, num, Spec{TrunkID: "main", FallbackClipID: ptr("Busy")}, "fallback_clip_id", trunks.ProblemPattern, nil, PutInvalid},
		{"unknown clip", agency, num, Spec{TrunkID: "main", FallbackClipID: ptr("nope")}, "fallback_clip_id", ProblemUnknownClip, nil, PutInvalid},
		{"unknown trunk", agency, num, Spec{TrunkID: "ghost"}, "", "", ErrTrunkNotFound, PutTrunkNotFound},
		{"other consumer's trunk", agency, num, Spec{TrunkID: "airtel-pri-1"}, "", "", ErrTrunkNotFound, PutTrunkNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tbl, _, counts := newTestTable(t)
			_, _, err := tbl.Put(tt.c, tt.number, tt.spec)
			if tt.field != "" {
				var ve *ValidationError
				if !errors.As(err, &ve) {
					t.Fatalf("err = %v, want validation error", err)
				}
				if f := ve.First(); f.Field != tt.field || f.Problem != tt.problem {
					t.Fatalf("first field %s/%s, want %s/%s", f.Field, f.Problem, tt.field, tt.problem)
				}
			} else if !errors.Is(err, tt.err) {
				t.Fatalf("err = %v, want %v", err, tt.err)
			}
			if counts.get(tt.c, tt.result) != 1 {
				t.Fatalf("OnPut not told %s: %+v", tt.result, counts.n)
			}
			if tbl.Len() != 0 {
				t.Fatal("refused PUT stored a DID")
			}
		})
	}
}

func TestPutInvalidConsumer(t *testing.T) {
	tbl, _, _ := newTestTable(t)
	if _, _, err := tbl.Put("", num, Spec{TrunkID: "main"}); err == nil {
		t.Fatal("empty consumer accepted")
	}
}

func TestNoClipsInstalled(t *testing.T) {
	tbl := New(Config{Trunks: fakeTrunks{{Consumer: agency, ID: "main"}: true}})
	_, _, err := tbl.Put(agency, num, Spec{TrunkID: "main", FallbackClipID: ptr("busy-hi-en")})
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.First().Problem != ProblemUnknownClip {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := tbl.Put(agency, num, Spec{TrunkID: "main"}); err != nil {
		t.Fatal(err)
	}
}

func TestSingleOwnership(t *testing.T) {
	tbl, _, counts := newTestTable(t)
	if _, _, err := tbl.Put(agency, num, Spec{TrunkID: "main"}); err != nil {
		t.Fatal(err)
	}
	_, _, err := tbl.Put(voiceCore, num, Spec{TrunkID: "main"})
	if !errors.Is(err, ErrOwnedByOther) {
		t.Fatalf("other consumer's PUT: %v, want ErrOwnedByOther", err)
	}
	if err.Error() == "" || strings.Contains(err.Error(), string(agency)) {
		t.Fatalf("error names the owner: %q", err)
	}
	if counts.get(voiceCore, PutOwnedByOther) != 1 {
		t.Fatalf("conflict not counted: %+v", counts.n)
	}
	if d, _ := tbl.Lookup(num); d.Consumer != agency || d.TrunkID != "main" {
		t.Fatalf("conflicting PUT changed the DID: %+v", d)
	}
	// Only the owner releases the number.
	if tbl.Delete(voiceCore, num) {
		t.Fatal("other consumer deleted the DID")
	}
	if _, ok := tbl.Lookup(num); !ok {
		t.Fatal("DID gone after foreign delete")
	}
	if !tbl.Delete(agency, num) {
		t.Fatal("owner could not delete")
	}
	if tbl.Delete(agency, num) {
		t.Fatal("second delete reported true")
	}
	if _, created, err := tbl.Put(voiceCore, num, Spec{TrunkID: "main"}); err != nil || !created {
		t.Fatalf("claim after release: %v %v", err, created)
	}
}

func TestIsolation(t *testing.T) {
	tbl, _, _ := newTestTable(t)
	if _, _, err := tbl.Put(agency, num, Spec{TrunkID: "main"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := tbl.Get(voiceCore, num); ok {
		t.Fatal("other consumer can read the DID")
	}
	if _, ok := tbl.Get(agency, "+918047112234"); ok {
		t.Fatal("unknown number found")
	}
	if items, next, err := tbl.List(voiceCore, Page{}); err != nil || len(items) != 0 || next != "" {
		t.Fatalf("other consumer's list: %v %q %v", items, next, err)
	}
	if n := tbl.DIDCount(voiceCore, "main"); n != 0 {
		t.Fatalf("DIDCount across consumers = %d", n)
	}
	if n := tbl.DIDCount(agency, "main"); n != 1 {
		t.Fatalf("DIDCount = %d", n)
	}
	// Lookup is the inbound path: any owner.
	if d, ok := tbl.Lookup(num); !ok || d.Consumer != agency {
		t.Fatalf("Lookup = %+v %v", d, ok)
	}
}

// TestConcurrentOwnership races two consumers for the same free numbers:
// each number ends up with exactly one owner, every PUT of the other
// consumer fails with ErrOwnedByOther, and none of them changed it.
func TestConcurrentOwnership(t *testing.T) {
	tbl, _, _ := newTestTable(t)
	const numbers, rounds = 20, 25
	type res struct {
		c   core.ConsumerID
		n   string
		err error
	}
	results := make(chan res, numbers*rounds*2)
	var start sync.WaitGroup
	start.Add(1)
	var wg sync.WaitGroup
	for i := range numbers {
		n := fmt.Sprintf("+9180470000%02d", i)
		for _, c := range []core.ConsumerID{agency, voiceCore} {
			for range rounds {
				wg.Add(1)
				go func() {
					defer wg.Done()
					start.Wait()
					_, _, err := tbl.Put(c, n, Spec{TrunkID: "main"})
					results <- res{c, n, err}
				}()
			}
		}
	}
	start.Done()
	wg.Wait()
	close(results)
	ok := map[string]map[core.ConsumerID]int{}
	conflicts := map[string]map[core.ConsumerID]int{}
	for r := range results {
		m := ok
		switch {
		case r.err == nil:
		case errors.Is(r.err, ErrOwnedByOther):
			m = conflicts
		default:
			t.Fatalf("unexpected error %v", r.err)
		}
		if m[r.n] == nil {
			m[r.n] = map[core.ConsumerID]int{}
		}
		m[r.n][r.c]++
	}
	for i := range numbers {
		n := fmt.Sprintf("+9180470000%02d", i)
		d, found := tbl.Lookup(n)
		if !found {
			t.Fatalf("%s has no owner", n)
		}
		other := agency
		if d.Consumer == agency {
			other = voiceCore
		}
		if ok[n][d.Consumer] != rounds || ok[n][other] != 0 {
			t.Fatalf("%s: successes %+v, owner %s", n, ok[n], d.Consumer)
		}
		if conflicts[n][other] != rounds || conflicts[n][d.Consumer] != 0 {
			t.Fatalf("%s: conflicts %+v, owner %s", n, conflicts[n], d.Consumer)
		}
	}
}

func TestList(t *testing.T) {
	tbl, _, _ := newTestTable(t)
	var all []string
	for i := range 7 {
		n := fmt.Sprintf("+9180471122%02d", 30-i) // inserted out of order
		trunk := "main"
		if i%2 == 1 {
			trunk = "backup"
		}
		if _, _, err := tbl.Put(agency, n, Spec{TrunkID: trunk}); err != nil {
			t.Fatal(err)
		}
		all = append(all, n)
	}
	if _, _, err := tbl.Put(voiceCore, "+919900000000", Spec{TrunkID: "main"}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(all)

	var got []string
	cur := ""
	pages := 0
	for {
		items, next, err := tbl.List(agency, Page{Limit: 3, Cursor: cur})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, d := range items {
			got = append(got, d.Number)
		}
		if next == "" {
			break
		}
		cur = next
	}
	if !slices.Equal(got, all) || pages != 3 {
		t.Fatalf("paged %v in %d pages, want %v", got, pages, all)
	}

	items, _, err := tbl.List(agency, Page{TrunkID: "backup"})
	if err != nil || len(items) != 3 {
		t.Fatalf("trunk filter: %d items, %v", len(items), err)
	}
	for _, d := range items {
		if d.TrunkID != "backup" {
			t.Fatalf("filter leaked %+v", d)
		}
	}

	for _, p := range []Page{{Limit: -1}, {Limit: trunks.MaxPageLimit + 1}, {Cursor: "!!"}, {Cursor: encodeCursor("x")}} {
		var ve *ValidationError
		if _, _, err := tbl.List(agency, p); !errors.As(err, &ve) {
			t.Fatalf("page %+v: err %v", p, err)
		}
	}
}

// TestTrunkRegistryIntegration wires the table to the real trunk registry:
// a DID needs the caller's trunk, and the trunk cannot be deleted while a
// DID points at it.
func TestTrunkRegistryIntegration(t *testing.T) {
	var tbl *Table
	reg := trunks.New(trunks.Config{
		Guard: trunks.PublicGuard{}.AllowLoopbackForTests(),
		DIDs:  didCheckerFunc(func(c core.ConsumerID, id string) int { return tbl.DIDCount(c, id) }),
	})
	t.Cleanup(reg.Close)
	tbl = New(Config{Trunks: reg})
	spec := trunks.Spec{
		Host: "127.0.0.1", Transport: "udp", Auth: trunks.AuthSpec{Mode: trunks.AuthIP},
		NumberFormat: "e164_plus", CallerIDHeader: "from", MaxChannels: 1, CPS: 1,
	}
	if _, _, err := reg.Put(t.Context(), agency, "main", spec); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tbl.Put(voiceCore, num, Spec{TrunkID: "main"}); !errors.Is(err, ErrTrunkNotFound) {
		t.Fatalf("other consumer's trunk: %v", err)
	}
	if _, _, err := tbl.Put(agency, num, Spec{TrunkID: "main"}); err != nil {
		t.Fatal(err)
	}
	err := reg.Delete(agency, "main")
	var inUse *trunks.InUseError
	if !errors.As(err, &inUse) || inUse.DIDCount != 1 {
		t.Fatalf("trunk delete with a DID: %v", err)
	}
	tbl.Delete(agency, num)
	if err := reg.Delete(agency, "main"); err != nil {
		t.Fatal(err)
	}
}

type didCheckerFunc func(c core.ConsumerID, id string) int

func (f didCheckerFunc) DIDCount(c core.ConsumerID, id string) int { return f(c, id) }

func TestMaxDIDs(t *testing.T) {
	tbl := New(Config{
		Trunks: fakeTrunks{{Consumer: agency, ID: "main"}: true, {Consumer: voiceCore, ID: "main"}: true},
		MaxDIDs: func(c core.ConsumerID) int {
			if c == agency {
				return 2
			}
			return 0
		},
	})
	put := func(c core.ConsumerID, n string) error {
		_, _, err := tbl.Put(c, n, Spec{TrunkID: "main"})
		return err
	}
	for _, n := range []string{"+918047110001", "+918047110002"} {
		if err := put(agency, n); err != nil {
			t.Fatal(err)
		}
	}
	err := put(agency, "+918047110003")
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.First().Problem != trunks.ProblemLimitReached || ve.First().Field != "number" {
		t.Fatalf("over the limit: %v", err)
	}
	if err := put(agency, "+918047110002"); err != nil { // replacing is not creating
		t.Fatal(err)
	}
	if err := put(voiceCore, "+918047110003"); err != nil { // no limit for voice-core
		t.Fatal(err)
	}
	tbl.Delete(agency, "+918047110001")
	if err := put(agency, "+918047110004"); err != nil {
		t.Fatalf("after a release: %v", err)
	}
}
