package simtrunk

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/pion/sdp/v3"
)

const (
	ptPCMU = 0
	ptPCMA = 8
	ptG729 = 18
	ptDTMF = 101
)

// sdpInfo is what the trunk needs from a peer's SDP.
type sdpInfo struct {
	Addr      netip.AddrPort
	PTs       []uint8
	DTMFPT    int // -1 when telephone-event was not offered
	Direction string
}

func (s sdpInfo) has(pt uint8) bool { return slices.Contains(s.PTs, pt) }

func (s sdpInfo) hasG711() bool { return s.has(ptPCMA) || s.has(ptPCMU) }

// audioPT returns the first non-telephone-event payload type.
func (s sdpInfo) audioPT() (uint8, bool) {
	for _, pt := range s.PTs {
		if int(pt) != s.DTMFPT {
			return pt, true
		}
	}
	return 0, false
}

var errNoAudio = errors.New("sdp: no audio media")

func parseSDP(body []byte) (sdpInfo, error) {
	var sd sdp.SessionDescription
	if err := sd.Unmarshal(body); err != nil {
		return sdpInfo{}, fmt.Errorf("sdp: %w", err)
	}
	info := sdpInfo{DTMFPT: -1, Direction: "sendrecv"}
	var conn string
	if sd.ConnectionInformation != nil && sd.ConnectionInformation.Address != nil {
		conn = sd.ConnectionInformation.Address.Address
	}
	for _, a := range sd.Attributes {
		if isDirection(a.Key) {
			info.Direction = a.Key
		}
	}
	for _, md := range sd.MediaDescriptions {
		if md.MediaName.Media != "audio" {
			continue
		}
		if md.ConnectionInformation != nil && md.ConnectionInformation.Address != nil {
			conn = md.ConnectionInformation.Address.Address
		}
		for _, a := range md.Attributes {
			if isDirection(a.Key) {
				info.Direction = a.Key
			}
		}
		for _, f := range md.MediaName.Formats {
			var pt uint8
			if _, err := fmt.Sscanf(f, "%d", &pt); err != nil {
				continue
			}
			info.PTs = append(info.PTs, pt)
			if c, err := sd.GetCodecForPayloadType(pt); err == nil && strings.EqualFold(c.Name, "telephone-event") {
				info.DTMFPT = int(pt)
			}
		}
		ip, err := netip.ParseAddr(conn)
		if err != nil {
			return sdpInfo{}, fmt.Errorf("sdp: connection address %q: %w", conn, err)
		}
		info.Addr = netip.AddrPortFrom(ip, uint16(md.MediaName.Port.Value))
		return info, nil
	}
	return sdpInfo{}, errNoAudio
}

func isDirection(k string) bool {
	switch k {
	case "sendrecv", "sendonly", "recvonly", "inactive":
		return true
	}
	return false
}

// mirrorDirection returns the answer direction for an offer direction.
func mirrorDirection(d string) string {
	switch d {
	case "sendonly":
		return "recvonly"
	case "recvonly":
		return "sendonly"
	case "inactive":
		return "inactive"
	default:
		return "sendrecv"
	}
}

// offerPTs returns the audio payload types the trunk offers for a codec.
func offerPTs(c Codec) []uint8 {
	switch c {
	case CodecPCMA:
		return []uint8{ptPCMA}
	case CodecPCMU:
		return []uint8{ptPCMU}
	case CodecNoG711:
		return []uint8{ptG729}
	default:
		return []uint8{ptPCMA, ptPCMU}
	}
}

// answerPT picks the audio payload type for an answer. ok is false when
// CodecAuto finds no G.711 in the offer.
func answerPT(c Codec, offer sdpInfo) (uint8, bool) {
	switch c {
	case CodecPCMA:
		return ptPCMA, true
	case CodecPCMU:
		return ptPCMU, true
	case CodecNoG711:
		return ptG729, true
	}
	if offer.has(ptPCMA) {
		return ptPCMA, true
	}
	if offer.has(ptPCMU) {
		return ptPCMU, true
	}
	return 0, false
}

// sdpBody describes the trunk's own SDP for one call.
type sdpBody struct {
	IP        netip.Addr
	Port      int
	SessID    uint64
	Version   uint64
	AudioPTs  []uint8
	DTMFPT    int // -1: none
	Direction string
}

func (b sdpBody) marshal() []byte {
	var s strings.Builder
	pts := make([]string, 0, len(b.AudioPTs)+1)
	for _, pt := range b.AudioPTs {
		pts = append(pts, fmt.Sprint(pt))
	}
	if b.DTMFPT >= 0 {
		pts = append(pts, fmt.Sprint(b.DTMFPT))
	}
	dir := b.Direction
	if dir == "" {
		dir = "sendrecv"
	}
	fmt.Fprintf(&s, "v=0\r\no=simtrunk %d %d IN IP4 %s\r\ns=simtrunk\r\nc=IN IP4 %s\r\nt=0 0\r\n", b.SessID, b.Version, b.IP, b.IP)
	fmt.Fprintf(&s, "m=audio %d RTP/AVP %s\r\n", b.Port, strings.Join(pts, " "))
	for _, pt := range b.AudioPTs {
		switch pt {
		case ptPCMA:
			s.WriteString("a=rtpmap:8 PCMA/8000\r\n")
		case ptPCMU:
			s.WriteString("a=rtpmap:0 PCMU/8000\r\n")
		case ptG729:
			s.WriteString("a=rtpmap:18 G729/8000\r\na=fmtp:18 annexb=no\r\n")
		}
	}
	if b.DTMFPT >= 0 {
		fmt.Fprintf(&s, "a=rtpmap:%d telephone-event/8000\r\na=fmtp:%d 0-15\r\n", b.DTMFPT, b.DTMFPT)
	}
	s.WriteString("a=ptime:20\r\na=" + dir + "\r\n")
	return []byte(s.String())
}
