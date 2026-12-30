package session

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/journal"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/media"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/internal/urlpolicy"
	"github.com/sapieonic/gossip/internal/ws"
)

// The interfaces below are the narrow views the session has of its building blocks. Each
// has a real implementation in its own package (or a thin adapter here) and a fake in the
// tests.

// TrunkSource is the trunk registry (*trunks.Registry).
type TrunkSource interface {
	// Target returns a snapshot of the trunk whatever its state.
	Target(key core.TrunkKey) (trunks.Target, bool)
	// Dialable returns trunks.ErrTrunkDown for a down trunk.
	Dialable(key core.TrunkKey) error
	// Get returns the trunk's view (used for the probe interval of trunk_down).
	Get(c core.ConsumerID, id string) (trunks.Trunk, bool)
}

// Limiter takes the channel and CPS lease of a call (*limits.Limiter).
type Limiter interface {
	AcquireOutbound(ctx context.Context, c core.ConsumerID, t limits.Trunk) (limits.Lease, error)
	AcquireInbound(c core.ConsumerID, t limits.Trunk) (limits.InboundLease, error)
}

// Dialog is one outbound SIP dialog (*dialog.OutboundDialog).
type Dialog interface {
	Events() <-chan dialog.Event
	Cancel(reason sip.Reason)
	Abandon()
	Bye(reason sip.Reason) error
}

// UAC sends INVITEs. LayerUAC adapts a *dialog.Layer.
type UAC interface {
	// Invite returns the dialog, or an error when nothing was sent. After a panic of its own
	// it must still return the dialog if the INVITE may have left, so that the call can be
	// ended; a panic that reaches the caller is taken for an INVITE that may have left.
	Invite(ctx context.Context, t dialog.Target, p dialog.InviteParams) (Dialog, error)
}

// LayerUAC returns l as a UAC.
func LayerUAC(l *dialog.Layer) UAC { return layerUAC{l} }

type layerUAC struct{ l *dialog.Layer }

func (u layerUAC) Invite(ctx context.Context, t dialog.Target, p dialog.InviteParams) (Dialog, error) {
	d, err := u.l.Invite(ctx, t, p)
	if err != nil {
		return nil, err
	}
	return d, nil
}

// InboundDialog is one inbound SIP dialog (*dialog.InboundDialog).
type InboundDialog interface {
	Info() dialog.IncomingCall
	Events() <-chan dialog.Event
	Ringing() error
	Accept(media *sdp.Session, codecs []sdp.Codec) (sdp.Negotiated, error)
	// Record is the dialog our 200 created (valid after a successful Accept).
	Record() dialog.Record
	Reject(code int, reason sip.Reason, extra ...siplib.Header) error
	Bye(reason sip.Reason) error
}

// OfferClient posts inbound offers (*callbacks.HTTPOfferClient).
type OfferClient interface {
	Offer(ctx context.Context, c callbacks.Consumer, url string, ev *callbacks.InboundOffer) (callbacks.OfferAnswer, callbacks.OfferStats, error)
}

// ClipSource gives the frames of a fallback clip (*clips.Library).
type ClipSource interface {
	Frames(id string) ([]rtp.Frame, bool)
}

// URLChecker checks consumer URLs against their allowed prefixes (*urlpolicy.Policy).
type URLChecker interface {
	Allowed(c core.ConsumerID, raw string, kind urlpolicy.Kind) bool
}

// MediaStream is a call's RTP stream with its port pair (an *rtp.Stream from RTPAllocator).
type MediaStream interface {
	media.TrunkMedia
	LocalAddr() netip.AddrPort
	SetRemote(r rtp.Remote)
	Start()
	Stats() rtp.Stats
	// Close stops the stream and returns its ports to the pool. Idempotent.
	Close() error
}

// StreamAllocator allocates a call's RTP port pair and stream.
type StreamAllocator interface {
	Allocate() (MediaStream, error)
}

// RTPAllocator allocates port pairs from Pool and binds an *rtp.Stream on them with
// Config (Ports is filled in). A pair whose ports cannot be bound is returned to the pool
// and another one is tried, up to Attempts times (default 3).
type RTPAllocator struct {
	Pool     *rtp.PortPool
	Config   rtp.Config
	Attempts int
}

// Allocate implements StreamAllocator.
func (a *RTPAllocator) Allocate() (MediaStream, error) {
	attempts := a.Attempts
	if attempts <= 0 {
		attempts = 3
	}
	var last error
	for range attempts {
		pair, err := a.Pool.Allocate()
		if err != nil {
			return nil, err
		}
		cfg := a.Config
		cfg.Ports = pair
		s, err := rtp.NewStream(cfg)
		if err != nil {
			a.Pool.Release(pair)
			last = err
			continue
		}
		return &pooledStream{Stream: s, pool: a.Pool, pair: pair}, nil
	}
	return nil, last
}

