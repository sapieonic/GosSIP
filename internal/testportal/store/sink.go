package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Record kinds of the JSONL sink (§4.10).
const (
	KindEvent    = "event"
	KindAudit    = "audit"
	KindCheckRun = "check_run"
)

// Sink defaults (§4.10).
const (
	SinkQueueLen     = 1024
	MaxSinkFileBytes = 256 << 20
	sinkDirMode      = 0o700
	sinkFileMode     = 0o600
)

// SinkRecord is one line of a sink file.
type SinkRecord struct {
	Kind string          `json:"kind"`
	At   time.Time       `json:"at"`
	Data json.RawMessage `json:"data"`
}

// SinkOptions configure OpenSink.
type SinkOptions struct {
	Dir          string
	Clock        func() time.Time // time.Now when nil
	Log          *slog.Logger     // discarded when nil
	Queue        int              // SinkQueueLen when 0
	MaxFileBytes int64            // MaxSinkFileBytes when 0
}

// Sink appends records to one JSONL file per UTC day, testportal-YYYYMMDD.jsonl, from one
// goroutine. Write never blocks: when the queue is full, or the day's file has reached its
// size limit, the record is dropped and counted.
type Sink struct {
	dir     string
	clock   func() time.Time
	log     *slog.Logger
	maxFile int64

	mu     sync.RWMutex // guards closed and sending on ch
	closed bool
	ch     chan []byte
	done   chan struct{}

	dropped atomic.Uint64
	gate    chan struct{} // tests: the writer waits for it before its first record

	// writer goroutine state
	f        *os.File
	fileName string
	size     int64
	warned   bool
}

// FileName returns the sink file name of the UTC day of t.
func FileName(t time.Time) string { return "testportal-" + t.UTC().Format("20060102") + ".jsonl" }

// OpenSink creates dir (0700) if needed and starts the writer goroutine.
func OpenSink(o SinkOptions) (*Sink, error) { return openSink(o, nil) }

func openSink(o SinkOptions, gate chan struct{}) (*Sink, error) {
	if o.Dir == "" {
		return nil, errors.New("store: sink: empty directory")
	}
	if err := os.MkdirAll(o.Dir, sinkDirMode); err != nil {
		return nil, fmt.Errorf("store: sink: %w", err)
	}
	if err := os.Chmod(o.Dir, sinkDirMode); err != nil {
		return nil, fmt.Errorf("store: sink: %w", err)
	}
	s := &Sink{
		dir:     o.Dir,
		clock:   o.Clock,
		log:     o.Log,
		maxFile: o.MaxFileBytes,
		ch:      make(chan []byte, or(o.Queue, SinkQueueLen)),
		done:    make(chan struct{}),
		gate:    gate,
	}
	if s.clock == nil {
		s.clock = time.Now
	}
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.maxFile <= 0 {
		s.maxFile = MaxSinkFileBytes
	}
	go s.run()
	return s, nil
}

// Write queues one record. It never blocks; a full queue drops the record (counted).
func (s *Sink) Write(kind string, data any) {
	d, err := json.Marshal(data)
	if err != nil {
		s.dropped.Add(1)
		return
	}
	line, err := json.Marshal(SinkRecord{Kind: kind, At: s.clock().UTC(), Data: d})
	if err != nil {
		s.dropped.Add(1)
		return
	}
	line = append(line, '\n')
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		s.dropped.Add(1)
		return
	}
	select {
	case s.ch <- line:
	default:
		s.dropped.Add(1)
	}
}

// Dropped returns how many records were dropped (queue full, file full, write error, closed).
func (s *Sink) Dropped() uint64 { return s.dropped.Load() }

// Close writes what is queued, closes the file and stops the goroutine.
func (s *Sink) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
	s.mu.Unlock()
	<-s.done
	return nil
}

func (s *Sink) run() {
	defer close(s.done)
	if s.gate != nil {
		<-s.gate
	}
	for line := range s.ch {
		s.writeLine(line)
	}
	if s.f != nil {
		if err := s.f.Close(); err != nil {
			s.log.Warn("store: sink close failed", "err", err)
		}
		s.f = nil
	}
}

// writeLine appends one line to the file of the record's day.
func (s *Sink) writeLine(line []byte) {
	var rec struct {
		At time.Time `json:"at"`
	}
	_ = json.Unmarshal(line, &rec) // our own encoding; At is always set
	name := FileName(rec.At)
	if name != s.fileName {
		if err := s.open(name); err != nil {
			s.log.Warn("store: sink open failed", "file", name, "err", err)
			s.dropped.Add(1)
			return
		}
	}
	if s.size+int64(len(line)) > s.maxFile {
		s.dropped.Add(1)
		if !s.warned {
			s.warned = true
			s.log.Warn("store: sink file full; dropping records until the next day", "file", name, "limit_bytes", s.maxFile)
		}
		return
	}
	n, err := s.f.Write(line)
	s.size += int64(n)
	if err != nil {
		s.dropped.Add(1)
		s.log.Warn("store: sink write failed", "file", name, "err", err)
	}
}

func (s *Sink) open(name string) error {
	if s.f != nil {
		_ = s.f.Close()
		s.f, s.fileName = nil, ""
	}
	p := filepath.Join(s.dir, name)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, sinkFileMode) //nolint:gosec // p is dir + a fixed name pattern
	if err != nil {
		return err
	}
	if err := f.Chmod(sinkFileMode); err != nil {
		_ = f.Close()
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	s.f, s.fileName, s.size, s.warned = f, name, st.Size(), false
	return nil
}
