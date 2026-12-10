package rtp

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

func tev(event uint8, end bool, dur uint16) TelephoneEvent {
	return TelephoneEvent{Event: event, End: end, Volume: 10, Duration: dur}
}

func TestParseTelephoneEvent(t *testing.T) {
	ev, err := ParseTelephoneEvent([]byte{5, 0x80 | 10, 0x03, 0x20, 0xFF})
	if err != nil {
		t.Fatal(err)
	}
	if ev != (TelephoneEvent{Event: 5, End: true, Volume: 10, Duration: 800}) {
		t.Fatalf("%+v", ev)
	}
	ev, _ = ParseTelephoneEvent([]byte{11, 0x40 | 7, 0, 160})
	if ev.End || ev.Volume != 7 || ev.Event != 11 || ev.Duration != 160 {
		t.Fatalf("R bit leaked or misparsed: %+v", ev)
	}
	if _, err := ParseTelephoneEvent([]byte{1, 2, 3}); !errors.Is(err, ErrShortEvent) {
		t.Fatalf("err = %v", err)
	}
}

type dtmfStep struct {
	at   time.Duration
	ssrc uint32
	ts   uint32
	ev   TelephoneEvent
	poll bool
}

func runDTMF(steps []dtmfStep) []DTMFEvent {
	var (
		r   DTMFReceiver
		out []DTMFEvent
	)
	t0 := time.Unix(1000, 0)
	for _, s := range steps {
		now := t0.Add(s.at)
		if s.poll {
			out = r.Poll(now, out)
			continue
		}
		out = r.Push(s.ssrc, s.ts, s.ev, now, out)
	}
	return out
}

func TestDTMFReceiver(t *testing.T) {
	ms := time.Millisecond
	tests := []struct {
		name  string
		steps []dtmfStep
		want  []DTMFEvent
	}{
		{
			name: "one digit, three ends",
			steps: []dtmfStep{
				{0, 1, 1000, tev(5, false, 160), false},
				{20 * ms, 1, 1000, tev(5, false, 320), false},
				{40 * ms, 1, 1000, tev(5, false, 480), false},
				{60 * ms, 1, 1000, tev(5, true, 800), false},
				{61 * ms, 1, 1000, tev(5, true, 800), false},
				{62 * ms, 1, 1000, tev(5, true, 800), false},
			},
			want: []DTMFEvent{{Digit: '5', Event: 5, Duration: 100 * ms, SSRC: 1, Timestamp: 1000, EndSeen: true}},
		},
		{
			name: "two digits, hash and star",
			steps: []dtmfStep{
				{0, 1, 1000, tev(11, false, 160), false},
				{20 * ms, 1, 1000, tev(11, true, 640), false},
				{25 * ms, 1, 1000, tev(11, true, 640), false},
				{200 * ms, 1, 3000, tev(10, false, 160), false},
				{220 * ms, 1, 3000, tev(10, true, 400), false},
			},
			want: []DTMFEvent{
				{Digit: '#', Event: 11, Duration: 80 * ms, SSRC: 1, Timestamp: 1000, EndSeen: true},
				{Digit: '*', Event: 10, Duration: 50 * ms, SSRC: 1, Timestamp: 3000, EndSeen: true},
			},
		},
		{
			name: "end lost, timeout",
			steps: []dtmfStep{
				{0, 1, 1000, tev(1, false, 160), false},
				{20 * ms, 1, 1000, tev(1, false, 320), false},
				{500 * ms, 0, 0, TelephoneEvent{}, true},
				{1019 * ms, 0, 0, TelephoneEvent{}, true},
				{1020 * ms, 0, 0, TelephoneEvent{}, true},
				{1100 * ms, 1, 1000, tev(1, true, 480), false}, // too late, swallowed
			},
			want: []DTMFEvent{{Digit: '1', Event: 1, Duration: 40 * ms, SSRC: 1, Timestamp: 1000}},
		},
		{
			name: "end lost, next event closes it",
			steps: []dtmfStep{
				{0, 1, 1000, tev(2, false, 160), false},
				{100 * ms, 1, 2000, tev(3, false, 160), false},
				{120 * ms, 1, 2000, tev(3, true, 320), false},
			},
			want: []DTMFEvent{
				{Digit: '2', Event: 2, Duration: 20 * ms, SSRC: 1, Timestamp: 1000},
				{Digit: '3', Event: 3, Duration: 40 * ms, SSRC: 1, Timestamp: 2000, EndSeen: true},
			},
		},
		{
			name: "only end packets",
			steps: []dtmfStep{
				{0, 1, 1000, tev(12, true, 800), false},
				{1 * ms, 1, 1000, tev(12, true, 800), false},
			},
			want: []DTMFEvent{{Digit: 'A', Event: 12, Duration: 100 * ms, SSRC: 1, Timestamp: 1000, EndSeen: true}},
		},
		{
			name: "out of order packet of an older event dropped",
			steps: []dtmfStep{
				{0, 1, 2000, tev(4, false, 160), false},
				{10 * ms, 1, 1000, tev(9, false, 160), false},
				{20 * ms, 1, 2000, tev(4, true, 320), false},
				{30 * ms, 1, 1500, tev(8, true, 320), false},
			},
			want: []DTMFEvent{{Digit: '4', Event: 4, Duration: 40 * ms, SSRC: 1, Timestamp: 2000, EndSeen: true}},
		},
		{
			name: "flash and tones ignored",
			steps: []dtmfStep{
				{0, 1, 1000, tev(16, true, 800), false},
				{10 * ms, 1, 1100, tev(70, true, 800), false},
			},
			want: nil,
		},
		{
			name: "duration wraps",
			steps: []dtmfStep{
				{0, 1, 1000, tev(0, false, 60000), false},
				{20 * ms, 1, 1000, tev(0, false, 65000), false},
				{40 * ms, 1, 1000, tev(0, false, 100), false},   // wrapped
				{50 * ms, 1, 1000, tev(0, false, 64000), false}, // reordered, ignored
				{60 * ms, 1, 1000, tev(0, true, 500), false},
			},
			want: []DTMFEvent{{Digit: '0', Event: 0, Duration: time.Duration(65536+500) * time.Second / 8000, SSRC: 1, Timestamp: 1000, EndSeen: true}},
		},
		{
			name: "same timestamp, different SSRC is a new event",
			steps: []dtmfStep{
				{0, 1, 1000, tev(7, true, 400), false},
				{100 * ms, 2, 1000, tev(7, true, 400), false},
			},
			want: []DTMFEvent{
				{Digit: '7', Event: 7, Duration: 50 * ms, SSRC: 1, Timestamp: 1000, EndSeen: true},
				{Digit: '7', Event: 7, Duration: 50 * ms, SSRC: 2, Timestamp: 1000, EndSeen: true},
			},
		},
		{
			name: "timestamp wrap counts as newer",
			steps: []dtmfStep{
				{0, 1, 0xFFFFFF00, tev(1, true, 400), false},
				{100 * ms, 1, 0x00000100, tev(2, true, 400), false},
			},
			want: []DTMFEvent{
				{Digit: '1', Event: 1, Duration: 50 * ms, SSRC: 1, Timestamp: 0xFFFFFF00, EndSeen: true},
				{Digit: '2', Event: 2, Duration: 50 * ms, SSRC: 1, Timestamp: 0x100, EndSeen: true},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runDTMF(tc.steps)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d events %+v, want %d", len(got), got, len(tc.want))
			}
			for i := range got {
				g := got[i]
				g.Start = time.Time{}
				if g != tc.want[i] {
					t.Errorf("event %d:\n got %+v\nwant %+v", i, g, tc.want[i])
				}
			}
		})
	}
}

