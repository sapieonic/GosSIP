package simtrunk

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/emiago/sipgo/sip"
)

// CallDirection is the direction of a call as the trunk sees it.
type CallDirection int

const (
	// Incoming is a call the trunk received (the trunk is the UAS).
	Incoming CallDirection = iota + 1
	// Outgoing is a call the trunk placed with Dial (the trunk is the UAC).
	Outgoing
)

func (d CallDirection) String() string {
	if d == Outgoing {
		return "outgoing"
	}
	return "incoming"
}

// CallState is a snapshot of a call.
type CallState struct {
	ID        string
	Direction CallDirection
	Script    string
	From, To  string // user parts
	Transport string // "UDP" or "TCP"
	Remote    string // peer signalling ip:port

	Ignored       bool // NoResponse: every message dropped
	Challenges    int  // digest challenges sent
	Authenticated bool
	AuthUser      string

	Provisionals []int // 1xx codes sent (incoming) or received (outgoing), 100 included
	PRACKs       int   // PRACKs received (incoming) or sent (outgoing)
	FinalCode    int   // final INVITE status sent (incoming) or received (outgoing)
	// FinalRetryAfter is the Retry-After of a final error response received (outgoing).
	FinalRetryAfter string
	Answered        bool
	AnsweredAt      time.Time
	Acked           bool
	Canceled        bool // CANCEL received (incoming) or sent (outgoing)

	Ended     bool
	EndedAt   time.Time
	EndedBy   string // "trunk" or "peer"
	EndReason string // Reason header of the BYE that ended the call, if any
	ByeStatus int    // response to the trunk's own BYE

	RemoteHeld bool // the peer's last offer was sendonly or inactive
	Refreshes  int  // re-INVITE/UPDATE requests received in the dialog
	InDialog   []InDialogResult
	TCPClosed  bool

	LocalSDP  string // the trunk's last SDP
	RemoteSDP string // the peer's last SDP
	Errors    []string
}

// InDialogResult is the outcome of a request the trunk sent in the dialog.
type InDialogResult struct {
	Method sip.RequestMethod
	Status int // 0 if no response arrived
	Err    string
}

// Call is one call the trunk received or placed.
type Call struct {
	t         *Trunk
	ID        string
	Direction CallDirection
	Script    Script // immutable

	ctx    context.Context
	cancel context.CancelFunc

	mu             sync.Mutex
	sendMu         sync.Mutex // numbers and sends in-dialog requests in CSeq order
	st             CallState
	transport      string
	source         string // peer signalling address
	invite         *sip.Request
	inviteTx       sip.ServerTransaction
	localTag       string
	from, to       sip.Uri // local and remote URIs for in-dialog requests
	remoteTag      string
	remoteTarget   sip.Uri
	cseq           uint32
	rseq           uint32
	inviteCSeq     uint32
	local          sdpBody
	haveLocal      bool
	media          *rtpSession
	finalSent      bool
	answered       chan struct{} // closed once a 2xx is sent or received
	canceled       chan struct{}
	acked          chan struct{}
	prack          chan uint32
	refreshed      chan struct{}
	ended          chan struct{}
	answerFn       func() bool // sends the 2xx (incoming)
	seSeconds      int         // negotiated session interval (0: no timer)
	trunkRefreshes bool        // the trunk is the refresher
}

func newCall(t *Trunk, id string, dir CallDirection, s Script) *Call {
	c := &Call{
		t:         t,
		ID:        id,
		Direction: dir,
		Script:    s,
		answered:  make(chan struct{}),
		canceled:  make(chan struct{}),
		acked:     make(chan struct{}),
		prack:     make(chan uint32, 16),
		refreshed: make(chan struct{}, 1),
		ended:     make(chan struct{}),
		cseq:      uint32(1 + len(id)%50),
	}
	c.ctx, c.cancel = context.WithCancel(t.ctx)
	c.st.ID = id
	c.st.Direction = dir
	c.st.Script = s.Name
	return c
}

func (t *Trunk) addCall(c *Call) *Call {
	t.mu.Lock()
	if old, ok := t.calls[c.ID]; ok {
		t.mu.Unlock()
		c.cancel()
		return old
	}
	t.calls[c.ID] = c
	t.callOrder = append(t.callOrder, c)
	t.mu.Unlock()
	t.notify()
	return c
}

// State returns a snapshot of the call.
func (c *Call) State() CallState {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.st
	st.Provisionals = slices.Clone(c.st.Provisionals)
	st.InDialog = slices.Clone(c.st.InDialog)
	st.Errors = slices.Clone(c.st.Errors)
	return st
}

// Messages returns every SIP message with this call's Call-ID, in order.
func (c *Call) Messages() []Message {
	return c.t.callMessages(c.ID)
}

