package sdp

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	psdp "github.com/pion/sdp/v3"
)

// rtpmap is one payload type mapping of a media line.
type rtpmap struct {
	pt    uint8
	name  string // as written; compare with strings.EqualFold
	rate  uint32
	chans string
	fmtp  string
	known bool // an a=rtpmap line exists (static types may omit it)
}

// remoteMedia is the part of a peer's m-line the negotiation needs.
type remoteMedia struct {
	media   string
	port    int
	protos  []string
	formats []string
	maps    []rtpmap // one per numeric format, in m-line order
	addr    netip.Addr
	hasAddr bool
	dir     Direction
	ptime   int
}

// remoteDesc is a parsed peer SDP.
type remoteDesc struct {
	media []remoteMedia
}

// parseRemote parses a peer SDP. It fails only when the body is not SDP;
// problems with individual m-lines are left for the negotiation to judge.
func parseRemote(b []byte) (*remoteDesc, error) {
	if len(b) == 0 {
		return nil, fmt.Errorf("%w: empty body", ErrMalformed)
	}
	if len(b) > MaxSize {
		return nil, fmt.Errorf("%w: %d bytes exceeds %d", ErrMalformed, len(b), MaxSize)
	}
	body, mnames := normalise(b)
	var sd psdp.SessionDescription
	if err := sd.Unmarshal(body); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMalformed, err)
	}

	sessAddr, sessHasAddr := connAddr(sd.ConnectionInformation)
	sessDir := SendRecv
	for _, a := range sd.Attributes {
		if d, ok := parseDirection(a.Key); ok {
			sessDir = d
		}
	}

	if len(mnames) != len(sd.MediaDescriptions) {
		return nil, fmt.Errorf("%w: m-line count mismatch", ErrMalformed)
	}
	rd := &remoteDesc{media: make([]remoteMedia, 0, len(sd.MediaDescriptions))}
	for i, md := range sd.MediaDescriptions {
		if md == nil {
			return nil, fmt.Errorf("%w: empty m-line", ErrMalformed)
		}
		rm := remoteMedia{
			media:   mnames[i].media,
			port:    md.MediaName.Port.Value,
			protos:  mnames[i].protos,
			formats: md.MediaName.Formats,
			addr:    sessAddr,
			hasAddr: sessHasAddr,
			dir:     sessDir,
		}
		if md.ConnectionInformation != nil {
			// Media-level c= wins over the session-level one.
			rm.addr, rm.hasAddr = connAddr(md.ConnectionInformation)
		}
		for _, a := range md.Attributes {
			if d, ok := parseDirection(a.Key); ok {
				rm.dir = d
			}
			if a.Key == "ptime" {
				if v, err := strconv.Atoi(strings.TrimSpace(a.Value)); err == nil && v > 0 && v <= 1000 {
					rm.ptime = v
				}
			}
		}
		rm.maps = mediaMaps(md)
		rd.media = append(rd.media, rm)
	}
	return rd, nil
}

// mname is the media and transport of an m-line as the peer wrote them.
type mname struct {
	media  string
	protos []string
}

// pionMedia and pionProtos are the tokens pion/sdp accepts on an m-line.
var (
	pionMedia  = []string{"audio", "video", "text", "application", "message"}
	pionProtos = []string{"UDP", "RTP", "AVP", "SAVP", "SAVPF", "TLS", "DTLS", "SCTP", "AVPF", "TCP", "MSRP", "BFCP", "UDT", "IX", "MRCPv2", "FEC"}
)

// normalise prepares a peer body for pion/sdp, which is stricter than SIP
// peers. It terminates every line with CRLF, drops blank lines, trailing junk
// and line types pion does not know, puts the lines of each section into the
// RFC 4566 order pion insists on, supplies a missing s= or t=, and replaces
// m-line media or transport tokens pion rejects (such as "m=image 5004 udptl
// t38" in a fax re-INVITE) with placeholders. The original m-line tokens are
// returned so they can be restored.
func normalise(b []byte) ([]byte, []mname) {
	var (
		sections [][]string // [0] is the session section, then one per m-line
		mnames   []mname
	)
	sections = append(sections, nil)
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimRight(line, " \t\r\x00")
		if len(line) < 2 || line[1] != '=' {
			continue
		}
		if line[0] == 'm' {
			fields := strings.Fields(line[2:])
			mn := mname{}
			if len(fields) >= 3 {
				mn = mname{media: fields[0], protos: strings.Split(fields[2], "/")}
				if !slices.Contains(pionMedia, fields[0]) {
					fields[0] = "application"
				}
				for _, p := range mn.protos {
					if !slices.Contains(pionProtos, p) {
						fields[2] = "UDP"
						break
					}
				}
				line = "m=" + strings.Join(fields, " ")
			}
			mnames = append(mnames, mn)
			sections = append(sections, []string{line})
			continue
		}
		cur := len(sections) - 1
		if rank(line[0], cur == 0) < 0 {
			continue
		}
		sections[cur] = append(sections[cur], line)
	}

	sess := sections[0]
	if !hasType(sess, 's') {
		sess = append(sess, "s=-")
	}
	if !hasType(sess, 't') {
		sess = append(sess, "t=0 0")
	}
	sections[0] = sess

	var out strings.Builder
	out.Grow(len(b) + 32)
	for i, sec := range sections {
		session := i == 0
		slices.SortStableFunc(sec, func(a, b string) int {
			return rank(a[0], session) - rank(b[0], session)
		})
		for _, l := range sec {
			out.WriteString(l)
			out.WriteString("\r\n")
		}
	}
	return []byte(out.String()), mnames
}

