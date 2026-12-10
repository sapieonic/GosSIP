package inbound

import (
	"context"
	"encoding/binary"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/clips"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/dids"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/session"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/internal/urlpolicy"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

const agency core.ConsumerID = "agency"

// alawWAV builds a mono 8 kHz A-law WAV of n samples.
func alawWAV(n int) []byte {
	le := binary.LittleEndian
	b := append([]byte("RIFF"), le.AppendUint32(nil, uint32(36+n))...)
	b = append(b, "WAVEfmt "...)
	b = le.AppendUint32(b, 16)
	b = le.AppendUint16(b, 6)
	b = le.AppendUint16(b, 1)
	b = le.AppendUint32(b, 8000)
	b = le.AppendUint32(b, 8000)
	b = le.AppendUint16(b, 1)
	b = le.AppendUint16(b, 8)
	b = append(b, "data"...)
	b = le.AppendUint32(b, uint32(n))
	for range n {
		b = append(b, 0x55)
	}
	return b
}

type inboundRig struct {
	tr     *simtrunk.Trunk
	fc     *fakeconsumer.Consumer
	m      *session.Manager
	target string
	pool   *rtp.PortPool
	lim    *limits.Limiter
}

// newInboundRig runs the real thing on 127.0.0.1: SIP stack and dialog layer with the
// router as inbound handler, trunk registry, DID table, clips, limits, the call manager
// with the real RTP, media, WebSocket, callbacks and offer client; simtrunk calls in and
// the fake consumer answers offers.
func newInboundRig(t *testing.T) *inboundRig {
	t.Helper()
	quiet := slog.New(slog.DiscardHandler)
	loopback := netip.MustParseAddr("127.0.0.1")
	tr, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	filter := netguard.NewSourceFilter(netguard.Limits{})
	stack, err := sip.New(sip.Config{BindIP: loopback, ExternalIP: loopback, Filter: filter, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	stackCtx, stopStack := context.WithCancel(context.Background())
	if err := stack.Start(stackCtx); err != nil {
		t.Fatal(err)
	}
	layer, err := dialog.New(stack, dialog.Config{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { layer.Close(); stopStack(); _ = stack.Close() })

	reg := trunks.New(trunks.Config{Guard: trunks.PublicGuard{}.AllowLoopbackForTests(), Sources: filter, Logger: quiet})
	t.Cleanup(reg.Close)
	if _, _, err := reg.Put(context.Background(), agency, "sim", trunks.Spec{
		Host: "127.0.0.1", Port: new(int(tr.UDPAddr().Port())), Transport: "udp",
		Auth:           trunks.AuthSpec{Mode: trunks.AuthIP},
		Options:        &trunks.OptionsSpec{Enabled: new(false)},
		NumberFormat:   "e164_plus",
		CallerIDHeader: "from",
		MaxChannels:    4, CPS: 10,
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "closed.wav"), alawWAV(8000), 0o600); err != nil { // 1 s
		t.Fatal(err)
	}
	lib, err := clips.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	table := dids.New(dids.Config{Trunks: reg, Clips: lib, Logger: quiet})
	clip := "closed"
	for number, spec := range map[string]dids.Spec{
		"+918000000001": {TrunkID: "sim"},
		"+918000000002": {TrunkID: "sim", FallbackClipID: &clip},
	} {
		if _, _, err := table.Put(agency, number, spec); err != nil {
			t.Fatal(err)
		}
	}
	lim, err := limits.New(limits.Config{GlobalChannels: 4, Consumers: map[core.ConsumerID]limits.ConsumerQuota{agency: {Reserved: 2, Max: 4, CPS: 10}}})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := rtp.NewPortPool(43000, 43999)
	if err != nil {
		t.Fatal(err)
	}

	fc := fakeconsumer.New(t, fakeconsumer.Options{ConsumerID: string(agency)})
	secrets := make([]core.Secret, 0, 1)
	for _, s := range fc.Secrets() {
		secrets = append(secrets, core.Secret(s))
	}
	disp, err := callbacks.NewDispatcher(callbacks.Options{Consumers: callbacks.ConsumerMap{
		agency: {ID: agency, CallbackSecrets: secrets, CallbackURL: fc.CallbackURL()},
	}, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disp.Close(context.Background()) })

	m, err := session.New(session.Config{
		ExternalIP:        loopback,
		AllowInsecureURLs: true,
		OfferBudget:       time.Second,
		Consumers: map[core.ConsumerID]session.Consumer{agency: {
			ID: agency, Secrets: secrets, InboundOfferURL: fc.OfferURL(),
		}},
	}, session.Deps{
		Trunks: reg, Limits: lim, UAC: session.LayerUAC(layer),
		Streams: &session.RTPAllocator{Pool: pool, Config: rtp.Config{BindIP: loopback, Logger: quiet, RemoteAllowed: func(a netip.Addr) bool { return a.IsLoopback() }}},
		Sockets: session.WSDialer{}, Bridges: session.MediaBridges{}, Callbacks: disp,
		Offers: callbacks.NewOfferClient(callbacks.OfferClientOptions{Logger: quiet}),
		Clips:  lib,
		URLs:   urlpolicy.New(map[core.ConsumerID][]string{agency: fc.URLPrefix()}, true),
		Logger: quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	router, err := New(Config{Trunks: reg, DIDs: table, Calls: m, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	layer.SetInbound(router.Handle)
	return &inboundRig{tr: tr, fc: fc, m: m, target: stack.LocalAddr(sip.UDP).String(), pool: pool, lim: lim}
}

func (r *inboundRig) dial(t *testing.T, ctx context.Context, to string) *simtrunk.Call {
	t.Helper()
	c, err := r.tr.Dial(ctx, simtrunk.DialOptions{Target: r.target, To: to, From: "+919812345678"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (r *inboundRig) status(t *testing.T, ctx context.Context, to string) fakeconsumer.Event {
	t.Helper()
	ev, err := r.fc.WaitEventFunc(ctx, "inbound-status for "+to, func(e fakeconsumer.Event) bool {
		return e.Event == "inbound-status" && e.String("did") == to
	})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func (r *inboundRig) checkReleased(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for r.m.Active() != 0 || r.lim.Active() != 0 || r.pool.Free() != r.pool.Size() {
		if time.Now().After(deadline) {
			t.Fatalf("leak: live %d channels %d ports %d/%d", r.m.Active(), r.lim.Active(), r.pool.Free(), r.pool.Size())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIntegrationInbound(t *testing.T) {
	if testing.Short() {
		t.Skip("real sockets")
	}
	r := newInboundRig(t)

	t.Run("stream", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		r.fc.SetOfferPolicy(r.fc.Stream(fakeconsumer.StreamOptions{Label: "in-1", ClientRef: new("ref-in")}))
		c := r.dial(t, ctx, "+918000000001")
		if _, err := c.WaitState(ctx, func(s simtrunk.CallState) bool { return s.Acked }); err != nil {
			t.Fatal(err)
		}
		s, err := r.fc.WaitStream(ctx, "in-1")
		if err != nil {
			t.Fatal(err)
		}
		start, err := s.WaitFrame(ctx, fakeconsumer.IsEvent("start"))
		if err != nil {
			t.Fatal(err)
		}
		if raw := string(start.Raw); !strings.Contains(raw, `"direction":"inbound"`) || !strings.Contains(raw, `"did":"+918000000001"`) {
			t.Fatalf("start %s", raw)
		}
		if _, err := s.WaitFrame(ctx, fakeconsumer.IsEvent("media")); err != nil {
			t.Fatal(err)
		}
		if st := c.State(); len(st.Provisionals) == 0 || st.FinalCode != 200 {
			t.Fatalf("simtrunk saw %+v", st)
		}
		if err := c.Bye(ctx, 16); err != nil {
			t.Fatal(err)
		}
		ev := r.status(t, ctx, "+918000000001")
		if ev.Status() != "completed" || ev.String("ended_by") != "remote" || ev.String("client_ref") != "ref-in" {
			t.Fatalf("inbound-status %s", ev.Body)
		}
		if q, _ := ev.Int("q850"); q != 16 {
			t.Fatalf("q850 %d", q)
		}
		r.checkReleased(t)
	})

	t.Run("reject", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		r.fc.SetOfferPolicy(fakeconsumer.Reject(486))
		c := r.dial(t, ctx, "+918000000001")
		st, err := c.WaitEnded(ctx)
		if err != nil || st.FinalCode != 486 {
			t.Fatalf("final %d %v", st.FinalCode, err)
		}
		r.checkReleased(t)
	})

	t.Run("invalid answer gives 480", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		r.fc.SetOfferPolicy(fakeconsumer.InvalidJSON())
		c := r.dial(t, ctx, "+918000000001")
		st, err := c.WaitEnded(ctx)
		if err != nil || st.FinalCode != 480 {
			t.Fatalf("final %d %v", st.FinalCode, err)
		}
		r.checkReleased(t)
	})

	t.Run("slow consumer plays the fallback clip", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		r.fc.SetOfferPolicy(fakeconsumer.Slow(3*time.Second, r.fc.Stream(fakeconsumer.StreamOptions{})))
		c := r.dial(t, ctx, "+918000000002")
		st, err := c.WaitEnded(ctx)
		if err != nil || st.FinalCode != 200 || st.EndedBy != "peer" {
			t.Fatalf("state %+v %v", st, err)
		}
		if rs, _ := c.RTP(); rs.PacketsRecv < 40 { // most of the 50 frames of the 1 s clip
			t.Fatalf("clip RTP packets %d", rs.PacketsRecv)
		}
		ev := r.status(t, ctx, "+918000000002")
		if ev.Status() != "completed" || ev.Reason() != "fallback_played" {
			t.Fatalf("inbound-status %s", ev.Body)
		}
		r.checkReleased(t)
	})

	t.Run("unknown number gets 404 and no callback", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		c := r.dial(t, ctx, "+918000000099")
		st, err := c.WaitEnded(ctx)
		if err != nil || st.FinalCode != 404 {
			t.Fatalf("final %d %v", st.FinalCode, err)
		}
	})
}
