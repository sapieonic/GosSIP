package dialog

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"net"
	"net/netip"
	"strconv"
	"strings"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
)

const contentTypeSDP = "application/sdp"

// leg is the remote side of one (early or confirmed) dialog: the trunk's
// tag, its remote target and route set (RFC 3261 §12.1.2), and where
// requests on it are actually sent (PA-1).
type leg struct {
	tag    string
	target siplib.Uri
	routes []siplib.Uri
	dest   netip.AddrPort
	// redial is where requests go once the connection to dest is closed:
	// set on inbound TCP calls only (sendDest).
	redial netip.AddrPort

	// remote CSeq of requests received on this leg (RFC 3261 §12.2.2)
	remoteCSeq    uint32
	remoteCSeqSet bool
	// lastRSeq of reliable provisionals PRACKed on this leg (RFC 3262)
	lastRSeq uint32
}

// legFromResponse builds the leg a dialog-creating response (1xx with a To
// tag, or 2xx) establishes: remote target from Contact (else the
// Request-URI), route set from Record-Route in reverse.
func (d *dialog) legFromResponse(res *siplib.Response) *leg {
	lg := &leg{tag: toTag(res), target: d.requestURI}
	if c := res.Contact(); c != nil && c.Address.Host != "" {
		lg.target = *c.Address.Clone()
	}
	rr := routeValues(res, "Record-Route")
	for i := len(rr) - 1; i >= 0; i-- {
		lg.routes = append(lg.routes, rr[i])
	}
	lg.dest = d.destFor(lg)
	return lg
}

// refreshTarget applies a target refresh (RFC 3261 §12.2.1.2 and §12.2.2,
// RFC 3311 §5): the Contact of m, a re-INVITE or UPDATE from the trunk we
// accept or the 2xx to ours, becomes the remote target, the Request-URI of
// the next requests on the leg. Where they are sent does not change: the
// destination stays pinned (PA-1).
func (d *dialog) refreshTarget(m interface{ Contact() *siplib.ContactHeader }) {
	if d.leg == nil {
		return
	}
	if c := m.Contact(); c != nil && c.Address.Host != "" {
		d.leg.target = *c.Address.Clone()
	}
}

// destFor picks where requests on lg go: the next hop (first route, else
// the remote target) when it is an IP literal among the trunk's pinned
// addresses, otherwise the address the INVITE went to. Hostnames are never
// resolved and other addresses are never used (PA-1, PA-9).
func (d *dialog) destFor(lg *leg) netip.AddrPort {
	hop := lg.target
	if len(lg.routes) > 0 {
		hop = lg.routes[0]
	}
	ip, err := netip.ParseAddr(strings.Trim(hop.Host, "[]"))
	if err != nil {
		return d.dest
	}
	ip = ip.Unmap()
	for _, a := range d.target.Addrs {
		if a.Unmap() == ip {
			port := hop.Port
			if port <= 0 || port > 65535 {
				port = 5060
			}
			return netip.AddrPortFrom(ip, uint16(port))
		}
	}
	return d.dest
}

// routeValues parses every Record-Route (or Route) value of m, including
// comma-joined ones.
func routeValues(m siplib.Message, name string) []siplib.Uri {
	var out []siplib.Uri
	for _, h := range m.GetHeaders(name) {
		v := h.Value()
		for len(v) > 0 {
			var item string
			item, v = splitAddrList(v)
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			var u siplib.Uri
			params := siplib.NewParams()
			if _, err := siplib.ParseAddressValue(item, &u, &params); err == nil && u.Host != "" {
				out = append(out, u)
			}
		}
	}
	return out
}

// splitAddrList cuts the first element of a comma-separated name-addr list,
// ignoring commas inside <...> and quotes.
func splitAddrList(v string) (item, rest string) {
	inQuote, inAngle := false, false
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c == '\\' && inQuote:
			i++
		case c == '"':
			inQuote = !inQuote
		case c == '<' && !inQuote:
			inAngle = true
		case c == '>' && !inQuote:
			inAngle = false
		case c == ',' && !inQuote && !inAngle:
			return v[:i], v[i+1:]
		}
	}
	return v, ""
}

func toTag(m siplib.Message) string {
	if to := m.To(); to != nil {
		t, _ := to.Params.Get("tag")
		return t
	}
	return ""
}

func fromTag(m siplib.Message) string {
	if f := m.From(); f != nil {
		t, _ := f.Params.Get("tag")
		return t
	}
	return ""
}

