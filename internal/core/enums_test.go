package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// commonEnums reads the enum lists from api/schemas/common.json.
func commonEnums(t *testing.T) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "api", "schemas", "common.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Defs map[string]struct {
			Enum []string `json:"enum"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for k, v := range doc.Defs {
		out[k] = v.Enum
	}
	return out
}

func strs[T ~string](in []T) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = string(v)
	}
	return out
}

func TestEnumsMatchContract(t *testing.T) {
	enums := commonEnums(t)
	tests := []struct {
		def  string
		have []string
	}{
		{"CallStatus", strs(Statuses())},
		{"CallReason", strs(Reasons())},
		{"EndedBy", strs(EndedBys())},
		{"Direction", strs(Directions())},
		{"CallState", strs(CallStates())},
		{"ErrorCode", strs(ErrorCodes())},
	}
	for _, tt := range tests {
		want := enums[tt.def]
		if len(want) == 0 {
			t.Errorf("%s: no enum in common.json", tt.def)
			continue
		}
		if !slices.Equal(tt.have, want) {
			t.Errorf("%s: Go %v, contract %v", tt.def, tt.have, want)
		}
	}
}

func TestEnumValid(t *testing.T) {
	for _, s := range Statuses() {
		if !s.Valid() {
			t.Errorf("%s invalid", s)
		}
	}
	for _, r := range append(Reasons(), ReasonNone) {
		if !r.Valid() {
			t.Errorf("%q invalid", r)
		}
	}
	for _, e := range EndedBys() {
		if !e.Valid() {
			t.Errorf("%s invalid", e)
		}
	}
	for _, d := range Directions() {
		if !d.Valid() {
			t.Errorf("%s invalid", d)
		}
	}
	for _, s := range CallStates() {
		if !s.Valid() {
			t.Errorf("%s invalid", s)
		}
	}
	for _, c := range ErrorCodes() {
		if !c.Valid() || c.HTTPStatus() == 0 {
			t.Errorf("%s invalid", c)
		}
	}
	if Status("x").Valid() || Reason("x").Valid() || EndedBy("x").Valid() || Direction("x").Valid() ||
		CallState("x").Valid() || ErrorCode("x").Valid() {
		t.Error("unknown value reported valid")
	}
	if ErrorCode("x").HTTPStatus() != 500 {
		t.Error("unknown code should map to 500")
	}
}

func TestConsumerIDValid(t *testing.T) {
	tests := map[string]bool{
		"agency": true, "voice-core": true, "a1": true, "ab-": true,
		"": false, "a": false, "1ab": false, "Agency": false, "voice_core": false,
		"abcdefghijklmnopqrstuvwxyzabcdef": true, "abcdefghijklmnopqrstuvwxyzabcdefg": false,
	}
	for id, want := range tests {
		if got := ConsumerID(id).Valid(); got != want {
			t.Errorf("%q: Valid = %v, want %v", id, got, want)
		}
	}
	if (TrunkKey{Consumer: "agency", ID: "t1"}).String() != "agency/t1" {
		t.Error("TrunkKey.String")
	}
}
