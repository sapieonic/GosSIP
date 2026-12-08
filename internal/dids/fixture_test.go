package dids

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/sapieonic/gossip/internal/contract"
)

// TestFixtureRoundTrip pushes api/fixtures/did-put-request.json and checks
// the stored DID encodes exactly as api/fixtures/did-put-response.json and
// validates against the Did and DidList schemas.
func TestFixtureRoundTrip(t *testing.T) {
	body, err := os.ReadFile("../../api/fixtures/did-put-request.json")
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var spec Spec
	if err := dec.Decode(&spec); err != nil {
		t.Fatal(err)
	}
	tbl, _, _ := newTestTable(t)
	d, created, err := tbl.Put(voiceCore, "+918047112233", spec)
	if err != nil || !created {
		t.Fatalf("Put: %v %v", err, created)
	}
	got, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := contract.ValidateComponent("Did", got); err != nil {
		t.Fatalf("Did schema: %v", err)
	}
	want, err := os.ReadFile("../../api/fixtures/did-put-response.json")
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, got, want)

	// A DID without optional fields encodes them as null.
	bare, _, err := tbl.Put(voiceCore, "+918047112234", Spec{TrunkID: "main"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(bare)
	if err := contract.ValidateComponent("Did", b); err != nil {
		t.Fatalf("bare Did schema: %v", err)
	}
	if !bytes.Contains(b, []byte(`"offer_url":null`)) || !bytes.Contains(b, []byte(`"fallback_clip_id":null`)) {
		t.Fatalf("bare DID %s", b)
	}

	items, next, err := tbl.List(voiceCore, Page{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	page, _ := json.Marshal(NewList(items, next))
	if err := contract.ValidateComponent("DidList", page); err != nil {
		t.Fatalf("DidList schema: %v", err)
	}
	empty, _ := json.Marshal(NewList(nil, ""))
	if err := contract.ValidateComponent("DidList", empty); err != nil || string(empty) != `{"items":[],"next_cursor":null}` {
		t.Fatalf("empty DidList %s: %v", empty, err)
	}

	// The fixture's cursor is ours: it decodes to the number it follows.
	listFixture, err := os.ReadFile("../../api/fixtures/did-list-response.json")
	if err != nil {
		t.Fatal(err)
	}
	var lf struct {
		NextCursor string `json:"next_cursor"`
	}
	if err := json.Unmarshal(listFixture, &lf); err != nil {
		t.Fatal(err)
	}
	if after, err := decodeCursor(lf.NextCursor); err != nil || after != "+918047112233" {
		t.Fatalf("fixture cursor decodes to %q, %v", after, err)
	}
	if encodeCursor("+918047112233") != lf.NextCursor {
		t.Fatalf("cursor %q, fixture %q", encodeCursor("+918047112233"), lf.NextCursor)
	}
}

func assertJSONEqual(t *testing.T, got, want []byte) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatal(err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if !bytes.Equal(gb, wb) {
		t.Fatalf("JSON differs\n got: %s\nwant: %s", gb, wb)
	}
}
