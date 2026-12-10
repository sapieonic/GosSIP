package sdp

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	psdp "github.com/pion/sdp/v3"
)

const (
	originUser  = "gossip"
	sessionName = "gossip"
	ptimeMS     = "20"
	dtmfFmtp    = "0-15"
)

// Session is our side of one SDP offer/answer relationship (one dialog). It
// remembers the last body we sent so that re-offers are answered with the
// same SDP, and increments the o= version only when the body changes
// (RFC 3264 section 8, PA-3).
//
// A Session is not safe for concurrent use; the dialog that owns it
// serialises access.
type Session struct {
	local   netip.AddrPort
	id      uint64
	version uint64

	last    []byte     // last body we sent; nil before the first
	dtmfPT  uint8      // telephone-event PT in last; 0 for none
	offered []Codec    // codecs in our last offer
	neg     Negotiated // last successful negotiation
	hasNeg  bool
}

// NewSession returns a Session advertising local (the external IP and our RTP
// port) in o= and c=. sessID is the o= session id; 0 picks a random one.
func NewSession(local netip.AddrPort, sessID uint64) *Session {
	if sessID == 0 {
		sessID = randomID()
	}
	return &Session{local: local, id: sessID, version: sessID}
}

// randomID returns a random positive 62-bit id (fits any SDP parser's int64).
func randomID() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint64(b[:])>>2 | 1
}

// Current returns the last body we sent (nil before any). Use it for the 200
// OK to a re-INVITE without SDP, where our current SDP becomes the offer.
func (s *Session) Current() []byte { return bytes.Clone(s.last) }

// Negotiated returns the last successful negotiation.
func (s *Session) Negotiated() (Negotiated, bool) { return s.neg, s.hasNeg }

// Offer returns our offer with the given codecs (non-G.711 entries ignored;
// none means DefaultCodecs), telephone-event/8000 on PT 101, ptime 20 and
// sendrecv.
func (s *Session) Offer(codecs []Codec) []byte {
	cs := filterCodecs(codecs)
	s.offered = cs
	return s.send([]mline{{
		audio: true, port: int(s.local.Port()), proto: []string{"RTP", "AVP"},
		codecs: codecPTs(cs), dtmfPT: DefaultDTMFPT, dtmfFmtp: dtmfFmtp, dir: SendRecv,
	}})
}

// ApplyAnswer reads the peer's answer to our last offer. It fails with
// ErrNoG711 when the answer selects none of the codecs we offered. The
// Session's state changes only on success.
func (s *Session) ApplyAnswer(answer []byte) (Negotiated, error) {
	rd, err := parseRemote(answer)
	if err != nil {
		return Negotiated{}, err
	}
	offered := s.offered
	if offered == nil {
		offered = DefaultCodecs
	}
	for i := range rd.media {
		m := &rd.media[i]
		if !m.isAudioRTP() {
			continue
		}
		// The answer lists what it accepts; take its first codec we offered.
		for _, r := range m.maps {
			c, ok := g711ByName(r)
			if !ok || !containsCodec(offered, c) {
				continue
			}
			if !m.hasAddr {
				return Negotiated{}, fmt.Errorf("%w: audio stream without connection address", ErrMalformed)
			}
			n := negotiated(m, c, r.pt, SendRecv)
			if n.DTMFPT != 0 && s.dtmfPT != 0 && n.DTMFPT != s.dtmfPT {
				n.OfferedDTMFPT = s.dtmfPT
			}
			s.neg, s.hasNeg = n, true
			return n, nil
		}
	}
	return Negotiated{}, ErrNoG711
}

