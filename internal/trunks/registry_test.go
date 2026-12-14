package trunks

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/sip"
)

func TestCrossConsumerIsolation(t *testing.T) {
	res := newResolver("a.carrier.test", []netip.Addr{pubA}, "b.carrier.test", []netip.Addr{pubB})
	r, _ := newTestRegistry(t, res, nil)

	sa := validSpec()
	sa.Host = "a.carrier.test"
	sb := validSpec()
	sb.Host = "b.carrier.test"
	if _, created, err := r.Put(context.Background(), agency, "main", sa); err != nil || !created {
		t.Fatalf("agency main: created=%v err=%v", created, err)
	}
	// Same id under another consumer is another trunk, created too.
	if _, created, err := r.Put(context.Background(), voiceCore, "main", sb); err != nil || !created {
		t.Fatalf("voice-core main: created=%v err=%v", created, err)
	}
	mustPut(t, r, agency, "only-agency", sa)

	tests := []struct {
		name     string
		consumer core.ConsumerID
		id       string
		wantOK   bool
		wantHost string
	}{
		{"own trunk", agency, "main", true, "a.carrier.test"},
		{"same id, other consumer", voiceCore, "main", true, "b.carrier.test"},
		{"other consumer's id", voiceCore, "only-agency", false, ""},
		{"unknown", agency, "nope", false, ""},
		{"unknown consumer", "ghost", "main", false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := r.Get(tt.consumer, tt.id)
			if ok != tt.wantOK {
				t.Fatalf("Get ok = %v, want %v", ok, tt.wantOK)
			}
			if ok && (got.Host != tt.wantHost || got.Consumer != tt.consumer || got.ID != tt.id) {
				t.Fatalf("Get = %s/%s host %s", got.Consumer, got.ID, got.Host)
			}
			if !ok {
				if err := r.Delete(tt.consumer, tt.id); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Delete = %v, want ErrNotFound", err)
				}
				if _, err := r.Check(context.Background(), tt.consumer, tt.id); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Check = %v, want ErrNotFound", err)
				}
				if err := r.Dialable(core.TrunkKey{Consumer: tt.consumer, ID: tt.id}); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Dialable = %v, want ErrNotFound", err)
				}
			}
		})
	}

	// Lists hold only the caller's trunks.
	items, _, err := r.List(voiceCore, Page{})
	if err != nil || len(items) != 1 || items[0].ID != "main" || items[0].Consumer != voiceCore {
		t.Fatalf("List(voice-core) = %+v, %v", items, err)
	}
	// Deleting voice-core's main leaves agency's main alone.
	if err := r.Delete(voiceCore, "main"); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Get(agency, "main"); !ok {
		t.Fatal("agency/main gone after deleting voice-core/main")
	}
	if _, ok := r.Get(voiceCore, "main"); ok {
		t.Fatal("voice-core/main still there")
	}
}

func TestPutReplaceReresolves(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	clock := newFakeClock()
	r, src := newTestRegistry(t, res, func(c *Config) { c.Clock = clock })

	first := mustPut(t, r, agency, "main", validSpec())
	if first.ResolvedAddresses[0] != pubA.String() {
		t.Fatalf("resolved %v", first.ResolvedAddresses)
	}
	clock.Advance(time.Minute)
	res.set("sip.carrier.test", pubB, pubC)
	spec := validSpec()
	spec.MaxChannels = 99
	second, created, err := r.Put(context.Background(), agency, "main", spec)
	if err != nil || created {
		t.Fatalf("replace: created=%v err=%v", created, err)
	}
	if !reflect.DeepEqual(second.ResolvedAddresses, []string{pubB.String(), pubC.String()}) {
		t.Fatalf("not re-resolved: %v", second.ResolvedAddresses)
	}
	if second.MaxChannels != 99 {
		t.Fatalf("not replaced: max_channels %d", second.MaxChannels)
	}
	if time.Time(second.CreatedAt) != time.Time(first.CreatedAt) || !time.Time(second.UpdatedAt).After(time.Time(first.UpdatedAt)) {
		t.Fatalf("timestamps: created %v→%v updated %v→%v", first.CreatedAt, second.CreatedAt, first.UpdatedAt, second.UpdatedAt)
	}
	want := []netip.Prefix{netip.PrefixFrom(pubB, 32), netip.PrefixFrom(pubC, 32)}
	if got := src.last(); !reflect.DeepEqual(got, want) {
		t.Fatalf("source filter = %v, want %v", got, want)
	}
	if got := r.BySource(pubA); len(got) != 0 {
		t.Fatalf("old address still a source: %v", got)
	}
}

