// Package netem impairs UDP traffic for chaos tests: loss (independent and in bursts),
// duplication, reordering, delay with jitter, corruption (bit flips), truncation, a
// blackhole for a period, a packet-rate policer and a free-form Mangle hook. All
// randomness comes from a seeded generator, so a Link given the same seed and the same
// packets (at the same times, for the rate policer) makes the same decisions.
//
// A Link is one direction of impairment. Link.Process is the pure decision step (unit
// tested with an explicit clock); the two carriers below schedule its Deliveries in real
// time.
//
// # Two ways to put a Link between the edge and the simulated trunk
//
// Wrap (Conn) wraps a net.PacketConn: writes go through the "out" Link and reads through
// the "in" Link. test/simtrunk accepts such a wrapper for its SIP socket (Options.WrapSIP)
// and for each call's RTP socket (Options.WrapRTP). This is the design the chaos suite
// uses for RTP and for most SIP cases, because it changes nothing the edge can see: the
// trunk keeps its address, its SDP and its single RTP source, so the edge's strict
// latching (ADR 0023) and source filter (ADR 0007) behave exactly as with a clean
// network, and both directions of every dialog (requests, responses, in-dialog requests
// from either side) cross the impaired socket.
//
// Proxy is a standalone UDP relay for when the far end cannot be wrapped (a real SBC, a
// SIPp instance): it listens on its own address, and for every client source it opens
// one upstream socket that stays the client's stable source towards the server, so the
// server sees one peer per client and replies reach the right client. For SIP between
// the edge and simtrunk through a Proxy:
//
//   - point the edge's trunk at Proxy.Addr() (its IP must be the trunk host the edge
//     allows; on loopback any 127.0.0.x works);
//   - run simtrunk with SendToSource so its in-dialog requests go back through the proxy,
//     and add rport to the edge's Via (UpstreamRewrite: ReplaceAll(edge+";branch=",
//     edge+";rport;branch=")) so its responses do too: without rport sipgo answers to the
//     Via address, around the proxy, and the edge drops them (unknown source);
//   - rewrite simtrunk's own "ip:port" in its messages to the proxy's (ClientRewrite
//     with ReplaceAll), so that its Contact, and with it the edge's ACK, BYE and
//     re-INVITE, targets the proxy rather than the trunk directly.
//
// The proxy rewrites nothing else. SDP is left alone: media keeps flowing directly
// between the edge and simtrunk (impair it with WrapRTP), because relaying RTP through a
// proxy would make the RTP source differ from the SDP address and the edge's strict
// latching would rightly refuse it unless the proxy also rewrote c= and m= lines.
package netem