// RTP returns the call's RTP statistics and captured received packets.
func (c *Call) RTP() (RTPStats, []RTPPacket) {
	c.mu.Lock()
	m := c.media
	c.mu.Unlock()
	if m == nil {
		return RTPStats{}, nil
	}
	return m.snapshot()
}

// Wait blocks until cond returns true or ctx ends (see Trunk.Wait).
func (c *Call) Wait(ctx context.Context, cond func() bool) error {
	return c.t.Wait(ctx, cond)
}

// WaitState waits until the call state matches and returns that state.
func (c *Call) WaitState(ctx context.Context, match func(CallState) bool) (CallState, error) {
	var st CallState
	err := c.t.Wait(ctx, func() bool {
		st = c.State()
		return match(st)
	})
	return st, err
}

// WaitMessage waits for a message of this call that matches.
func (c *Call) WaitMessage(ctx context.Context, match MessageMatch) (Message, error) {
	var found Message
	err := c.t.Wait(ctx, func() bool {
		for _, m := range c.Messages() {
			if match(m) {
				found = m
				return true
			}
		}
		return false
	})
	return found, err
}

// WaitRTP waits until the RTP statistics match.
func (c *Call) WaitRTP(ctx context.Context, match func(RTPStats) bool) (RTPStats, error) {
	var st RTPStats
	err := c.t.Wait(ctx, func() bool {
		st, _ = c.RTP()
		return match(st)
	})
	return st, err
}

// WaitEnded waits until the call has ended.
func (c *Call) WaitEnded(ctx context.Context) (CallState, error) {
	return c.WaitState(ctx, func(s CallState) bool { return s.Ended })
}

// SendDTMF sends RFC 4733 digits now, one after the other, each lasting d
// (0: 100 ms). Media must have started.
func (c *Call) SendDTMF(digits string, d time.Duration) error {
	c.mu.Lock()
	m := c.media
	c.mu.Unlock()
	started := m != nil && m.isStarted()
	if !started {
		return errors.New("simtrunk: media not started")
	}
	return m.queueDTMF(digits, d)
}

// SetPattern switches the call's RTP to MediaPattern with pattern (cycled from its start)
// from the next frame: a caller who starts or stops talking. Media must have started.
func (c *Call) SetPattern(pattern []byte) error {
	c.mu.Lock()
	m := c.media
	c.mu.Unlock()
	if m == nil || !m.isStarted() {
		return errors.New("simtrunk: media not started")
	}
	m.setPattern(pattern)
	return nil
}

// CloseTCP closes the call's TCP connection, if it has one.
func (c *Call) CloseTCP() error {
	c.mu.Lock()
	src, tp := c.source, c.transport
	c.mu.Unlock()
	if tp != "TCP" {
		return errors.New("simtrunk: not a TCP call")
	}
	c.t.mu.Lock()
	conn := c.t.tcpConns[src]
	c.t.mu.Unlock()
	if conn == nil {
		return errors.New("simtrunk: no TCP connection for " + src)
	}
	c.update(func(st *CallState) { st.TCPClosed = true })
	return conn.Close()
}

func (c *Call) update(f func(*CallState)) {
	c.mu.Lock()
	f(&c.st)
	c.mu.Unlock()
	c.t.notify()
}

func (c *Call) addError(err error) {
	c.t.log.Debug("call error", "call", c.ID, "err", err)
	c.update(func(st *CallState) { st.Errors = append(st.Errors, err.Error()) })
}

// markEnded records the end of the call and stops its media and timers.
func (c *Call) markEnded(by, reason string) {
	c.mu.Lock()
	if c.st.Ended {
		c.mu.Unlock()
		return
	}
	c.st.Ended = true
	c.st.EndedAt = time.Now()
	c.st.EndedBy = by
	c.st.EndReason = reason
	close(c.ended)
	c.mu.Unlock()
	c.finish()
	c.t.notify()
}

// finish stops media and the call's goroutines.
func (c *Call) finish() {
	c.cancel()
	c.mu.Lock()
	m := c.media
	c.mu.Unlock()
	if m != nil {
		m.close()
	}
}

// ensureMedia binds the call's RTP socket and prepares the trunk's SDP.
func (c *Call) ensureMedia() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.media != nil {
		return nil
	}
	m, err := newRTPSession(c, c.t.ip)
	if err != nil {
		return err
	}
	c.media = m
	c.local = sdpBody{IP: c.t.ip, Port: m.port(), SessID: uint64(time.Now().UnixNano() & 0xFFFFFFFF), Version: 1, DTMFPT: -1}
	return nil
}

func (c *Call) signal(ch chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-ch:
	default:
		close(ch)
	}
}