func TestDTMFStartTime(t *testing.T) {
	var r DTMFReceiver
	t0 := time.Unix(50, 0)
	r.Push(1, 10, tev(5, false, 160), t0, nil)
	if !r.Pending() {
		t.Fatal("not pending")
	}
	out := r.Push(1, 10, tev(5, true, 320), t0.Add(40*time.Millisecond), nil)
	if len(out) != 1 || !out[0].Start.Equal(t0) || r.Pending() {
		t.Fatalf("%+v", out)
	}
}

// FuzzTelephoneEvent drives the parser and receiver with arbitrary packet
// sequences: no panics, digits only from 0-15, at most one event per
// (SSRC, timestamp).
func FuzzTelephoneEvent(f *testing.F) {
	f.Add([]byte{5, 0x0A, 0, 160, 5, 0x8A, 3, 32, 5, 0x8A, 3, 32})
	f.Add([]byte{16, 0x80, 0, 0})
	f.Add([]byte{1, 0, 0xFF, 0xFF, 1, 0x80, 0, 1})
	f.Fuzz(func(t *testing.T, data []byte) {
		var (
			r   DTMFReceiver
			out []DTMFEvent
		)
		now := time.Unix(0, 0)
		seen := map[eventKey]bool{}
		for i := 0; i+4 <= len(data); i += 4 {
			ev, err := ParseTelephoneEvent(data[i : i+4])
			if err != nil {
				t.Fatal(err)
			}
			ts := uint32(binary.BigEndian.Uint16(data[i+2:])) >> 4 // vary keys
			ssrc := uint32(data[i] & 1)
			now = now.Add(time.Duration(data[i+1]) * 10 * time.Millisecond)
			out = r.Push(ssrc, ts, ev, now, out[:0])
			out = r.Poll(now, out)
			for _, e := range out {
				if e.Event > 15 || e.Digit != digits[e.Event] {
					t.Fatalf("bad event %+v", e)
				}
				k := eventKey{e.SSRC, e.Timestamp}
				if seen[k] {
					t.Fatalf("event %+v emitted twice", e)
				}
				seen[k] = true
			}
		}
		_, _ = ParseTelephoneEvent(data)
	})
}