// rank is the RFC 4566 position of a line type within its section, -1 for
// types that do not belong there.
func rank(t byte, session bool) int {
	order := "micbka"
	if session {
		order = "vosiuepcbtrzka"
	}
	return strings.IndexByte(order, t)
}

func hasType(lines []string, t byte) bool {
	for _, l := range lines {
		if l[0] == t {
			return true
		}
	}
	return false
}

// connAddr returns the address of a c= line when it is an IP literal.
func connAddr(ci *psdp.ConnectionInformation) (netip.Addr, bool) {
	if ci == nil || ci.Address == nil {
		return netip.Addr{}, false
	}
	a, err := netip.ParseAddr(strings.TrimSpace(ci.Address.Address))
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// mediaMaps resolves every numeric format of an m-line to its rtpmap and
// fmtp, falling back to the static table for 0 (PCMU) and 8 (PCMA).
func mediaMaps(md *psdp.MediaDescription) []rtpmap {
	maps := make([]rtpmap, 0, len(md.MediaName.Formats))
	for _, f := range md.MediaName.Formats {
		pt, err := strconv.ParseUint(f, 10, 7)
		if err != nil {
			continue
		}
		m := rtpmap{pt: uint8(pt)}
		switch m.pt {
		case PCMU.PT():
			m.name, m.rate = "PCMU", 8000
		case PCMA.PT():
			m.name, m.rate = "PCMA", 8000
		}
		maps = append(maps, m)
	}
	for _, a := range md.Attributes {
		switch a.Key {
		case "rtpmap":
			pt, rest, ok := splitPT(a.Value)
			if !ok {
				continue
			}
			parts := strings.Split(strings.TrimSpace(rest), "/")
			if len(parts) < 2 {
				continue
			}
			rate, err := strconv.ParseUint(parts[1], 10, 32)
			if err != nil {
				continue
			}
			for i := range maps {
				if maps[i].pt == pt {
					maps[i].name, maps[i].rate, maps[i].known = parts[0], uint32(rate), true
					if len(parts) > 2 {
						maps[i].chans = parts[2]
					}
				}
			}
		case "fmtp":
			pt, rest, ok := splitPT(a.Value)
			if !ok {
				continue
			}
			for i := range maps {
				if maps[i].pt == pt {
					maps[i].fmtp = strings.TrimSpace(rest)
				}
			}
		}
	}
	return maps
}

// splitPT splits "101 telephone-event/8000" into 101 and the rest.
func splitPT(v string) (uint8, string, bool) {
	v = strings.TrimSpace(v)
	i := strings.IndexAny(v, " \t")
	if i <= 0 {
		return 0, "", false
	}
	pt, err := strconv.ParseUint(v[:i], 10, 7)
	if err != nil {
		return 0, "", false
	}
	return uint8(pt), v[i+1:], true
}

// isAudioRTP reports whether the m-line is audio over plain RTP/AVP (or the
// compatible RTP/AVPF) with a usable port.
func (m *remoteMedia) isAudioRTP() bool {
	if !strings.EqualFold(m.media, "audio") || m.port <= 0 || m.port > 65535 {
		return false
	}
	proto := strings.ToUpper(strings.Join(m.protos, "/"))
	return proto == "RTP/AVP" || proto == "RTP/AVPF"
}

// codecPT returns the payload type the peer uses for c on this m-line.
func (m *remoteMedia) codecPT(c Codec) (uint8, bool) {
	for _, r := range m.maps {
		if r.rate == 8000 && strings.EqualFold(r.name, c.String()) && (r.chans == "" || r.chans == "1") {
			return r.pt, true
		}
	}
	return 0, false
}

// dtmf returns the peer's telephone-event/8000 payload type and fmtp. When
// several are offered, one whose events include 0-15 wins.
func (m *remoteMedia) dtmf() (uint8, string, bool) {
	var (
		best    rtpmap
		found   bool
		bestAll bool
	)
	for _, r := range m.maps {
		if !r.known || r.rate != 8000 || !strings.EqualFold(r.name, "telephone-event") {
			continue
		}
		all := coversDigits(r.fmtp)
		if !found || (all && !bestAll) {
			best, found, bestAll = r, true, all
		}
	}
	return best.pt, best.fmtp, found
}

// coversDigits reports whether an RFC 4733 event list includes events 0-15.
// An absent list means 0-15 (RFC 4733 section 2.4.1).
func coversDigits(fmtp string) bool {
	fmtp = strings.ReplaceAll(fmtp, " ", "")
	if fmtp == "" {
		return true
	}
	var have [16]bool
	for part := range strings.SplitSeq(fmtp, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil {
			continue
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil {
				continue
			}
		}
		for e := max(a, 0); e <= b && e < 16; e++ {
			have[e] = true
		}
	}
	for _, h := range have {
		if !h {
			return false
		}
	}
	return true
}

// held reports whether the connection address is the RFC 2543 hold address.
func (m *remoteMedia) held() bool {
	return m.hasAddr && m.addr.IsUnspecified()
}

// effectiveDir is the peer's direction with c=0.0.0.0 removing the receive half.
func (m *remoteMedia) effectiveDir() Direction {
	if !m.held() {
		return m.dir
	}
	switch m.dir {
	case SendRecv:
		return SendOnly
	case RecvOnly:
		return Inactive
	default:
		return m.dir
	}
}