// Answer answers a peer offer (initial or re-offer). The first audio m-line
// with a G.711 codec is accepted; every other m-line is answered with port 0.
// The codec is chosen by prefs (none means DefaultCodecs), not by the order
// of the offer, except that a re-offer keeps the codec already in use when it
// is still offered. Our direction mirrors the offer's. On error the Session
// is unchanged, so a failed re-INVITE leaves the call on its old media.
func (s *Session) Answer(offer []byte, prefs []Codec) ([]byte, Negotiated, error) {
	rd, err := parseRemote(offer)
	if err != nil {
		return nil, Negotiated{}, err
	}
	prefs = filterCodecs(prefs)
	if s.hasNeg {
		prefs = append([]Codec{s.neg.Codec}, prefs...)
	}

	chosen := -1
	var (
		codec Codec
		pt    uint8
	)
	for i := range rd.media {
		m := &rd.media[i]
		if !m.isAudioRTP() {
			continue
		}
		for _, c := range prefs {
			if p, ok := m.codecPT(c); ok {
				chosen, codec, pt = i, c, p
				break
			}
		}
		if chosen >= 0 {
			break
		}
	}
	if chosen < 0 {
		return nil, Negotiated{}, ErrNoG711
	}
	m := &rd.media[chosen]
	if !m.hasAddr {
		return nil, Negotiated{}, fmt.Errorf("%w: audio stream without connection address", ErrMalformed)
	}

	n := negotiated(m, codec, pt, m.effectiveDir().Mirror())
	lines := make([]mline, len(rd.media))
	for i := range rd.media {
		r := &rd.media[i]
		if i != chosen {
			lines[i] = rejected(r)
			continue
		}
		ml := mline{
			audio: true, port: int(s.local.Port()), proto: r.protos,
			codecs: []ptCodec{{pt: pt, c: codec}}, dir: n.Direction,
		}
		if dpt, fmtp, ok := r.dtmf(); ok {
			ml.dtmfPT, ml.dtmfFmtp = dpt, answerFmtp(fmtp)
		}
		lines[i] = ml
	}
	body := s.send(lines)
	s.neg, s.hasNeg = n, true
	return body, n, nil
}

// negotiated fills a Negotiated from the chosen m-line.
func negotiated(m *remoteMedia, c Codec, pt uint8, ours Direction) Negotiated {
	n := Negotiated{
		Codec:           c,
		PT:              pt,
		Remote:          netip.AddrPortFrom(m.addr, uint16(m.port)),
		Direction:       ours,
		RemoteDirection: m.effectiveDir(),
		Hold:            m.held() || m.dir == SendOnly || m.dir == Inactive,
		Ptime:           m.ptime,
	}
	if dpt, _, ok := m.dtmf(); ok {
		n.DTMFPT = dpt
	}
	return n
}

// answerFmtp echoes the two common event lists and falls back to 0-15.
func answerFmtp(offered string) string {
	switch strings.ReplaceAll(offered, " ", "") {
	case "0-16":
		return "0-16"
	default:
		return dtmfFmtp
	}
}

func g711ByName(r rtpmap) (Codec, bool) {
	if r.rate != 8000 || (r.chans != "" && r.chans != "1") {
		return 0, false
	}
	switch {
	case strings.EqualFold(r.name, "PCMA"):
		return PCMA, true
	case strings.EqualFold(r.name, "PCMU"):
		return PCMU, true
	}
	return 0, false
}

