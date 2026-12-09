package dialog

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sip"
)

// CSeqReserve is the gap between the local CSeq a confirmed dialog has used
// when its Record is taken and the CSeq the Record gives the BYE sent after a
// restart (ByeFromRecord). The Record is written once, at confirmation; the
// requests the dialog sends afterwards (session refreshes, at most one or two
// per refresh interval, and their digest retries) use CSeqs inside the gap,
// so the recovered BYE is always above the last one the trunk saw (RFC 3261
// §12.2.1.1) without rewriting the Record on every refresh. 2^20 refreshes
// is decades of calls at the 90 s minimum interval, and initial CSeqs stay
// below 2^16+1 (randomCSeq), well below 2^31.
const CSeqReserve = 1 << 20

// Record is what is needed to end a confirmed dialog with BYE from another
// process, after the one that held the dialog died (the crash-recovery
// journal, ADR 0030). Answered carries one. It holds no credentials: a BYE
// sent from a Record is never answered with digest. The JSON form is stable;
// fields are only added.
type Record struct {
	// CallID, LocalTag and RemoteTag identify the dialog.
	CallID    string `json:"call_id"`
	LocalTag  string `json:"local_tag"`
	RemoteTag string `json:"remote_tag"`
	// LocalURI and RemoteURI are the URIs of our From and To on in-dialog
	// requests (on an inbound call: the INVITE's To and From).
	LocalURI  string `json:"local_uri"`
	RemoteURI string `json:"remote_uri"`
	// RemoteTarget is the Request-URI of in-dialog requests (the remote
	// Contact), as it was at confirmation.
	RemoteTarget string `json:"remote_target"`
	// RouteSet is the route set, first hop first.
	RouteSet []string `json:"route_set,omitempty"`
	// CSeq is the CSeq the BYE sent from this Record carries: the dialog's
	// local CSeq at confirmation plus CSeqReserve.
	CSeq      uint32        `json:"cseq"`
	Transport sip.Transport `json:"transport"`
	// Dest is the pinned address in-dialog requests went to (PA-1): a
	// trunk address, never resolved again.
	Dest netip.AddrPort `json:"dest"`
	// Redial is set for inbound TCP calls: once the caller's connection
	// (Dest) is gone, requests open a new connection here (the caller's IP
	// at its Contact port).
	Redial netip.AddrPort `json:"redial,omitzero"`
}

// Valid reports whether r has what ByeFromRecord needs.
func (r Record) Valid() bool {
	return r.CallID != "" && r.LocalTag != "" && r.RemoteTag != "" && r.LocalURI != "" &&
		r.RemoteURI != "" && r.RemoteTarget != "" && r.CSeq > 0 &&
		(r.Transport == sip.UDP || r.Transport == sip.TCP) &&
		r.Dest.IsValid() && !r.Dest.Addr().IsUnspecified() && r.Dest.Port() != 0
}

// record snapshots the confirmed dialog (on the dialog goroutine).
func (d *dialog) record() Record {
	lg := d.leg
	if lg == nil {
		return Record{}
	}
	r := Record{
		CallID:       d.key.callID,
		LocalTag:     d.key.localTag,
		RemoteTag:    lg.tag,
		LocalURI:     d.fromURI.String(),
		RemoteURI:    d.toURI.String(),
		RemoteTarget: lg.target.String(),
		CSeq:         d.localCSeq + CSeqReserve,
		Transport:    d.transport,
		Dest:         lg.dest,
		Redial:       lg.redial,
	}
	for i := range lg.routes {
		r.RouteSet = append(r.RouteSet, lg.routes[i].String())
	}
	return r
}

// ByeError is ByeFromRecord's error for a final non-2xx response to the BYE.
// 481 means the trunk no longer knows the dialog: it already ended it.
type ByeError struct{ Code int }

func (e *ByeError) Error() string { return fmt.Sprintf("dialog: BYE answered %d", e.Code) }

// ErrInvalidRecord: the Record cannot be used (Record.Valid, or a URI that
// does not parse).
var ErrInvalidRecord = errors.New("dialog: invalid record")

// ByeFromRecord sends BYE with reason (when its Protocol is set) on the
// dialog r describes, to r.Dest over r.Transport (r.Redial when the
// connection to Dest is gone), and waits for the final response until ctx
// ends. It is for a dialog this layer does not hold: one of a process that
// died (ADR 0030); the dialog is not added to the routing table. A 2xx
// returns nil, another final response a *ByeError, ctx's end or a transport
// failure an error. The transaction's own retransmissions (UDP) run until
// then; a caller retrying should increase r.CSeq. A 401/407 is not answered
// (a Record holds no credentials).
func (l *Layer) ByeFromRecord(ctx context.Context, r Record, reason sip.Reason) error {
	l.mu.RLock()
	closed := l.closed
	l.mu.RUnlock()
	if closed {
		return ErrClosed
	}
	if !r.Valid() {
		return ErrInvalidRecord
	}
	d := &dialog{l: l, key: dialogKey{callID: r.CallID, localTag: r.LocalTag}, transport: r.Transport, localCSeq: r.CSeq - 1}
	lg := &leg{tag: r.RemoteTag, dest: r.Dest, redial: r.Redial}
	for _, p := range []struct {
		s   string
		dst *siplib.Uri
	}{{r.LocalURI, &d.fromURI}, {r.RemoteURI, &d.toURI}, {r.RemoteTarget, &lg.target}} {
		if err := siplib.ParseUri(p.s, p.dst); err != nil || p.dst.Host == "" {
			return fmt.Errorf("%w: URI %q", ErrInvalidRecord, p.s)
		}
	}
	for _, s := range r.RouteSet {
		var u siplib.Uri
		if err := siplib.ParseUri(strings.Trim(s, "<>"), &u); err != nil || u.Host == "" {
			return fmt.Errorf("%w: route %q", ErrInvalidRecord, s)
		}
		lg.routes = append(lg.routes, u)
	}
	req := d.newRequestOn(lg, siplib.BYE)
	if reason.Protocol != "" {
		req.AppendHeader(reason.Header())
	}
	tx, err := l.net.request(ctx, r.Transport, req)
	if err != nil {
		return fmt.Errorf("dialog: send BYE: %w", err)
	}
	defer tx.Terminate()
	for {
		select {
		case res := <-tx.Responses():
			if res.StatusCode < 200 {
				continue
			}
			if res.IsSuccess() {
				return nil
			}
			return &ByeError{Code: res.StatusCode}
		case <-tx.Done():
			if err := tx.Err(); err != nil {
				return fmt.Errorf("dialog: BYE: %w", err)
			}
			return fmt.Errorf("dialog: BYE: %w", ErrTimeout)
		case <-ctx.Done():
			return fmt.Errorf("dialog: BYE: %w", ctx.Err())
		}
	}
}