func callIDOf(m siplib.Message) string {
	if c := m.CallID(); c != nil {
		return c.Value()
	}
	return ""
}

// hasSDP reports whether m carries an SDP body.
func hasSDP(m siplib.Message) bool {
	if len(m.Body()) == 0 {
		return false
	}
	hs := m.GetHeaders("Content-Type")
	if len(hs) == 0 {
		hs = m.GetHeaders("c")
	}
	if len(hs) == 0 {
		return true // a body without Content-Type: try it as SDP
	}
	v, _, _ := strings.Cut(hs[0].Value(), ";")
	return strings.EqualFold(strings.TrimSpace(v), contentTypeSDP)
}

// newVia returns a Via for t with ExternalIP and our listening port, and a
// fresh branch. Setting sent-by ourselves means sipgo never rewrites it
// after we hand the request over.
func (d *dialog) newVia() *siplib.ViaHeader {
	a := d.l.net.advertised(d.transport)
	v := &siplib.ViaHeader{
		ProtocolName:    "SIP",
		ProtocolVersion: "2.0",
		Transport:       string(d.transport),
		Host:            a.Addr().String(),
		Port:            int(a.Port()),
		Params:          siplib.NewParams(),
	}
	v.Params.Add("branch", core.NewSIPBranch())
	return v
}

func maxForwards() *siplib.MaxForwardsHeader {
	m := siplib.MaxForwardsHeader(70)
	return &m
}

func setDest(req *siplib.Request, t sip.Transport, dest netip.AddrPort) {
	req.SetTransport(string(t))
	req.SetDestination(net.JoinHostPort(dest.Addr().Unmap().String(), strconv.Itoa(int(dest.Port()))))
}

// newRequestOn builds an in-dialog request on lg with the next local CSeq
// (RFC 3261 §12.2.1.1). Every header sipgo would add is present, so the
// request is never modified after it is handed to the stack.
func (d *dialog) newRequestOn(lg *leg, method siplib.RequestMethod) *siplib.Request {
	d.localCSeq++
	req := siplib.NewRequest(method, *lg.target.Clone())
	req.AppendHeader(d.newVia())
	req.AppendHeader(maxForwards())
	for i := range lg.routes {
		req.AppendHeader(&siplib.RouteHeader{Address: *lg.routes[i].Clone()})
	}
	req.AppendHeader(d.fromHeader())
	req.AppendHeader(d.toHeader(lg.tag))
	cid := siplib.CallIDHeader(d.key.callID)
	req.AppendHeader(&cid)
	req.AppendHeader(&siplib.CSeqHeader{SeqNo: d.localCSeq, MethodName: method})
	req.SetBody(nil)
	setDest(req, d.transport, d.sendDest(lg))
	return req
}

// sendDest is where a request on lg goes now. An inbound TCP call uses the
// caller's connection while it is open; a caller (an SBC) may close it
// after the INVITE transaction, and then our requests open a new
// connection to the caller's IP at its Contact port (RFC 3261 §18.2.1:
// a request is not tied to the connection of an earlier one).
func (d *dialog) sendDest(lg *leg) netip.AddrPort {
	if !lg.redial.IsValid() || d.l.net.connAlive(d.transport, lg.dest) {
		return lg.dest
	}
	return lg.redial
}

// buildAck2xx builds the ACK for a 2xx to inv, our INVITE with CSeq seq,
// on lg (RFC 3261 §13.2.2.4): its CSeq is the INVITE's, whatever was sent
// in between (PRACK, LE §2.6 item 2), it carries the INVITE's
// credentials, and it goes where the INVITE went (sendDest).
func (d *dialog) buildAck2xx(lg *leg, seq uint32, inv *siplib.Request) *siplib.Request {
	ack := siplib.NewRequest(siplib.ACK, *lg.target.Clone())
	ack.AppendHeader(d.newVia())
	ack.AppendHeader(maxForwards())
	for i := range lg.routes {
		ack.AppendHeader(&siplib.RouteHeader{Address: *lg.routes[i].Clone()})
	}
	ack.AppendHeader(d.fromHeader())
	ack.AppendHeader(d.toHeader(lg.tag))
	cid := siplib.CallIDHeader(d.key.callID)
	ack.AppendHeader(&cid)
	ack.AppendHeader(&siplib.CSeqHeader{SeqNo: seq, MethodName: siplib.ACK})
	copyCredentials(ack, inv)
	ack.SetBody(nil)
	setDest(ack, d.transport, d.sendDest(lg))
	return ack
}