func filterCodecs(cs []Codec) []Codec {
	out := make([]Codec, 0, 2)
	for _, c := range cs {
		if c.Valid() && !containsCodec(out, c) {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		out = append(out, DefaultCodecs...)
	}
	return out
}

func containsCodec(cs []Codec, c Codec) bool {
	for _, x := range cs {
		if x == c {
			return true
		}
	}
	return false
}

// ptCodec is one G.711 payload type of our m-line.
type ptCodec struct {
	pt uint8
	c  Codec
}

func codecPTs(cs []Codec) []ptCodec {
	out := make([]ptCodec, len(cs))
	for i, c := range cs {
		out[i] = ptCodec{pt: c.PT(), c: c}
	}
	return out
}

// mline is one m-line of our SDP.
type mline struct {
	audio    bool // false: a rejected line copied from the offer
	media    string
	port     int
	proto    []string
	formats  []string  // rejected lines only
	codecs   []ptCodec // G.711 payload types, in order
	dtmfPT   uint8     // 0: none
	dtmfFmtp string
	dir      Direction
}

func rejected(r *remoteMedia) mline {
	formats := r.formats
	if len(formats) == 0 {
		formats = []string{"0"}
	}
	proto := r.protos
	if len(proto) == 0 {
		proto = []string{"RTP", "AVP"}
	}
	media := r.media
	if media == "" {
		media = "audio"
	}
	return mline{media: media, proto: proto, formats: formats}
}

// send renders lines, bumps the o= version when the body differs from the
// last one we sent, and remembers the result.
func (s *Session) send(lines []mline) []byte {
	body := s.render(lines, s.version)
	if s.last != nil && !bytes.Equal(body, s.last) {
		s.version++
		body = s.render(lines, s.version)
	}
	s.last = body
	s.dtmfPT = 0
	for _, l := range lines {
		if l.audio && l.dtmfPT != 0 {
			s.dtmfPT = l.dtmfPT
			break
		}
	}
	return bytes.Clone(body)
}

func (s *Session) render(lines []mline, version uint64) []byte {
	addrType := "IP4"
	if s.local.Addr().Is6() && !s.local.Addr().Is4In6() {
		addrType = "IP6"
	}
	addr := s.local.Addr().Unmap().String()
	sd := &psdp.SessionDescription{
		Version: 0,
		Origin: psdp.Origin{
			Username: originUser, SessionID: s.id, SessionVersion: version,
			NetworkType: "IN", AddressType: addrType, UnicastAddress: addr,
		},
		SessionName: psdp.SessionName(sessionName),
		ConnectionInformation: &psdp.ConnectionInformation{
			NetworkType: "IN", AddressType: addrType, Address: &psdp.Address{Address: addr},
		},
		TimeDescriptions: []psdp.TimeDescription{{Timing: psdp.Timing{}}},
	}
	for _, l := range lines {
		if !l.audio {
			sd.MediaDescriptions = append(sd.MediaDescriptions, &psdp.MediaDescription{
				MediaName: psdp.MediaName{Media: l.media, Port: psdp.RangedPort{Value: 0}, Protos: l.proto, Formats: l.formats},
			})
			continue
		}
		// LE §4: WithCodec appends to Formats, so leave Formats empty.
		md := &psdp.MediaDescription{
			MediaName: psdp.MediaName{Media: "audio", Port: psdp.RangedPort{Value: l.port}, Protos: l.proto},
		}
		for _, pc := range l.codecs {
			md.WithCodec(pc.pt, pc.c.String(), 8000, 0, "")
		}
		if l.dtmfPT != 0 {
			md.WithCodec(l.dtmfPT, "telephone-event", 8000, 0, l.dtmfFmtp)
		}
		md.WithValueAttribute("ptime", ptimeMS)
		md.WithPropertyAttribute(l.dir.String())
		sd.MediaDescriptions = append(sd.MediaDescriptions, md)
	}
	out, _ := sd.Marshal() // pion's Marshal never returns an error
	return out
}

// Offer returns an initial offer for local with the given codecs; see
// Session.Offer. Use a Session to answer later re-offers consistently.
func Offer(local netip.AddrPort, codecs []Codec, sessID uint64) []byte {
	return NewSession(local, sessID).Offer(codecs)
}

// Answer answers offer for local with the codec preference prefs; see
// Session.Answer. Use a Session to answer later re-offers consistently.
func Answer(offer []byte, local netip.AddrPort, prefs []Codec) ([]byte, Negotiated, error) {
	return NewSession(local, 0).Answer(offer, prefs)
}

// FormatPT is a small helper for logs: "8/PCMA".
func FormatPT(n Negotiated) string {
	return strconv.Itoa(int(n.PT)) + "/" + n.Codec.String()
}