// TestFixtureRoundTrip pushes api/fixtures/trunk-put-request.json and checks
// the view against the Trunk schema and trunk-put-response.json.
func TestFixtureRoundTrip(t *testing.T) {
	body, err := os.ReadFile("../../api/fixtures/trunk-put-request.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec Spec
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		t.Fatal(err)
	}
	if spec.Auth.Password.Reveal() != "s3cret-for-tests-only" {
		t.Fatal("password not decoded")
	}
	// The fixtures use documentation addresses (203.0.113.0/24).
	res := newResolver("sip.trunk-provider.example", []netip.Addr{netip.MustParseAddr("203.0.113.10")})
	r, _ := newTestRegistry(t, res, func(c *Config) {
		c.Guard = PublicGuard{Resolver: res}.AllowClassesForTests(netguard.ClassDocumentation)
	})
	view, created, err := r.Put(context.Background(), agency, "vobiz-mumbai-1", spec)
	if err != nil || !created {
		t.Fatalf("Put: created=%v err=%v", created, err)
	}
	got, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "s3cret") || strings.Contains(string(got), "password\"") {
		t.Fatalf("password leaked: %s", got)
	}
	if err := contract.ValidateComponent("Trunk", got); err != nil {
		t.Fatalf("view does not match Trunk schema: %v\n%s", err, got)
	}
	wantBody, err := os.ReadFile("../../api/fixtures/trunk-put-response.json")
	if err != nil {
		t.Fatal(err)
	}
	var gotMap, wantMap map[string]any
	_ = json.Unmarshal(got, &gotMap)
	_ = json.Unmarshal(wantBody, &wantMap)
	for _, m := range []map[string]any{gotMap, wantMap} {
		delete(m, "created_at")
		delete(m, "updated_at")
	}
	if !reflect.DeepEqual(gotMap, wantMap) {
		t.Fatalf("view differs from fixture\n got: %v\nwant: %v", gotMap, wantMap)
	}

	// The list page validates too.
	items, next, err := r.List(agency, Page{})
	if err != nil || next != "" || len(items) != 1 {
		t.Fatalf("List = %d items, next %q, err %v", len(items), next, err)
	}
	page, _ := json.Marshal(map[string]any{"items": items, "next_cursor": nil})
	if err := contract.ValidateComponent("TrunkList", page); err != nil {
		t.Fatalf("list page: %v", err)
	}
}

func TestDeleteRefusedWhileDIDsReferenceTrunk(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	dids := fakeDIDs{{Consumer: agency, ID: "main"}: 2}
	var forgotten []core.TrunkKey
	r, src := newTestRegistry(t, res, func(c *Config) {
		c.DIDs = dids
		c.OnDelete = func(k core.TrunkKey) { forgotten = append(forgotten, k) }
	})
	mustPut(t, r, agency, "main", validSpec())
	mustPut(t, r, voiceCore, "main", validSpec())

	err := r.Delete(agency, "main")
	var inUse *InUseError
	if !errors.Is(err, ErrInUse) || !errors.As(err, &inUse) || inUse.DIDCount != 2 {
		t.Fatalf("Delete = %v, want InUseError with 2 DIDs", err)
	}
	if _, ok := r.Get(agency, "main"); !ok {
		t.Fatal("refused delete removed the trunk")
	}
	// voice-core's "main" has no DIDs (the count is per consumer).
	if err := r.Delete(voiceCore, "main"); err != nil {
		t.Fatalf("voice-core delete: %v", err)
	}
	dids[core.TrunkKey{Consumer: agency, ID: "main"}] = 0
	if err := r.Delete(agency, "main"); err != nil {
		t.Fatalf("delete after DIDs gone: %v", err)
	}
	if err := r.Delete(agency, "main"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v", err)
	}
	if len(forgotten) != 2 {
		t.Fatalf("OnDelete calls = %v", forgotten)
	}
	if got := src.last(); len(got) != 0 {
		t.Fatalf("source filter after deleting everything = %v", got)
	}
	if got := r.BySource(pubA); len(got) != 0 {
		t.Fatalf("BySource after delete = %v", got)
	}
}