type pooledStream struct {
	*rtp.Stream
	pool *rtp.PortPool
	pair rtp.Pair
	once sync.Once
}

func (p *pooledStream) Close() error {
	err := p.Stream.Close()
	p.once.Do(func() { p.pool.Release(p.pair) })
	return err
}

// MediaSocket is the consumer's media WebSocket (*ws.Conn).
type MediaSocket interface {
	media.ConsumerMedia
	// Stop sends stop with reason and closes the socket (bounded wait).
	Stop(reason ws.StopReason)
	// Alive is closed once the consumer has shown it reads the socket (a pong or any
	// frame); a reconnect completes only then (ADR 0027).
	Alive() <-chan struct{}
}

// SocketDialer opens media sockets. WSDialer uses ws.Dial.
type SocketDialer interface {
	Dial(ctx context.Context, url string, opts ws.Options) (MediaSocket, error)
}

// WSDialer is the real SocketDialer.
type WSDialer struct{}

// Dial implements SocketDialer with ws.Dial.
func (WSDialer) Dial(ctx context.Context, url string, opts ws.Options) (MediaSocket, error) {
	c, err := ws.Dial(ctx, url, opts)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Bridge is a call's media bridge (*media.Bridge).
type Bridge interface {
	Run(ctx context.Context) error
	SetHold(hold bool)
	SetRecorder(tap media.RecorderTap)
	// Lost reports sockets lost while Run carries on (BridgeConfig.Reconnect).
	Lost() <-chan error
	// Resume hands Run the next socket after a loss, with its start frame.
	Resume(consumer media.ConsumerMedia, start *ws.Start) error
}

// BridgeFactory creates bridges. MediaBridges uses media.NewBridge.
type BridgeFactory interface {
	NewBridge(trunk media.TrunkMedia, consumer media.ConsumerMedia, tap media.RecorderTap, cfg media.BridgeConfig) Bridge
}

// MediaBridges is the real BridgeFactory.
type MediaBridges struct{}

// NewBridge implements BridgeFactory.
func (MediaBridges) NewBridge(trunk media.TrunkMedia, consumer media.ConsumerMedia, tap media.RecorderTap, cfg media.BridgeConfig) Bridge {
	return media.NewBridge(trunk, consumer, tap, cfg)
}

// CallbackSink queues callbacks (*callbacks.Dispatcher).
type CallbackSink interface {
	BeginCall(callID string, cfg callbacks.CallConfig)
	Emit(ev callbacks.Event)
	EndCall(callID string) int64
}

// Recorder records one call (*recording.Recorder).
type Recorder interface {
	media.RecorderTap
	Close() (recording.SpoolItem, error)
}

// RecorderStarter starts recordings. SpoolRecorders adapts a *recording.Spool.
type RecorderStarter interface {
	Start(m recording.Meta) (Recorder, error)
}

// SpoolRecorders is the real RecorderStarter.
type SpoolRecorders struct{ Spool *recording.Spool }

// Start implements RecorderStarter.
func (s SpoolRecorders) Start(m recording.Meta) (Recorder, error) {
	r, err := s.Spool.Start(m)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// DialogJournal is the crash-recovery journal (*journal.Journal, ADR 0030): the actor saves
// an entry when the call's dialog is confirmed and deletes it when the call ends. Save must
// not block on the disk. Delete returns once the removal is durable (bounded), because the
// call's final callback is emitted right after it.
type DialogJournal interface {
	Save(e journal.Entry)
	Delete(callID string)
}

// DialogByer ends a journaled dialog from its record after a restart (*dialog.Layer).
type DialogByer interface {
	ByeFromRecord(ctx context.Context, r dialog.Record, reason sip.Reason) error
}

// RecordingSequencer raises the stored callback sequence of a spooled recording
// (*recording.Spool).
type RecordingSequencer interface {
	RaiseNextSequence(callID string, seq int64) (recording.SpoolItem, bool, error)
}

// UploadQueue takes closed recordings (*recording.Uploader).
type UploadQueue interface {
	Enqueue(it recording.SpoolItem) error
}

// Presigner makes presigned GET URLs for uploaded recordings. StorePresigner adapts a
// recording.ObjectStore.
type Presigner interface {
	Presign(ctx context.Context, loc recording.Location) (string, error)
}

// StorePresigner presigns with recording.PresignRecording; TTL 0 means
// recording.DefaultPresignTTL.
type StorePresigner struct {
	Store recording.ObjectStore
	TTL   time.Duration
}

// Presign implements Presigner.
func (p StorePresigner) Presign(ctx context.Context, loc recording.Location) (string, error) {
	if p.Store == nil {
		return "", errors.New("session: no object store")
	}
	return recording.PresignRecording(ctx, p.Store, loc, p.TTL)
}