// buildAckNon2xx builds the transaction-level ACK for a final non-2xx
// response that arrived after the INVITE transaction was gone (RFC 3261
// §17.1.1.3): same top Via (branch) as the INVITE, To from the response.
func buildAckNon2xx(inv *siplib.Request, res *siplib.Response) *siplib.Request {
	ack := siplib.NewRequest(siplib.ACK, *inv.Recipient.Clone())
	if v := inv.Via(); v != nil {
		ack.AppendHeader(v.Clone())
	}
	ack.AppendHeader(maxForwards())
	for _, r := range inv.GetHeaders("Route") {
		ack.AppendHeader(siplib.HeaderClone(r))
	}
	if f := inv.From(); f != nil {
		ack.AppendHeader(siplib.HeaderClone(f))
	}
	if to := res.To(); to != nil {
		ack.AppendHeader(siplib.HeaderClone(to))
	}
	if c := inv.CallID(); c != nil {
		ack.AppendHeader(siplib.HeaderClone(c))
	}
	if cs := inv.CSeq(); cs != nil {
		ack.AppendHeader(&siplib.CSeqHeader{SeqNo: cs.SeqNo, MethodName: siplib.ACK})
	}
	ack.SetBody(nil)
	ack.SetTransport(inv.Transport())
	ack.SetDestination(inv.Destination())
	return ack
}

// buildCancel builds the CANCEL for inv (RFC 3261 §9.1): same Request-URI,
// top Via, Route, From, To, Call-ID and CSeq number, plus our Reason.
func buildCancel(inv *siplib.Request, reason sip.Reason) *siplib.Request {
	c := siplib.NewRequest(siplib.CANCEL, *inv.Recipient.Clone())
	if v := inv.Via(); v != nil {
		c.AppendHeader(v.Clone())
	}
	c.AppendHeader(maxForwards())
	for _, r := range inv.GetHeaders("Route") {
		c.AppendHeader(siplib.HeaderClone(r))
	}
	if f := inv.From(); f != nil {
		c.AppendHeader(siplib.HeaderClone(f))
	}
	if to := inv.To(); to != nil {
		c.AppendHeader(siplib.HeaderClone(to))
	}
	if cid := inv.CallID(); cid != nil {
		c.AppendHeader(siplib.HeaderClone(cid))
	}
	if cs := inv.CSeq(); cs != nil {
		c.AppendHeader(&siplib.CSeqHeader{SeqNo: cs.SeqNo, MethodName: siplib.CANCEL})
	}
	if reason.Protocol != "" {
		c.AppendHeader(reason.Header())
	}
	c.SetBody(nil)
	c.SetTransport(inv.Transport())
	c.SetDestination(inv.Destination())
	return c
}

// rebuildWithAuth copies a request we sent, with a fresh Via branch, the
// next CSeq and the given Authorization or Proxy-Authorization header
// (RFC 3261 §22.2: same Call-ID, CSeq incremented).
func (d *dialog) rebuildWithAuth(prev *siplib.Request, auth siplib.Header) *siplib.Request {
	req := prev.Clone()
	req.RemoveHeader("Via")
	req.PrependHeader(d.newVia())
	req.RemoveHeader("Authorization")
	req.RemoveHeader("Proxy-Authorization")
	if auth != nil {
		req.AppendHeader(auth)
	}
	d.localCSeq++
	req.ReplaceHeader(&siplib.CSeqHeader{SeqNo: d.localCSeq, MethodName: req.Method})
	return req
}

func (d *dialog) fromHeader() *siplib.FromHeader {
	f := &siplib.FromHeader{Address: *d.fromURI.Clone(), Params: siplib.NewParams()}
	f.Params.Add("tag", d.key.localTag)
	return f
}

func (d *dialog) toHeader(tag string) *siplib.ToHeader {
	t := &siplib.ToHeader{Address: *d.toURI.Clone(), Params: siplib.NewParams()}
	if tag != "" {
		t.Params.Add("tag", tag)
	}
	return t
}

// --- random identifiers ---

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// randomCSeq returns a random initial CSeq in [1, 2^16], well below 2^31
// (RFC 3261 §8.1.1.5).
func randomCSeq() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])%(1<<16) + 1
}
