//go:build chaos

package e2e

import (
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/netem"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// mediaRate counts the stream's media frames received in [from, to) and returns frames
// per second.
func mediaRate(s *fakeconsumer.Stream, from, to time.Time) float64 {
	n := 0
	for _, f := range s.Frames() {
		if f.Event == "media" && !f.ReceivedAt.Before(from) && f.ReceivedAt.Before(to) {
			n++
		}
	}
	return float64(n) / to.Sub(from).Seconds()
}

// requireRate fails unless the consumer got 50 media frames per second (±5 %) in the window.
func requireRate(t *testing.T, s *fakeconsumer.Stream, what string, from, to time.Time) {
	t.Helper()
	if r := mediaRate(s, from, to); r < 47.5 || r > 52.5 {
		t.Errorf("%s: %.1f media frames/s to the consumer over %v, want 50", what, r, to.Sub(from).Round(time.Millisecond))
	}
}

// ssrcSwitch returns a Mangle that rewrites the RTP SSRC (and jumps the sequence number and
// timestamp, as a new source would) from the after-th packet on, like a carrier SBC that
// re-anchors media mid-call.
func ssrcSwitch(after int) func([]byte) []byte {
	var n atomic.Int64
	return func(b []byte) []byte {
		if n.Add(1) <= int64(after) || len(b) < 12 {
			return b
		}
		binary.BigEndian.PutUint32(b[8:12], 0x5EC0DD00)
		binary.BigEndian.PutUint16(b[2:4], binary.BigEndian.Uint16(b[2:4])+20000)
		binary.BigEndian.PutUint32(b[4:8], binary.BigEndian.Uint32(b[4:8])+0x40000000)
		return b
	}
}

// TestChaosRTP impairs the trunk's RTP (with the production no-RTP timeout of 30 s): loss
// with bursts, jitter up to 80 ms, reordering and duplicates; an SSRC change mid-call; a
// 10 s blackhole (the no-RTP timer must not fire); and a permanent blackhole (it must fire
// after 30 s, not before). Throughout, the consumer must get 50 media frames per second
// (silence fills the gaps), and every call must end once with the right reason.
func TestChaosRTP(t *testing.T) {
	t.Parallel()
	s := seed(t, 100)
	var (
		mu    sync.Mutex
		links = map[string][2]*netem.Link{}
		count uint64
	)
	e := newEdge(t, edgeConfig{noRTP: 30 * time.Second})
	tr := newChaosTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true}, nil, nil,
		func(callID string) (*netem.Link, *netem.Link) {
			mu.Lock()
			defer mu.Unlock()
			count++
			l := [2]*netem.Link{netem.NewLink(s+2*count, netem.Impairment{}), netem.NewLink(s+2*count+1, netem.Impairment{})}
			links[callID] = l
			return l[0], l[1]
		})
	e.putTrunk(e.agencyCtl, "rtp", trunkSpec(tr.Trunk, "udp"))
	linksOf := func(c *simtrunk.Call) (toEdge, fromEdge *netem.Link) {
		mu.Lock()
		defer mu.Unlock()
		l := links[c.ID]
		return l[0], l[1]
	}

	// start dials number (answered at once, trunk BYE after bye; 0: never) and returns the
	// call id, the trunk leg, the consumer stream and the trunk's RTP links once media flows.
	start := func(t *testing.T, number string, bye time.Duration) (string, *simtrunk.Call, *fakeconsumer.Stream, *netem.Link, *netem.Link) {
		t.Helper()
		tr.SetScript(number, answered(50*time.Millisecond, bye))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "rtp", number, number))
		leg := waitCall(t, tr.Trunk, number)
		st, err := e.agency.WaitStream(ctxT(t, 10*time.Second), number)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatal(err)
		}
		toEdge, fromEdge := linksOf(leg)
		if toEdge == nil {
			t.Fatal("no impaired RTP socket for the call")
		}
		return c.Id, leg, st, toEdge, fromEdge
	}

	t.Run("loss_bursts_jitter_reorder_duplicates", func(t *testing.T) {
		t.Parallel()
		for i, imp := range []netem.Impairment{
			{Loss: 0.05, Jitter: 20 * time.Millisecond},
			{Loss: 0.2, BurstStart: 0.02, BurstLen: 8, Duplicate: 0.05, Reorder: 0.05, Jitter: 80 * time.Millisecond},
			{Loss: 0.1, Duplicate: 0.2, Reorder: 0.2, ReorderDelay: 60 * time.Millisecond, Jitter: 40 * time.Millisecond},
		} {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				number := fmt.Sprintf("+9198720000%02d", i)
				id, leg, st, toEdge, fromEdge := start(t, number, 9*time.Second)
				toEdge.Set(imp)
				fromEdge.Set(netem.Impairment{Loss: imp.Loss, Jitter: imp.Jitter})
				// Consumer audio towards the trunk while the trunk's audio is impaired.
				go func() { _ = st.PlayAudio(ctxT(t, 10*time.Second), 6000, 320, 0x55) }()
				from := time.Now().Add(time.Second)
				time.Sleep(7 * time.Second)
				requireRate(t, st, "impaired RTP", from, from.Add(5*time.Second))
				ev := requireOneEnding(t, e.agency, id, 20*time.Second)
				if ev.Status() != "completed" || ev.String("ended_by") != "remote" {
					t.Errorf("hangup %s", ev.Body)
				}
				rtp, _ := leg.RTP()
				if rtp.PacketsRecv < 300 {
					t.Errorf("trunk got %d RTP packets from the edge in ~9 s (pacer must keep 50/s)", rtp.PacketsRecv)
				}
				t.Logf("to edge %+v; trunk received %d", toEdge.Stats(), rtp.PacketsRecv)
			})
		}
	})

	t.Run("ssrc_change_mid_call", func(t *testing.T) {
		t.Parallel()
		id, _, st, toEdge, _ := start(t, "+919872100001", 8*time.Second)
		toEdge.Set(netem.Impairment{Mangle: ssrcSwitch(100)}) // about 2 s in
		from := time.Now().Add(500 * time.Millisecond)
		time.Sleep(6 * time.Second)
		requireRate(t, st, "across an SSRC change", from, from.Add(5*time.Second))
		// Audio keeps flowing after the change (not just silence): the tone is not 0xD5.
		tone := 0
		for _, f := range st.Frames() {
			if f.Event == "media" && f.ReceivedAt.After(from.Add(3*time.Second)) && !silent(f.Audio) {
				tone++
			}
		}
		if tone < 50 {
			t.Errorf("only %d audio frames after the SSRC change: the new SSRC's media is not reaching the consumer", tone)
		}
		ev := requireOneEnding(t, e.agency, id, 20*time.Second)
		if ev.Status() != "completed" || ev.String("ended_by") != "remote" {
			t.Errorf("hangup %s", ev.Body)
		}
	})

	t.Run("blackhole_10s_does_not_end_the_call", func(t *testing.T) {
		t.Parallel()
		id, _, st, toEdge, _ := start(t, "+919872200001", 16*time.Second)
		time.Sleep(time.Second)
		toEdge.Blackhole(10 * time.Second)
		from := time.Now()
		time.Sleep(12 * time.Second)
		requireRate(t, st, "during and after a 10 s RTP blackhole", from, from.Add(11*time.Second))
		ev := requireOneEnding(t, e.agency, id, 20*time.Second)
		if ev.Status() != "completed" || ev.String("ended_by") != "remote" || ev.Reason() != "" {
			t.Errorf("a 10 s gap must not end the call: %s", ev.Body)
		}
	})

	t.Run("blackhole_forever_fires_after_30s", func(t *testing.T) {
		t.Parallel()
		id, leg, st, toEdge, _ := start(t, "+919872300001", 0)
		time.Sleep(time.Second)
		toEdge.SetBlackhole(true)
		gapStart := time.Now()
		ev := requireOneEnding(t, e.agency, id, 45*time.Second)
		after := ev.ReceivedAt.Sub(gapStart)
		if ev.Status() != "completed" || ev.Reason() != "media_timeout" || ev.String("ended_by") != "system" {
			t.Errorf("hangup %s", ev.Body)
		}
		if after < 29*time.Second || after > 35*time.Second {
			t.Errorf("no-RTP timer fired %v after the last packet, want 30 s", after.Round(time.Millisecond))
		}
		requireRate(t, st, "while no RTP arrives", gapStart.Add(time.Second), gapStart.Add(25*time.Second))
		if _, err := leg.WaitEnded(ctxT(t, 10*time.Second)); err != nil {
			t.Errorf("trunk leg not BYEd: %v", err)
		}
	})

	t.Cleanup(func() { e.waitSettled(t, 30*time.Second) })
}

// silent reports whether an A-law frame is all silence.
func silent(b []byte) bool {
	for _, x := range b {
		if x != fakeconsumer.SilenceByte {
			return false
		}
	}
	return true
}
