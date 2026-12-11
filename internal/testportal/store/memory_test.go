package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// fakeClock is a settable clock.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func newMem(t *testing.T, o Options) *Memory {
	t.Helper()
	if o.Clock == nil {
		o.Clock = func() time.Time { return t0 }
	}
	m, err := NewMemory(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func end(c *model.CallView) { c.Final = &model.Final{Status: "completed"} }

func TestEvictsOldestEndedCallKeepsLive(t *testing.T) {
	m := newMem(t, Options{MaxCalls: 3})
	m.UpdateCall("live-old", func(c *model.CallView) { c.CreatedAt = t0 })
	m.UpdateCall("ended-1", func(c *model.CallView) { c.CreatedAt = t0.Add(1 * time.Second); end(c) })
	m.UpdateCall("ended-2", func(c *model.CallView) { c.CreatedAt = t0.Add(2 * time.Second); end(c) })
	m.UpdateCall("new", func(c *model.CallView) { c.CreatedAt = t0.Add(3 * time.Second) })

	var ids []string
	for _, c := range m.Calls(false, 0) {
		ids = append(ids, c.ID)
	}
	if got, want := strings.Join(ids, ","), "new,ended-2,live-old"; got != want {
		t.Fatalf("calls = %s, want %s", got, want)
	}
	if _, _, ok := m.Call("ended-1"); ok {
		t.Fatal("oldest ended call not evicted")
	}
	if live := m.Calls(true, 0); len(live) != 2 {
		t.Fatalf("live = %d", len(live))
	}
	if got := m.Calls(false, 1); len(got) != 1 || got[0].ID != "new" {
		t.Fatalf("limit 1 = %+v", got)
	}
}

func TestOnlyLiveCallsStillBounded(t *testing.T) {
	m := newMem(t, Options{MaxCalls: 2})
	for i := range 5 {
		m.UpdateCall(fmt.Sprintf("c%d", i), func(*model.CallView) {})
	}
	if st := m.Stats(); st.Calls != 2 {
		t.Fatalf("calls = %d, want 2", st.Calls)
	}
}

func TestEventsPerCallDropOldestNonFinal(t *testing.T) {
	m := newMem(t, Options{MaxEventsPerCall: 3})
	m.AppendEvent(model.Event{CallID: "c", Kind: model.EventCallback, Name: "hangup", Raw: json.RawMessage(`{}`)})
	for i := range 4 {
		m.AppendEvent(model.Event{CallID: "c", Kind: model.EventWS, Name: fmt.Sprintf("e%d", i), Raw: json.RawMessage(`{}`)})
	}
	c, evs, ok := m.Call("c")
	if !ok {
		t.Fatal("call not created by its events")
	}
	var names []string
	for _, e := range evs {
		names = append(names, e.Name)
	}
	if got, want := strings.Join(names, ","), "hangup,e2,e3"; got != want {
		t.Fatalf("events = %s, want %s", got, want)
	}
	if c.DroppedEvents != 2 {
		t.Fatalf("DroppedEvents = %d", c.DroppedEvents)
	}
	if evs[0].Seq != 1 || evs[2].Seq != 5 {
		t.Fatalf("seqs = %d..%d", evs[0].Seq, evs[2].Seq)
	}
	if e, ok := m.Event("c", 5); !ok || e.Name != "e3" {
		t.Fatalf("Event(5) = %+v %v", e, ok)
	}
	if _, ok := m.Event("c", 2); ok {
		t.Fatal("dropped event still found")
	}
}

func TestTotalRawBytesEvictsEndedCall(t *testing.T) {
	raw := json.RawMessage(`"` + strings.Repeat("x", 998) + `"`) // 1000 bytes
	m := newMem(t, Options{MaxTotalRawBytes: 3500})
	m.UpdateCall("ended", end)
	m.AppendEvent(model.Event{CallID: "ended", Raw: raw})
	m.AppendEvent(model.Event{CallID: "ended", Raw: raw})
	m.AppendEvent(model.Event{CallID: "live", Raw: raw})
	if _, _, ok := m.Call("ended"); !ok {
		t.Fatal("evicted too early")
	}
	m.AppendEvent(model.Event{CallID: "live", Raw: raw}) // 4000 > 3500
	if _, _, ok := m.Call("ended"); ok {
		t.Fatal("ended call not evicted whole")
	}
	if st := m.Stats(); st.RawBytes != 2000 {
		t.Fatalf("raw bytes = %d", st.RawBytes)
	}
	// With only the live call left, its oldest events go.
	m.AppendEvent(model.Event{CallID: "live", Raw: raw})
	m.AppendEvent(model.Event{CallID: "live", Raw: raw})
	c, evs, _ := m.Call("live")
	if len(evs) != 3 || c.DroppedEvents != 1 {
		t.Fatalf("live events = %d dropped = %d", len(evs), c.DroppedEvents)
	}
	if st := m.Stats(); st.RawBytes > 3500 {
		t.Fatalf("raw bytes = %d over the bound", st.RawBytes)
	}
}

func TestRawTruncated(t *testing.T) {
	m := newMem(t, Options{})
	big := json.RawMessage(`"` + strings.Repeat("\x01", MaxRawBytes) + `"`) // escapes grow 6×
	e := m.AppendEvent(model.Event{CallID: "c", Raw: big})
	if len(e.Raw) > MaxRawBytes || !json.Valid(e.Raw) {
		t.Fatalf("raw %d bytes, valid %v", len(e.Raw), json.Valid(e.Raw))
	}
	var tr struct {
		Truncated bool
		Bytes     int
	}
	if err := json.Unmarshal(e.Raw, &tr); err != nil || !tr.Truncated || tr.Bytes != len(big) {
		t.Fatalf("marker = %+v %v", tr, err)
	}
}

func TestUnverifiedRing(t *testing.T) {
	m := newMem(t, Options{MaxUnverified: 3})
	for i := range 5 {
		m.AppendUnverified(model.Event{CallID: fmt.Sprintf("c%d", i%2), Trusted: true, Name: fmt.Sprint(i)})
	}
	all := m.Unverified("")
	if len(all) != 3 || all[0].Name != "2" || all[2].Name != "4" {
		t.Fatalf("ring = %+v", all)
	}
	for _, e := range all {
		if e.Trusted {
			t.Fatal("unverified event marked trusted")
		}
	}
	if got := m.Unverified("c0"); len(got) != 2 {
		t.Fatalf("c0 = %d", len(got))
	}
	if _, _, ok := m.Call("c0"); ok {
		t.Fatal("an unverified delivery created a call")
	}
}

func TestRedactsPasswordAndStreamURL(t *testing.T) {
	m := newMem(t, Options{DataDir: t.TempDir()})
	raw := json.RawMessage(`{"request":{"stream_url":"wss://p.test/gossip/media/abc?token=s3cret","auth":{"password":"hunter2-secret"}}}`)
	e := m.AppendEvent(model.Event{CallID: "c", Raw: raw})
	u := m.AppendUnverified(model.Event{CallID: "c", Raw: raw})
	_, evs, _ := m.Call("c")
	for _, got := range [][]byte{e.Raw, u.Raw, evs[0].Raw, m.Unverified("c")[0].Raw} {
		if bytes.Contains(got, []byte("s3cret")) || bytes.Contains(got, []byte("hunter2")) {
			t.Fatalf("secret kept: %s", got)
		}
		if !bytes.Contains(got, []byte(model.Redacted)) {
			t.Fatalf("password not redacted: %s", got)
		}
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	b := readAll(t, m.sink.dir)
	if bytes.Contains(b, []byte("s3cret")) || bytes.Contains(b, []byte("hunter2")) {
		t.Fatalf("secret in JSONL: %s", b)
	}
}

func TestDesiredBounds(t *testing.T) {
	m := newMem(t, Options{})
	for i := range MaxDesiredTrunks {
		if err := m.PutDesiredTrunk(model.DesiredTrunk{ID: fmt.Sprintf("t%02d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.PutDesiredTrunk(model.DesiredTrunk{ID: "extra"}); !errors.Is(err, ErrTooManyTrunks) {
		t.Fatalf("51st trunk err = %v", err)
	}
	if err := m.PutDesiredTrunk(model.DesiredTrunk{ID: "t00", Body: api.TrunkPutRequest{Host: "replaced.example"}}); err != nil {
		t.Fatalf("replace at the bound: %v", err)
	}
	m.DeleteDesiredTrunk("t01")
	if got := m.DesiredTrunks(); len(got) != MaxDesiredTrunks-1 || got[0].ID != "t00" || got[0].Body.Host != "replaced.example" {
		t.Fatalf("trunks = %d, first %+v", len(got), got[0])
	}
	if err := m.PutDesiredTrunk(model.DesiredTrunk{}); !errors.Is(err, ErrEmptyID) {
		t.Fatalf("empty id err = %v", err)
	}
	for i := range MaxDesiredDIDs {
		if err := m.PutDesiredDID(model.DesiredDID{Number: fmt.Sprintf("+91%08d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.PutDesiredDID(model.DesiredDID{Number: "+1"}); !errors.Is(err, ErrTooManyDIDs) {
		t.Fatalf("501st DID err = %v", err)
	}
	m.DeleteDesiredDID("+9100000000")
	if len(m.DesiredDIDs()) != MaxDesiredDIDs-1 {
		t.Fatal("DID not deleted")
	}
	m.SetDIDPolicy("+9100000000", model.DIDPolicy{Action: model.PolicyReject, RejectStatus: 486})
	if p, ok := m.DIDPolicy("+9100000000"); !ok || p.RejectStatus != 486 {
		t.Fatalf("policy = %+v %v", p, ok)
	}
}

func TestDesiredTrunkCopied(t *testing.T) {
	m := newMem(t, Options{})
	pw := "pw-0123456789"
	body := api.TrunkPutRequest{Host: "sip.example.com", Auth: api.TrunkAuthInput{Password: &pw}}
	if err := m.PutDesiredTrunk(model.DesiredTrunk{ID: "t1", Body: body}); err != nil {
		t.Fatal(err)
	}
	pw = "changed"
	got := m.DesiredTrunks()[0]
	if got.Body.Auth.Password == nil || *got.Body.Auth.Password != "pw-0123456789" {
		t.Fatalf("stored body shares memory with the caller: %+v", got.Body.Auth)
	}
}

func TestConcurrentUse(t *testing.T) {
	m := newMem(t, Options{DataDir: t.TempDir(), MaxCalls: 10, MaxEventsPerCall: 5})
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 200 {
				id := fmt.Sprintf("c%d", (g+i)%15)
				m.AppendEvent(model.Event{CallID: id, Raw: json.RawMessage(`{}`)})
				m.UpdateCall(id, func(c *model.CallView) {
					if i%3 == 0 {
						end(c)
					}
				})
				m.Calls(true, 0)
				m.Call(id)
				m.AppendUnverified(model.Event{CallID: id})
			}
		})
	}
	wg.Wait()
	if st := m.Stats(); st.Calls > 10 {
		t.Fatalf("calls = %d", st.Calls)
	}
}
