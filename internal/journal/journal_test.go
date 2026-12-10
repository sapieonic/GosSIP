package journal

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
)

var t0 = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

func newCallID() string { return "call_" + ulid.Make().String() }

func testEntry(callID string, n int) Entry {
	ref := "lead-1"
	return Entry{
		CallID: callID, Consumer: "agency", Direction: core.DirectionOutbound, TrunkID: "vobiz-1",
		To: "+919812345678", From: "+918000000000", SIPCallID: "sip-" + callID, Codec: "pcma",
		ClientRef:    &ref,
		CallbackURLs: callbacks.CallbackURLs{Hangup: "https://agency.example/cb"},
		NextSequence: 3,
		CreatedAt:    t0, RingingAt: t0.Add(time.Second), AnsweredAt: t0.Add(5 * time.Second),
		SavedAt: t0.Add(time.Duration(n) * time.Millisecond),
		Dialog: dialog.Record{
			CallID: "sip-" + callID, LocalTag: "lt", RemoteTag: "rt",
			LocalURI: "sip:+918000000000@203.0.113.10", RemoteURI: "sip:+919812345678@carrier.example",
			RemoteTarget: "sip:trunk@198.51.100.7:5060", RouteSet: []string{"<sip:198.51.100.7;lr>"},
			CSeq: 1<<20 + 42, Transport: sip.UDP, Dest: netip.MustParseAddrPort("198.51.100.7:5060"),
		},
	}
}

