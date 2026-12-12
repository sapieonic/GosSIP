package model

import (
	"testing"
	"time"
)

func TestFakeStoreRecord(t *testing.T) {
	s := NewFakeStore()
	s.Record("audit", "a")
	s.Record("check_run", 1)
	if r := s.Records(); len(r) != 2 || r[0] != (FakeRecord{"audit", "a"}) || r[1] != (FakeRecord{"check_run", 1}) {
		t.Fatalf("records = %+v", r)
	}
}

func TestFakeStore(t *testing.T) {
	s := NewFakeStore()
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	s.UpdateCall("c1", func(c *CallView) { c.CreatedAt = t0; c.WS.Counts = map[string]int{"in:media": 1} })
	s.UpdateCall("c2", func(c *CallView) { c.CreatedAt = t0.Add(time.Second) })
	e1 := s.AppendEvent(Event{CallID: "c1", Name: "ringing", Trusted: true})
	e2 := s.AppendEvent(Event{CallID: "c1", Name: "answer", Trusted: true})
	if e1.Seq != 1 || e2.Seq != 2 {
		t.Fatalf("seq = %d, %d", e1.Seq, e2.Seq)
	}
	u := s.AppendUnverified(Event{CallID: "c1", Name: "hangup", Trusted: true})
	if u.Trusted || u.Seq != 3 {
		t.Fatalf("unverified = %+v", u)
	}
	c, evs, ok := s.Call("c1")
	if !ok || len(evs) != 2 || c.ID != "c1" {
		t.Fatalf("Call = %+v %v %v", c, evs, ok)
	}
	c.WS.Counts["in:media"] = 99 // must not reach the store
	c, _, _ = s.Call("c1")
	if c.WS.Counts["in:media"] != 1 {
		t.Fatal("CallView shares its Counts map with the store")
	}
	s.UpdateCall("c1", func(c *CallView) { c.Final = &Final{Status: "completed"} })
	if got := s.Calls(true, 0); len(got) != 1 || got[0].ID != "c2" {
		t.Fatalf("live calls = %+v", got)
	}
	if got := s.Calls(false, 1); len(got) != 1 || got[0].ID != "c2" {
		t.Fatalf("newest call = %+v", got)
	}
	if got := s.Unverified("c2"); len(got) != 0 {
		t.Fatalf("unverified c2 = %+v", got)
	}
	if err := s.PutDesiredTrunk(DesiredTrunk{ID: "b"}); err != nil {
		t.Fatal(err)
	}
	_ = s.PutDesiredTrunk(DesiredTrunk{ID: "a"})
	if ts := s.DesiredTrunks(); len(ts) != 2 || ts[0].ID != "a" {
		t.Fatalf("trunks = %+v", ts)
	}
	s.DeleteDesiredTrunk("a")
	if err := s.PutDesiredDID(DesiredDID{}); err == nil {
		t.Fatal("empty DID number accepted")
	}
	s.SetDIDPolicy("+91", DIDPolicy{Action: PolicyReject, RejectStatus: 486})
	if p, ok := s.DIDPolicy("+91"); !ok || p.RejectStatus != 486 {
		t.Fatalf("policy = %+v %v", p, ok)
	}
}
