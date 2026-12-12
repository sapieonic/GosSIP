package auth

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// AuditRing is how many audit lines the /audit page keeps (§4.10).
const AuditRing = 1000

// AuditEntry is one audit line as kept for the /audit page.
type AuditEntry struct {
	At         time.Time
	User, IP   string
	Action     string
	Attrs      []slog.Attr // trunk_id, call_id, did, result, …
	DroppedKey int         // attributes dropped because their key may hold a secret
}

// AuditLog is the part of Auditor the /audit page reads.
type AuditLog interface {
	Entries() []AuditEntry // newest first
}

// forbiddenKey reports whether an attribute key may hold a secret or a URL with one; such
// attributes are never written, whatever a caller passes (§4.2: never a body, password,
// token, stream URL or presigned URL).
func forbiddenKey(k string) bool {
	k = strings.ToLower(k)
	for _, bad := range []string{"password", "token", "secret", "body", "url", "location", "authorization", "cookie", "csrf", "session"} {
		if strings.Contains(k, bad) {
			return true
		}
	}
	return false
}

// RecordKind is the JSONL sink record kind of an audit line (store.KindAudit, §4.10).
const RecordKind = "audit"

// Recorder is where the auditor writes each line as a JSONL record (model.Store's Record).
type Recorder interface {
	Record(kind string, data any)
}

// Record is the JSONL form of an AuditEntry: attribute values as text, so it marshals.
type Record struct {
	At         time.Time         `json:"at"`
	User       string            `json:"user"`
	IP         string            `json:"ip"`
	Action     string            `json:"action"`
	Attrs      map[string]string `json:"attrs,omitempty"`
	DroppedKey int               `json:"dropped_keys,omitempty"`
}

// RecordOf returns the JSONL form of e.
func RecordOf(e AuditEntry) Record {
	r := Record{At: e.At, User: e.User, IP: e.IP, Action: e.Action, DroppedKey: e.DroppedKey}
	if len(e.Attrs) > 0 {
		r.Attrs = make(map[string]string, len(e.Attrs))
		for _, a := range e.Attrs {
			r.Attrs[a.Key] = a.Value.String()
		}
	}
	return r
}

// RingAuditor is the real Auditor: one slog line msg=audit per action with user, ip and
// action first, the last AuditRing lines kept for /audit, and each line written to the
// JSONL sink when a Recorder is set. Safe for concurrent use.
type RingAuditor struct {
	log   *slog.Logger
	who   Manager
	clock func() time.Time
	rec   Recorder // nil: no JSONL records

	mu   sync.Mutex
	ring []AuditEntry // circular, len ≤ AuditRing
	next int
}

var _ Auditor = (*RingAuditor)(nil)

// NewAuditor returns an auditor writing to log. who gives the user (the request's session)
// and the client address; clock may be nil (time.Now).
func NewAuditor(log *slog.Logger, who Manager, clock func() time.Time) *RingAuditor {
	if clock == nil {
		clock = time.Now
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &RingAuditor{log: log, who: who, clock: clock}
}

// WithRecorder makes the auditor write every line to rec as a RecordKind record, and
// returns the auditor. Call it before the auditor is shared.
func (a *RingAuditor) WithRecorder(rec Recorder) *RingAuditor {
	a.rec = rec
	return a
}

// Audit records action. A "user" attribute overrides the session's user (login.ok, and the
// re-push loop's user=system); attributes whose key may hold a secret are dropped.
func (a *RingAuditor) Audit(r *http.Request, action string, attrs ...slog.Attr) {
	e := AuditEntry{At: a.clock(), Action: action}
	if r != nil && a.who != nil {
		e.IP = a.who.ClientIP(r)
		if s, ok := a.who.Session(r); ok {
			e.User = s.User
		}
	}
	for _, at := range attrs {
		switch {
		case at.Key == "user":
			e.User = at.Value.String()
		case at.Key == "ip" || at.Key == "action":
			e.DroppedKey++
		case forbiddenKey(at.Key):
			e.DroppedKey++
		default:
			e.Attrs = append(e.Attrs, at)
		}
	}
	line := make([]slog.Attr, 0, 3+len(e.Attrs))
	line = append(line, slog.String("user", e.User), slog.String("ip", e.IP), slog.String("action", e.Action))
	line = append(line, e.Attrs...)
	a.log.LogAttrs(context.Background(), slog.LevelInfo, "audit", line...)
	if a.rec != nil {
		a.rec.Record(RecordKind, RecordOf(e))
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.ring) < AuditRing {
		a.ring = append(a.ring, e)
		return
	}
	a.ring[a.next] = e
	a.next = (a.next + 1) % AuditRing
}

// Entries returns the kept lines, newest first.
func (a *RingAuditor) Entries() []AuditEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := len(a.ring)
	out := make([]AuditEntry, 0, n)
	for i := 0; i < n; i++ {
		// The newest line is just before next once the ring is full, else the last one.
		idx := n - 1 - i
		if n == AuditRing {
			idx = (a.next - 1 - i + 2*n) % n
		}
		out = append(out, a.ring[idx])
	}
	return out
}