func open(t *testing.T, dir string) *Journal {
	t.Helper()
	j, err := Open(Options{SpoolDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func load(t *testing.T, j *Journal) []Entry {
	t.Helper()
	es, err := j.Load()
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func TestSaveLoad(t *testing.T) {
	dir := t.TempDir()
	j := open(t, dir)
	a, b := testEntry(newCallID(), 2), testEntry(newCallID(), 1)
	b.Direction, b.DID, b.Offer = core.DirectionInbound, "+918000000001", &callbacks.OfferSummary{}
	b.Dialog.Transport, b.Dialog.Redial = sip.TCP, netip.MustParseAddrPort("198.51.100.7:5070")
	j.Save(a)
	j.Save(b)
	j.Close()
	if st := j.Stats(); st.Writes != 2 || st.Errors != 0 || st.MaxWrite <= 0 {
		t.Fatalf("stats %+v", st)
	}

	info, err := os.Stat(filepath.Join(dir, SubDir))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("journal dir %v, %v", info.Mode(), err)
	}
	des, _ := os.ReadDir(filepath.Join(dir, SubDir))
	if len(des) != 2 {
		t.Fatalf("files %v", des)
	}
	for _, de := range des {
		fi, _ := de.Info()
		if fi.Mode().Perm() != 0o600 || strings.HasSuffix(de.Name(), tmpSuffix) {
			t.Errorf("%s mode %v", de.Name(), fi.Mode())
		}
	}

	j2 := open(t, dir) // the next process
	defer j2.Close()
	got := load(t, j2)
	a.Version, b.Version = entryVersion, entryVersion
	if !reflect.DeepEqual(got, []Entry{b, a}) { // oldest SavedAt first
		t.Fatalf("Load =\n%+v\nwant\n%+v", got, []Entry{b, a})
	}
	if err := j2.Remove(a.CallID); err != nil {
		t.Fatal(err)
	}
	if err := j2.Remove(a.CallID); err != nil {
		t.Fatalf("second Remove: %v", err)
	}
	if got := load(t, j2); len(got) != 1 || got[0].CallID != b.CallID {
		t.Fatalf("after Remove: %+v", got)
	}
	if err := j2.Remove("../x"); err == nil {
		t.Fatal("Remove accepted a path")
	}
}

// TestSaveReplaces: a second Save of the same call (atomic rename) replaces the first.
func TestSaveReplaces(t *testing.T) {
	dir := t.TempDir()
	j := open(t, dir)
	e := testEntry(newCallID(), 0)
	j.Save(e)
	e.NextSequence = 7
	j.Save(e)
	j.Close()
	if got := load(t, open(t, dir)); len(got) != 1 || got[0].NextSequence != 7 {
		t.Fatalf("Load = %+v", got)
	}
}

// TestDeleteCancelsQueuedSave: a call that ends before its entry was written never
// touches the disk (the writer is not running yet, so the order is deterministic).
func TestDeleteCancelsQueuedSave(t *testing.T) {
	dir := t.TempDir()
	j := &Journal{dir: filepath.Join(dir, SubDir), log: open(t, dir).log}
	s := &shard{pending: map[string]op{}, wake: make(chan struct{}, 1)}
	j.shards = []*shard{s}
	id := newCallID()
	j.Save(testEntry(id, 0))
	j.Delete(id)
	if len(s.order) != 1 || s.pending[id].entry != nil || j.Stats().Coalesced != 1 {
		t.Fatalf("queue %v %+v stats %+v", s.order, s.pending, j.Stats())
	}
	j.wg.Add(1)
	go j.run(s)
	j.Close()
	if st := j.Stats(); st.Writes != 0 || st.Deletes != 1 {
		t.Fatalf("stats %+v", st)
	}
	if _, err := os.Stat(j.path(id)); !os.IsNotExist(err) {
		t.Fatalf("entry on disk: %v", err)
	}
}

func TestCorruptEntriesIgnored(t *testing.T) {
	dir := t.TempDir()
	j := open(t, dir)
	good := testEntry(newCallID(), 0)
	j.Save(good)
	j.Close()
	jd := filepath.Join(dir, SubDir)
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(jd, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	torn := newCallID()
	write(torn+".json", `{"version":1,"call_id":"`+torn) // torn JSON
	invalid := testEntry(newCallID(), 0)
	invalid.Dialog.Dest = netip.AddrPort{}
	write(invalid.CallID+".json", mustJSON(t, invalid)) // no destination
	other := testEntry(newCallID(), 0)
	other.Version = entryVersion
	renamed := newCallID()
	write(renamed+".json", mustJSON(t, other)) // call id differs from the name
	write("."+newCallID()+".123.tmp", "{")     // half-written
	write("README", "not an entry")
	if err := os.Mkdir(filepath.Join(jd, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}

	j2 := open(t, dir)
	defer j2.Close()
	got := load(t, j2)
	if len(got) != 1 || got[0].CallID != good.CallID {
		t.Fatalf("Load = %+v", got)
	}
	var names []string
	des, _ := os.ReadDir(jd)
	for _, de := range des {
		names = append(names, de.Name())
	}
	sort.Strings(names)
	want := []string{good.CallID + ".json", invalid.CallID + ".json.corrupt", renamed + ".json.corrupt", torn + ".json.corrupt", "README", "sub"}
	sort.Strings(want)
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("files %v, want %v", names, want)
	}
	if again := load(t, j2); len(again) != 1 {
		t.Fatalf("second Load = %+v", again)
	}
}

func mustJSON(t *testing.T, e Entry) string {
	t.Helper()
	e.Version = entryVersion
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestConcurrentCalls: many calls save and end at once; what is left on disk is exactly
// the calls still live, every file whole.
func TestConcurrentCalls(t *testing.T) {
	dir := t.TempDir()
	j := open(t, dir)
	const n = 200
	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		ids[i] = newCallID()
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := testEntry(ids[i], i)
			j.Save(e)
			e.NextSequence = 4 // a later Save of the same call
			j.Save(e)
			if i%2 == 0 {
				j.Delete(ids[i])
			}
		}()
	}
	wg.Wait()
	j.Close()
	if st := j.Stats(); st.Errors != 0 {
		t.Fatalf("stats %+v", st)
	}
	got := load(t, open(t, dir))
	if len(got) != n/2 {
		t.Fatalf("%d entries left, want %d", len(got), n/2)
	}
	for _, e := range got {
		idx := -1
		for i, id := range ids {
			if id == e.CallID {
				idx = i
			}
		}
		if idx%2 != 1 || e.NextSequence != 4 {
			t.Errorf("entry %s (call %d) next_sequence %d", e.CallID, idx, e.NextSequence)
		}
	}
}

// TestDeleteDurableBeforeReturn simulates a crash right after Delete returns (the call's
// hangup is emitted next): the next start must not find the entry, or it would BYE the
// call and send its final callback a second time. The writer is held back, as when it is
// busy with other calls' fsyncs.
func TestDeleteDurableBeforeReturn(t *testing.T) {
	dir := t.TempDir()
	j := &Journal{dir: filepath.Join(dir, SubDir), log: open(t, dir).log, deleteWait: time.Minute}
	s := &shard{pending: map[string]op{}, wake: make(chan struct{}, 1)}
	j.shards = []*shard{s}
	id := newCallID()
	e := testEntry(id, 0)
	e.Version = entryVersion
	j.apply(id, op{entry: &e}) // written, as the writer leaves it
	crashNow := func() []Entry {
		t.Helper()
		next := open(t, dir) // a new process on the same spool; this one is gone
		defer next.Close()
		return load(t, next)
	}
	returned := make(chan struct{})
	go func() { j.Delete(id); close(returned) }()
	select {
	case <-returned:
		if got := crashNow(); len(got) != 0 {
			t.Fatalf("Delete returned with the entry still on disk: a crash now recovers %s again", got[0].CallID)
		}
	case <-time.After(100 * time.Millisecond):
	}
	j.wg.Add(1)
	go j.run(s)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Delete did not return once its writer ran")
	}
	if got := crashNow(); len(got) != 0 {
		t.Fatalf("entry left after Delete returned: %+v", got)
	}
	j.Close()
	if st := j.Stats(); st.Deletes != 1 || st.DeleteTimeouts != 0 {
		t.Fatalf("stats %+v", st)
	}
}

// TestDeleteWaitBounded: a writer that never gets to the removal (a stuck disk) holds
// Delete for DeleteWait only.
func TestDeleteWaitBounded(t *testing.T) {
	dir := t.TempDir()
	j := &Journal{dir: filepath.Join(dir, SubDir), log: open(t, dir).log, deleteWait: 50 * time.Millisecond}
	s := &shard{pending: map[string]op{}, wake: make(chan struct{}, 1)}
	j.shards = []*shard{s}
	start := time.Now()
	j.Delete(newCallID())
	if d := time.Since(start); d < 50*time.Millisecond || d > 5*time.Second {
		t.Fatalf("Delete returned after %v", d)
	}
	if st := j.Stats(); st.DeleteTimeouts != 1 {
		t.Fatalf("stats %+v", st)
	}
	j.wg.Add(1)
	go j.run(s)
	j.Close()
}

func TestInvalidAndClosed(t *testing.T) {
	dir := t.TempDir()
	j := open(t, dir)
	bad := testEntry("call_x", 0)
	j.Save(bad)
	noRecord := testEntry(newCallID(), 0)
	noRecord.Dialog = dialog.Record{}
	j.Save(noRecord)
	live := testEntry(newCallID(), 0)
	j.Save(live)
	j.Close()
	if st := j.Stats(); st.Errors != 2 || st.Writes != 1 {
		t.Fatalf("stats %+v", st)
	}
	late := testEntry(newCallID(), 0)
	j.Save(late)          // dropped
	j.Delete(live.CallID) // done at once
	if _, err := os.Stat(j.path(late.CallID)); !os.IsNotExist(err) {
		t.Fatalf("Save after Close wrote: %v", err)
	}
	if _, err := os.Stat(j.path(live.CallID)); !os.IsNotExist(err) {
		t.Fatalf("Delete after Close left the entry: %v", err)
	}
	if _, err := Open(Options{}); err == nil {
		t.Fatal("Open without a directory")
	}
}

// BenchmarkSave measures one journal write (marshal, write, fsync, rename, directory
// fsync) as the writer does it; Stats().MaxWrite is the tail.
func BenchmarkSave(b *testing.B) {
	dir := b.TempDir()
	j, err := Open(Options{SpoolDir: dir, Workers: 1})
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := range b.N {
		j.apply(fmt.Sprint(i), op{entry: ptr(testEntry(newCallID(), i))})
	}
	b.StopTimer()
	j.Close()
	st := j.Stats()
	if st.Writes > 0 {
		b.ReportMetric(float64(st.WriteTime.Microseconds())/float64(st.Writes), "µs/write")
		b.ReportMetric(float64(st.MaxWrite.Microseconds()), "µs-max")
	}
}

func ptr[T any](v T) *T { return &v }
