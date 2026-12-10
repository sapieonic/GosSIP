package checks

import (
	"errors"
	"sync"
)

// MaxRuns bounds the runs kept (§4.10: refuse more, export first).
const MaxRuns = 500

// Errors of Book.
var (
	ErrBookFull   = errors.New("checks: too many runs; export and restart the portal")
	ErrRunID      = errors.New("checks: run id is empty or already used")
	ErrUnknownRun = errors.New("checks: unknown run")
)

// Book holds the check runs and the export meta. Safe for concurrent use. The zero value is
// ready to use.
type Book struct {
	mu   sync.Mutex
	runs []Run
	meta Meta
}

// Add appends a run. The caller sets its ID (unique).
func (b *Book) Add(r Run) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.runs) >= MaxRuns {
		return ErrBookFull
	}
	if r.ID == "" || b.indexLocked(r.ID) >= 0 {
		return ErrRunID
	}
	b.runs = append(b.runs, r)
	return nil
}

// Update applies f to the run with id. f must not keep the pointer.
func (b *Book) Update(id string, f func(*Run)) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := b.indexLocked(id)
	if i < 0 {
		return ErrUnknownRun
	}
	f(&b.runs[i])
	b.runs[i].ID = id
	return nil
}

// Run returns the run with id.
func (b *Book) Run(id string) (Run, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := b.indexLocked(id)
	if i < 0 {
		return Run{}, false
	}
	return b.runs[i], true
}

// Runs returns every run in the order added.
func (b *Book) Runs() []Run {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Run(nil), b.runs...)
}

// Meta returns the export meta.
func (b *Book) Meta() Meta {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.meta
}

// SetMeta replaces the export meta.
func (b *Book) SetMeta(m Meta) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.meta = m
}

func (b *Book) indexLocked(id string) int {
	for i := range b.runs {
		if b.runs[i].ID == id {
			return i
		}
	}
	return -1
}
