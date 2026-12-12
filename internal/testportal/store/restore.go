package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/checks"
)

// RestoreWindow is how far back check runs are read at start-up (§4.10).
const RestoreWindow = 7 * 24 * time.Hour

// maxLineBytes bounds one line read back; longer lines are skipped.
const maxLineBytes = 1 << 20

// CheckRunRecord is the data of a check_run record: a run (written on every change, the
// last record of an id wins) or the export meta.
type CheckRunRecord struct {
	Run  *checks.Run  `json:"run,omitempty"`
	Meta *checks.Meta `json:"meta,omitempty"`
}

// ReadCheckRuns reads the check_run records of the last 7 days from dir's sink files and
// returns the runs (in order of first appearance, each in its latest version) and the
// latest meta (nil when none). A missing directory or file is not an error.
func ReadCheckRuns(dir string, now time.Time) ([]checks.Run, *checks.Meta, error) {
	if dir == "" {
		return nil, nil, nil
	}
	since := now.Add(-RestoreWindow)
	var (
		runs  []checks.Run
		index = map[string]int{}
		meta  *checks.Meta
	)
	// Every day that may hold a record inside the window, oldest first.
	for d := since.UTC().Truncate(24 * time.Hour); !d.After(now.UTC()); d = d.Add(24 * time.Hour) {
		err := readFile(filepath.Join(dir, FileName(d)), func(rec SinkRecord) {
			if rec.Kind != KindCheckRun || rec.At.Before(since) || rec.At.After(now) {
				return
			}
			var cr CheckRunRecord
			if json.Unmarshal(rec.Data, &cr) != nil {
				return
			}
			if cr.Meta != nil {
				meta = cr.Meta
			}
			if cr.Run == nil || cr.Run.ID == "" {
				return
			}
			if i, ok := index[cr.Run.ID]; ok {
				runs[i] = *cr.Run
				return
			}
			if len(runs) >= checks.MaxRuns {
				return
			}
			index[cr.Run.ID] = len(runs)
			runs = append(runs, *cr.Run)
		})
		if err != nil {
			return runs, meta, err
		}
	}
	return runs, meta, nil
}

// RestoreInto reads the check runs of the last 7 days into b (and its meta, if one was
// saved). It returns how many runs it added.
func RestoreInto(dir string, now time.Time, b *checks.Book) (int, error) {
	runs, meta, err := ReadCheckRuns(dir, now)
	n := 0
	for _, r := range runs {
		if b.Add(r) == nil {
			n++
		}
	}
	if meta != nil {
		b.SetMeta(*meta)
	}
	return n, err
}

func readFile(name string, fn func(SinkRecord)) error {
	f, err := os.Open(name) //nolint:gosec // dir + a fixed name pattern
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := readLine(r)
		if len(line) > 0 {
			var rec SinkRecord
			if json.Unmarshal(line, &rec) == nil {
				fn(rec)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// readLine returns the next line without its newline, or nil for a line longer than
// maxLineBytes (skipped whole).
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	tooLong := false
	for {
		chunk, isPrefix, err := r.ReadLine()
		if !tooLong {
			if len(line)+len(chunk) > maxLineBytes {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if err != nil || !isPrefix {
			if tooLong {
				return nil, err
			}
			return line, err
		}
	}
}