func TestListPagination(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	r, _ := newTestRegistry(t, res, nil)
	for _, id := range []string{"e", "a", "c", "b", "d"} {
		mustPut(t, r, agency, id, validSpec())
	}
	mustPut(t, r, voiceCore, "aa", validSpec())

	var got []string
	cursor := ""
	pages := 0
	for {
		items, next, err := r.List(agency, Page{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, it := range items {
			got = append(got, it.ID)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if want := []string{"a", "b", "c", "d", "e"}; !reflect.DeepEqual(got, want) || pages != 3 {
		t.Fatalf("pages %d ids %v", pages, got)
	}
	// Exactly limit items left: no further page.
	items, next, err := r.List(agency, Page{Limit: 5})
	if err != nil || len(items) != 5 || next != "" {
		t.Fatalf("limit 5: %d items next %q err %v", len(items), next, err)
	}

	bad := []struct {
		name  string
		page  Page
		field string
	}{
		{"garbage cursor", Page{Cursor: "!!!"}, "cursor"},
		{"base64 but foreign", Page{Cursor: "aGVsbG8"}, "cursor"},
		{"limit too big", Page{Limit: 501}, "limit"},
		{"negative limit", Page{Limit: -1}, "limit"},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := r.List(agency, tt.page)
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.First().Field != tt.field {
				t.Fatalf("err = %v, want field %s", err, tt.field)
			}
		})
	}
}

func TestBySourceAndSourceFilter(t *testing.T) {
	res := newResolver("a.carrier.test", []netip.Addr{pubA}, "b.carrier.test", []netip.Addr{pubB})
	r, src := newTestRegistry(t, res, nil)

	sa := validSpec()
	sa.Host = "a.carrier.test"
	sa.InboundSourceCIDRs = []string{"81.2.69.0/24"}
	mustPut(t, r, agency, "a", sa)

	sb := validSpec()
	sb.Host = "b.carrier.test"
	sb.InboundSourceCIDRs = []string{"81.2.69.160/32"}
	mustPut(t, r, voiceCore, "b", sb)
	mustPut(t, r, agency, "b2", sb)

	tests := []struct {
		ip   string
		want []core.TrunkKey
	}{
		{"45.10.20.30", []core.TrunkKey{{Consumer: agency, ID: "a"}}}, // pinned address of a
		{"45.10.20.31", []core.TrunkKey{{Consumer: agency, ID: "b2"}, {Consumer: voiceCore, ID: "b"}}},
		{"81.2.69.160", []core.TrunkKey{{Consumer: agency, ID: "a"}, {Consumer: agency, ID: "b2"}, {Consumer: voiceCore, ID: "b"}}},
		{"81.2.69.7", []core.TrunkKey{{Consumer: agency, ID: "a"}}},
		{"::ffff:81.2.69.7", []core.TrunkKey{{Consumer: agency, ID: "a"}}},
		{"81.2.70.1", nil},
		{"127.0.0.1", nil},
	}
	for _, tt := range tests {
		got := r.BySource(netip.MustParseAddr(tt.ip))
		if len(got) == 0 && len(tt.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("BySource(%s) = %v, want %v", tt.ip, got, tt.want)
		}
	}
	want := []netip.Prefix{
		netip.MustParsePrefix("45.10.20.30/32"),
		netip.MustParsePrefix("45.10.20.31/32"),
		netip.MustParsePrefix("81.2.69.0/24"),
		netip.MustParsePrefix("81.2.69.160/32"),
	}
	if got := src.last(); !reflect.DeepEqual(got, want) {
		t.Fatalf("source filter = %v, want %v", got, want)
	}
	if src.count() != 3 {
		t.Fatalf("updates = %d, want one per change", src.count())
	}

	// The real filter accepts exactly these sources.
	f := netguard.NewSourceFilter(netguard.Limits{})
	f.Update(src.last())
	for ip, want := range map[string]bool{"81.2.69.7": true, "45.10.20.31": true, "81.2.70.1": false} {
		if got := f.Allowed(netip.MustParseAddr(ip)); got != want {
			t.Errorf("filter.Allowed(%s) = %v", ip, got)
		}
	}
}

func TestDialTarget(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA, pubB})
	r, _ := newTestRegistry(t, res, nil)
	spec := validSpec()
	spec.Port = ptr(5080)
	spec.Transport = "tcp"
	spec.NumberFormat = "national_0"
	spec.CountryCode = ptr("91")
	spec.CallerIDHeader = "p_asserted_identity"
	spec.AllowedPrefixes = []string{"+91", "+4420"}
	spec.Codecs = []string{"pcmu"}
	spec.Auth.Realm = ptr("carrier")
	mustPut(t, r, agency, "main", spec)
	key := core.TrunkKey{Consumer: agency, ID: "main"}

	tg, err := r.DialTarget(key)
	if err != nil {
		t.Fatal(err)
	}
	if got := tg.Destinations(); !reflect.DeepEqual(got, []netip.AddrPort{netip.AddrPortFrom(pubA, 5080), netip.AddrPortFrom(pubB, 5080)}) {
		t.Fatalf("destinations %v", got)
	}
	if tg.Transport != "TCP" || tg.CallerIDHeader != "p_asserted_identity" || tg.Codecs[0] != CodecPCMU || len(tg.Codecs) != 1 {
		t.Fatalf("target %+v", tg)
	}
	if !tg.Auth.Digest() || tg.Auth.Username != "acct_1" || tg.Auth.Password.Reveal() != "pw-for-tests" || tg.Auth.Realm != "carrier" {
		t.Fatalf("auth %+v", tg.Auth)
	}
	if got, ok := sip.DialString("+919812345678", tg.NumberFormat, tg.CountryCode); !ok || got != "09812345678" {
		t.Fatalf("DialString = %s %v", got, ok)
	}
	if got, ok := tg.ParseNumber("09812345678"); !ok || got != "+919812345678" {
		t.Fatalf("ParseNumber = %s %v", got, ok)
	}
	if u := tg.RequestURI("09812345678"); u.String() != "sip:09812345678@sip.carrier.test:5080" {
		t.Fatalf("RequestURI = %s", u.String())
	}
	if l := tg.Limits(); l.Key != key || l.MaxChannels != 10 || l.CPS != 2 {
		t.Fatalf("limits %+v", l)
	}
	for num, want := range map[string]bool{"+919812345678": true, "+442071234567": true, "+441234": false, "+14155550100": false} {
		if got := tg.DestinationAllowed(num); got != want {
			t.Errorf("DestinationAllowed(%s) = %v", num, got)
		}
	}
	if !(Target{}).DestinationAllowed("+14155550100") {
		t.Error("empty allowlist must allow any number")
	}
	// The snapshot is a copy: changing it does not change the registry.
	tg.AllowedPrefixes[0] = "+1"
	tg.Addresses[0] = pubC
	again, _ := r.Target(key)
	if again.AllowedPrefixes[0] != "+91" || again.Addresses[0] != pubA {
		t.Fatal("target shares memory with the registry")
	}
	if _, err := r.DialTarget(core.TrunkKey{Consumer: voiceCore, ID: "main"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other consumer: %v", err)
	}
}

func TestSetRegistration(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	r, _ := newTestRegistry(t, res, nil)
	spec := validSpec()
	spec.Register = &RegisterSpec{Enabled: true}
	view := mustPut(t, r, agency, "main", spec)
	if view.Registration.State != RegistrationRegistering || *view.Register.ContactUser != "acct_1" || view.Register.ExpiresS != 3600 {
		t.Fatalf("registration %+v register %+v", view.Registration, view.Register)
	}
	key := core.TrunkKey{Consumer: agency, ID: "main"}
	tg, _ := r.Target(key)
	exp := time.Date(2026, 12, 8, 11, 14, 0, 0, time.UTC)
	if !r.SetRegistration(key, tg.Generation, Registration{State: RegistrationRegistered, ExpiresAt: exp, LastSIPStatus: 200}) {
		t.Fatal("SetRegistration refused")
	}
	got, _ := r.Get(agency, "main")
	if got.Registration.State != RegistrationRegistered || got.Registration.ExpiresAt.String() != "2026-12-08T11:14:00.000Z" || *got.Registration.LastSIPStatus != 200 {
		t.Fatalf("registration view %+v", got.Registration)
	}
	spec.MaxChannels++                  // a changed trunk; an identical PUT keeps the generation
	mustPut(t, r, agency, "main", spec) // new generation
	if r.SetRegistration(key, tg.Generation, Registration{State: RegistrationFailed}) {
		t.Fatal("stale generation accepted")
	}
}

func TestActiveChannels(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	r, _ := newTestRegistry(t, res, func(c *Config) { c.Channels = channelCount(7) })
	v := mustPut(t, r, agency, "main", validSpec())
	if v.ActiveChannels != 7 {
		t.Fatalf("active_channels = %d", v.ActiveChannels)
	}
	if all := r.All(); len(all) != 1 || all[0].ActiveChannels != 7 {
		t.Fatalf("All = %+v", all)
	}
}

type channelCount int

func (c channelCount) TrunkActive(core.TrunkKey) int { return int(c) }

func TestPutRejectsBadIdentity(t *testing.T) {
	r, _ := newTestRegistry(t, newResolver(), nil)
	if _, _, err := r.Put(context.Background(), "Bad Consumer", "main", validSpec()); err == nil {
		t.Fatal("invalid consumer accepted")
	}
	_, _, err := r.Put(context.Background(), agency, "-bad", validSpec())
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.First().Field != "trunk_id" {
		t.Fatalf("bad id: %v", err)
	}
	if !ValidID("vobiz-mumbai-1") || ValidID(strings.Repeat("a", 65)) {
		t.Fatal("ValidID")
	}
}

func TestOnPutHook(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	type call struct {
		key     core.TrunkKey
		created bool
	}
	var mu sync.Mutex
	var calls []call
	r, _ := newTestRegistry(t, res, func(c *Config) {
		c.OnPut = func(key core.TrunkKey, created bool) {
			mu.Lock()
			calls = append(calls, call{key, created})
			mu.Unlock()
		}
	})
	mustPut(t, r, agency, "main", validSpec())
	changed := validSpec()
	changed.MaxChannels++ // an identical PUT is a no-op without OnPut (TestIdenticalPutIsNoop)
	mustPut(t, r, agency, "main", changed)
	bad := validSpec()
	bad.Host = ""
	if _, _, err := r.Put(context.Background(), agency, "other", bad); err == nil {
		t.Fatal("invalid spec accepted")
	}
	key := core.TrunkKey{Consumer: agency, ID: "main"}
	mu.Lock()
	defer mu.Unlock()
	want := []call{{key, true}, {key, false}}
	if !slices.Equal(calls, want) {
		t.Fatalf("OnPut calls %+v, want %+v", calls, want)
	}
}

// The schema refuses the usernames Validate refuses: a username is written
// into SIP URIs and the digest header, so CR/LF or '@' must not get through
// either check.
func TestUsernameSchemaPattern(t *testing.T) {
	body, err := os.ReadFile("../../api/fixtures/trunk-put-request.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := contract.ValidateComponent("TrunkPutRequest", body); err != nil {
		t.Fatalf("fixture refused: %v", err)
	}
	for _, bad := range []string{"acct\r\nX-Injected: 1", "acct@sip.carrier.test", "acct 1", `acct"`} {
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		doc["auth"].(map[string]any)["username"] = bad
		b, _ := json.Marshal(doc)
		if err := contract.ValidateComponent("TrunkPutRequest", b); err == nil {
			t.Errorf("schema accepted username %q", bad)
		}
	}
}
