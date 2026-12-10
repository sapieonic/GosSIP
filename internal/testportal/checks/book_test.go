package checks

import (
	"errors"
	"fmt"
	"testing"
)

func TestBook(t *testing.T) {
	var b Book
	if err := b.Add(Run{ID: "r1", CheckID: "busy"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Add(Run{ID: "r1"}); !errors.Is(err, ErrRunID) {
		t.Fatalf("duplicate id err = %v", err)
	}
	if err := b.Update("r1", func(r *Run) { r.Verdict = VerdictPass; r.ID = "changed" }); err != nil {
		t.Fatal(err)
	}
	if r, ok := b.Run("r1"); !ok || r.Verdict != VerdictPass {
		t.Fatalf("Run = %+v %v", r, ok)
	}
	if err := b.Update("nope", func(*Run) {}); !errors.Is(err, ErrUnknownRun) {
		t.Fatalf("unknown run err = %v", err)
	}
	for i := len(b.Runs()); i < MaxRuns; i++ {
		_ = b.Add(Run{ID: fmt.Sprintf("r%d", i+100)})
	}
	if err := b.Add(Run{ID: "last"}); !errors.Is(err, ErrBookFull) {
		t.Fatalf("full book err = %v", err)
	}
	b.SetMeta(Meta{Trunk: "t1"})
	if b.Meta().Trunk != "t1" {
		t.Fatal("meta not kept")
	}
}
