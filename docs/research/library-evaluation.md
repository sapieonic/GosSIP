# Library evaluation

Status: research note for phases 1–3. Written 2026-12-08.
Toolchain used: `GOTOOLCHAIN=go1.27.4`.

Every snippet in this note was compiled and run with `go test -race` in a temporary scratch
module outside the repository, which has since been removed. Its tests ran real UDP and TCP on `127.0.0.1` against a fake trunk built
with sipgo. Statements marked **(source)** come from reading the library source in the module
cache, not from a test.

## 1. Decisions in brief

| Area | Decision |
|---|---|
| SIP stack | Use `github.com/emiago/sipgo` **v1.7.5** for parsing, transports, transactions, `Client` and `Server`. Write our own thin **dialog layer** in `internal/sip`. Do not use `DialogClientCache`/`DialogClientSession` on the production UAC path (see §2.6 for the defects that drive this). |
| diago | **Do not use.** Use sipgo directly with our own RTP layer on pion (§3). |
| RTP/RTCP/SDP | `pion/rtp` v1.10.6, `pion/rtcp` v1.2.20, `pion/sdp/v3` v3.0.20. We write the RFC 4733 parser, the jitter buffer, the paced sender and latching ourselves. |
| Media WS | `github.com/coder/websocket` v1.8.16. One writer goroutine with a bounded queue that drops the oldest frame (§5). |
| Digest | `github.com/icholy/digest` v1.2.0 (already pulled in by sipgo). Use it for the fake trunk's challenge checks too. |
| OpenAPI | Author `api/openapi.yaml` as **3.1**. Generate models and a strict `net/http` server with **oapi-codegen v2.9.0**, which handles 3.1. Validate requests at run time, and every request and response in tests, with **libopenapi-validator v0.16.5**. Validate callback and WS frame fixtures with **santhosh-tekuri/jsonschema/v6 v6.0.3** (draft 2020-12). Follow the spec-writing rules in §6.3. |
| govulncheck | v1.10.0 installs. In this container it cannot type-check the go1.27 standard library, and the proxy blocks `vuln.go.dev`. Run it in CI (§7). |
| SIPp | Installable: `apt-get update && apt-get install -y sip-tester` gives SIPp v3.7.2. A uac→uas smoke test passed. |
| OpenTelemetry export | OTel Go SDK v1.48.0 for traces and logs (metrics already on it), OTLP/HTTP exporters only (no gRPC), `contrib/bridges/otelslog` v0.21.1 for logs, no `otelhttp`; our own bounded batch processor (§9). |

### Pinned versions

| Module | Version | Published | Licence |
|---|---|---|---|
| github.com/emiago/sipgo | v1.7.5 | 2026-12-05 | BSD-2-Clause |
| github.com/icholy/digest | v1.2.0 | 2026-07-28 | MIT |
| github.com/pion/rtp | v1.10.6 | 2026-10-20 | MIT |
| github.com/pion/rtcp | v1.2.20 | 2026-10-21 | MIT |
| github.com/pion/sdp/v3 | v3.0.20 | 2026-09-15 | MIT |
| github.com/coder/websocket | v1.8.16 | 2026-12-04 | ISC |
| github.com/oapi-codegen/oapi-codegen/v2 (tool) | v2.9.0 | 2026-11-21 | Apache-2.0 |
| github.com/oapi-codegen/runtime | v1.10.0 | 2026-12-05 | Apache-2.0 |
| github.com/pb33f/libopenapi-validator | v0.16.5 | 2026-11-19 | MIT |
| github.com/pb33f/libopenapi | v0.43.2 | (dependency of the above) | MIT |
| github.com/santhosh-tekuri/jsonschema/v6 | v6.0.3 | 2026-06-28 | Apache-2.0 |
| github.com/getkin/kin-openapi (fallback only) | v0.153.0 | 2026-11-07 | MIT |
| github.com/emiago/diago (rejected) | v0.42.2 | 2026-11-11 | **MPL-2.0** |
| golang.org/x/vuln/cmd/govulncheck | v1.10.0 | | BSD-3-Clause |

sipgo v1.7.5 is only three days old. sipgo releases often (v1.7.0 to v1.7.5 in six weeks). Pin it
exactly in `go.mod`. Re-run the sipgo conformance tests (§2.11) before any upgrade.

---

## 2. sipgo v1.7.5

### 2.1 Shape of the library

- `sipgo.UserAgent` owns one **transport layer** (`sip.TransportLayer`) and one **transaction
  layer** (`sip.TransactionLayer`). `sipgo.Server` (handler dispatch) and `sipgo.Client` (request
  sending) are thin handles that share them. Create one UA per process and several `Client`s on it.
- Each incoming request runs its handler in **its own goroutine**
  (`TransactionLayer.handleMessage` → `go handleRequestBackground`). After the handler returns,
  the server calls `tx.TerminateGracefully()`. **(source)** A UAS INVITE handler can therefore
  block until the call is answered.
- Some package-level globals are process-wide: `sip.SetTimers(t1, t2, t4)`,
  `sip.SetDefaultLogger`, `sip.SIPDebug`, `sip.ParseMaxHeaderParams`, `sip.UDPMTUSize`. Set them
  once at start-up. Tests cannot run with different timer values in parallel.

### 2.2 UA, listeners and clients bound to a local IP, with the EIP in Via and Contact

Verified set-up: UDP and TCP on one bind address, with the configured `external_ip` advertised.

```go
ua, _ := sipgo.NewUA(
    sipgo.WithUserAgent("GosSIP"),
    sipgo.WithUserAgentHostname(extIP), // default From host, used only if we do not set From
    sipgo.WithUserAgentTransportLayerOptions(sip.WithTransportLayerReadFilter(filter)), // §2.4
)
srv, _ := sipgo.NewServer(ua)

// UDP: send from the listening socket (symmetric signalling) and put EIP:5060 in Via.
udpCli, _ := sipgo.NewClient(ua,
    sipgo.WithClientHostname(extIP),          // Via sent-by host
    sipgo.WithClientPort(5060),               // Via sent-by port
    sipgo.WithClientConnectionAddr(bindIP+":5060"), // forces req.Laddr -> reuses the UDP listener
)
// TCP: the source port is ephemeral, which is normal. Via still says EIP:5060.
tcpCli, _ := sipgo.NewClient(ua, sipgo.WithClientHostname(extIP), sipgo.WithClientPort(5060))

contactUDP := sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "gossip", Host: extIP, Port: 5060}}
contactTCP := sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "gossip", Host: extIP, Port: 5060,
    UriParams: sip.HeaderParams{{K: "transport", V: "tcp"}}}}

// Listen. Wait for readiness through the context value.
ready := make(chan struct{})
lctx := context.WithValue(ctx, sipgo.ListenReadyCtxKey, sipgo.ListenReadyCtxValue(ready))
go srv.ListenAndServe(lctx, "udp", bindIP+":5060") // also "tcp"; ctx cancel closes the listener
<-ready
```

What the fake trunk saw (test output):

```
trunk saw INVITE from 127.0.0.1:25060          <- UDP source = our listen port
  Via: SIP/2.0/UDP 203.0.113.10:25060;branch=z9hG4bK.bk0K...
  Contact: <sip:gossip@203.0.113.10:25060>
TCP INVITE from 127.0.0.1:51466 Via=SIP/2.0/tcp 203.0.113.10:25060;... Contact=<sip:gossip@203.0.113.10:25060;transport=tcp>
```

Facts and gotchas:

- `WithClientHostname` and `WithClientPort` set Via sent-by. The transport layer fills Via
  host and port from the socket only when they are empty (`overrideSentBy`). **(source)**
- Contact is never derived from Via when we pass a Contact with a port. The dialog code only
  fills Contact host and port from Via when `Contact.Address.Port == 0`. **(source)** Always
  pass an explicit Contact with the EIP and port.
- **Bind an explicit private IP with `udp4`/`tcp4`, and pass exactly the same `ip:port` to
  `WithClientConnectionAddr`.** sipgo looks the UDP listener up in its connection pool by the
  listener's `LocalAddr().String()`. If the two strings differ (for example a `0.0.0.0` or `[::]`
  bind with a private IP in the client option), the lookup misses and sipgo opens a **new
  ephemeral socket**, which breaks symmetric signalling.
  **(source: `TransportLayer.ClientRequestConnection`, `TransportUDP.GetConnection`)**
- Without `WithClientConnectionAddr`, outbound UDP to a trunk that has never sent to us also
  goes out from a new ephemeral socket. Always set it on the UDP client.
- Use **one `Client` per transport**. `connAddr` applies to every request a `Client` sends,
  and a fixed `laddr` with a port does not work for TCP dials.
- **Via transport case:** `DialogUA.Invite` copies the raw `transport=tcp` URI parameter into
  `req.SetTransport`, so Via says `SIP/2.0/tcp` (seen in the test above).
  `sip.NewRequest` itself upper-cases it. Build the INVITE with `sip.NewRequest` and call
  `req.SetTransport("TCP")` so Via says `SIP/2.0/TCP`. Some carriers' parsers are strict.
- The default TCP dialler timeout is **1 minute** (`TransportTCP.DialerCreate`). The dial
  respects the request `ctx`, so always pass a context with our ~4 s "not sent" budget.
  Read and write timeouts can be set through
  `sip.WithTransportLayerTransports(sip.TransportsConfig{TCP: &sip.TransportTCP{ReadTimeout:…, WriteTimeout:…, DialerCreate:…}})`.
  **(source)**
- **rport/received (RFC 3581).** As a client, sipgo adds `;rport` to Via only with
  `WithClientNAT()`. We do not need it: with 1:1 NAT and replies to our fixed port 5060 it
  adds nothing. As a server, `NewResponseFromRequest` adds `rport=<src port>;received=<src ip>`
  **only when the request's Via has an empty `rport`**. It does not add `received` when the Via
  host differs from the packet source, which deviates from RFC 3261 §18.2.1.
  Responses always go to the **packet source IP**: for UDP to the source IP with the Via port,
  or the source port if `rport` was present; for TCP over the same connection.
  `Request.Source()` returns the packet source `ip:port`.
  **(source: `serverRequestConnection`, `NewResponseFromRequest`)**

### 2.3 Source address of a request

`req.Source()` returns the remote `ip:port` taken from the socket (`MessageData.SetSource` in the
transport). It falls back to Via only for requests we built ourselves. `req.Transport()` returns
`"UDP"`/`"TCP"`. Use these in the inbound trunk match (phase 3).

### 2.4 IP allowlist and silent drop (cheap, before parsing)

`sip.WithTransportLayerReadFilter` runs on raw bytes, **before parsing and before any
transaction exists**. Returning `nil, nil` drops the datagram silently. Verified: a rogue UA on
`127.0.0.3` got no response, and the drop counter counted 2 (Timer A retransmission).

```go
filter := func(p sip.TransportReadProps, data []byte) ([]byte, error) {
    var ip net.IP
    switch a := p.RemoteAddr.(type) {
    case *net.UDPAddr:
        ip = a.IP
    case *net.TCPAddr:
        ip = a.IP
    }
    if ip == nil || !allowed(ip) {
        dropped.Add(1) // sip_unknown_source_drops_total
        return nil, nil
    }
    return data, nil
}
```

Gotchas:

- **Never return an error from the filter for UDP.** An error makes the UDP read loop
  **return, which kills the listener**. For TCP an error closes that connection, which is what
  we want for an unknown TCP peer. **(source: `transport_udp.go`, `transport_tcp.go`)**
- Dropping inside a `Server` handler is too late. The server transaction already exists, and
  for INVITE sipgo **sends `100 Trying` by itself after 200 ms** (`Timer_1xx`). **(source,
  confirmed in a test)** Drop only in the read filter.
- For TCP, also refuse unknown peers at `Accept`. Wrap the `net.Listener` and pass it to
  `srv.ServeTCP(l)`. The filter only sees data after the connection has been accepted.
- The filter is the right place for per-IP rate limits as well. It runs on the transport's read
  goroutine, so keep it allocation-free and non-blocking.

### 2.5 UAC call flow (what was verified)

Verified over UDP: INVITE → 407 → INVITE with Proxy-Authorization → 100/180/183/200 → ACK →
far-end re-INVITE → our 200 with the same SDP → ACK → far-end UPDATE → our 200 → far-end BYE →
our session context is cancelled. Verified over TCP: INVITE → 200 → ACK → our BYE. Verified
over UDP: CANCEL after 180 → 487.

```go
from := &sip.FromHeader{Address: sip.Uri{Scheme: "sip", User: "+918000000000", Host: extIP}, Params: sip.NewParams()}
from.Params.Add("tag", sip.GenerateTagN(16))
hdrs := []sip.Header{
    from,
    sip.NewHeader("P-Asserted-Identity", "<sip:+918000000000@"+extIP+">"),
    sip.NewHeader("Content-Type", "application/sdp"),
    sip.NewHeader("Supported", "timer"),
    sip.NewHeader("Allow", "INVITE, ACK, CANCEL, BYE, OPTIONS, UPDATE"),
}
sess, err := dcc.Invite(ctx, recipient, sdpOffer, hdrs...) // dcc := sipgo.NewDialogClientCache(udpCli, contactUDP)
err = sess.WaitAnswer(ctx, sipgo.AnswerOptions{
    Username: user, Password: pass, // digest on 401/407 is built in
    OnResponse: func(r *sip.Response) error { // called for EVERY response, in order
        // seen in the test: [407 100 180 183 200]
        return nil // returning an error aborts WaitAnswer (no CANCEL is sent)
    },
})
err = sess.Ack(ctx)
<-sess.Context().Done() // cancelled by ReadBye (far-end BYE) or our Bye
```

Per question:

- **Custom headers and SDP body:** pass them as `headers ...sip.Header` and `body` to `Invite`,
  or build the `*sip.Request` yourself and use `WriteInvite`. sipgo adds `To`, `From`
  (only if missing), `Call-ID`, `CSeq`, `Max-Forwards`, `Via` and `Content-Length`.
- **Provisional responses as they arrive:** yes. `AnswerOptions.OnResponse` sees each 1xx in
  order, and `sess.InviteResponse` holds the latest one. Note that
  `ClientTx.Responses()` is **unbuffered**: the transaction FSM blocks until the response is
  read, so never block inside `OnResponse`.
- **Digest:** built in for INVITE (`AnswerOptions.Username/Password`, at most 2 attempts so a
  stale nonce can be retried) and for one-off requests (`Client.DoDigestAuth`). The challenge
  is parsed and answered by `icholy/digest`: MD5, SHA-256, SHA-512(-256), qop `auth`. **The
  realm cannot be supplied; it is taken from the challenge.** If a trunk config has a realm,
  check it in `OnResponse` before the retry (verified pattern):
  ```go
  if r.StatusCode == 401 || r.StatusCode == 407 {
      h := r.GetHeader("Proxy-Authenticate"); if h == nil { h = r.GetHeader("WWW-Authenticate") }
      ch, err := digest.ParseChallenge(h.Value())
      if err != nil || ch.Realm != trunk.Realm { return errRealmMismatch } // -> auth_rejected
  }
  ```
  The digest `uri=` is `Recipient.Addr()`, so URI parameters such as `;user=phone` are left
  out. A strict registrar may reject this; test it against real trunks in the spike. With qop
  `auth-int`, sipgo passes no body getter, so the body hash is of an empty body (wrong when there
  is SDP). **(source)**
- **ACK:** `sess.Ack(ctx)`. It is re-sent automatically on 2xx retransmissions through
  `inviteTx.OnRetransmission`.
- **CANCEL:** cancel the `ctx` passed to `WaitAnswer`. sipgo then waits for a provisional if
  none has arrived yet, sends CANCEL, expects 200 to CANCEL, and waits for the 487 (up to
  64×T1). It returns `context.Canceled`, with `sess.InviteResponse.StatusCode == 487`. The
  transaction layer ACKs the 487 by itself. Verified: 1.9 ms on localhost after the 180. The
  CANCEL reuses the INVITE's top Via and `Laddr`, so it leaves from the same socket.
- **BYE from the far end:** register `srv.OnBye` and route it to the session with
  `dcc.MatchRequestDialog(req)`, then call `sess.ReadBye(req, tx)`. That replies 200, sets
  the state to `Ended` and cancels `sess.Context()`.
- **Our BYE:** `sess.Bye(ctx)` waits for the 200.
- **re-INVITE / UPDATE inside the dialog (UAC side):** they arrive on the **same**
  `srv.OnInvite` / `srv.OnUpdate` handlers as new requests. Route them by the To tag:
  ```go
  srv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
      if to := req.To(); to != nil && to.Params.Has("tag") { // in-dialog
          sess, err := match(req) // our dialog map; DialogIDFromRequestUAC(req)
          if err != nil { tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil)); return }
          if err := sess.ReadRequest(req, tx); err != nil { /* CSeq out of order */ tx.Respond(sip.NewResponseFromRequest(req, 500, "Server Internal Error", nil)); return }
          res := sip.NewSDPResponseFromRequest(req, sameSDP)
          res.AppendHeader(sip.HeaderClone(sess.InviteRequest.Contact()))
          tx.Respond(res)
          return
      }
      // initial INVITE: phase 3 inbound path
  })
  ```
  The ACK for our 2xx to a re-INVITE arrives separately on `srv.OnAck`.
- **Responses with SDP:** `sip.NewSDPResponseFromRequest(req, sdp)` builds a 200 with
  `Content-Type: application/sdp`. `NewResponseFromRequest` copies Via, From, To, Call-ID and
  CSeq, and Record-Route where the RFC requires it. **It adds a random To tag if there is none**,
  so for a UAS dialog always respond through the dialog object, which keeps one tag.

### 2.6 Defects and limits found in the dialog layer

These are why we write our own dialog layer. Each one is listed with how it was found.

1. **`WaitAnswer` gives up after more than 10 responses** with the plain error
   `"more than 10 responses received"`. The count includes every 1xx and retransmission,
   **and the INVITE is left pending at the far end** (no CANCEL is sent). Reproduced with 12×180.
   A long-ringing trunk that repeats 180/183 will hit this. Workaround (verified with 25×183
   then 200): call `WaitAnswer` again in a loop while
   `err.Error() == "more than 10 responses received"`.
2. **ACK gets the wrong CSeq after an in-dialog request sent before ACK, such as PRACK.**
   `WriteAck` calls `buildReq`, which overwrites the CSeq with the dialog's last CSeq. Verified:
   PRACK had CSeq 9881, and the ACK then went out with `CSeq: 9881 ACK` instead of
   `9880 ACK`. Any trunk that requires 100rel will see a broken ACK.
3. **A 200 OK that races our CANCEL is neither ACKed nor BYEd.** `inviteCancel` stores the
   final response and returns `ctx.Err()`. Callers must check
   `sess.InviteResponse.IsSuccess()` after `context.Canceled`, then ACK and BYE. **(source)**
4. **Cancelling before any response blocks** until the first response or Timer B (32 s),
   because RFC 3261 allows no CANCEL before a 1xx. For a quick "not sent", cancel with the cause
   `context.WithCancelCause(…)` → `cancel(sipgo.WaitAnswerForceCancelErr)`. It returns at once
   without sending CANCEL (verified: 50 ms). A late 1xx/2xx then needs handling (CANCEL or
   ACK+BYE), which `DialogClientSession` cannot do afterwards.
5. **After the first 1xx there is no transaction timeout** (Timers A and B stop in Proceeding).
   Our ring timeout must come from the context. **(source)**
6. **No 2xx retransmission for re-INVITE answers on the UAC side.** Over UDP the TU must resend
   the 2xx until the ACK arrives (RFC 3261 §13.3.1.4). sipgo's server transaction does not do
   this (RFC 6026 Accepted state). Only `DialogServerSession.WriteResponse` does it, and only for
   the initial INVITE. **(source)**
7. **No session timers (RFC 4028), no 100rel and no Reason parsing** anywhere. PRACK works if we
   build it ourselves (verified: `RAck: 1 9880 INVITE`, sent from a goroutine through
   `sess.Do`), but see item 2.
8. `DialogClientCache` stores a dialog only once it is `Established`. Requests in the early
   dialog (for example a far-end UPDATE before the 200) do not match. It also needs one cache
   per `Client`, so per transport. In the spike we had to check two caches.
9. `DialogClientSession.Close()` does not send anything. It only removes the dialog from the
   cache.
10. Log noise: `"TCP ref went negative"` / `"UDP ref went negative"` warnings appear during
    normal operation (also in sipgo's and diago's own suites). Stray retransmitted responses
    log at INFO unless `sip.WithTransactionLayerUnhandledResponseHandler` is set. Route
    `sip.SetDefaultLogger` to our slog logger, and downgrade or filter these warnings.

**Recommendation:** build `internal/sip/dialog` on top of `Client.TransactionRequest`
(it returns `sip.ClientTransaction` with `Responses()`, `Done()`, `Err()` and
`OnRetransmission()`), `Client.WriteRequest` (for ACK) and `Server` handlers. Keep our own
`map[dialogID]*Call`, including early dialogs. Own the CSeq counter, the CANCEL/487 and
200-after-CANCEL logic, the ACK construction and retransmission, PRACK, 2xx retransmission and
session timers. sipgo's `dialog_client.go`/`dialog_server.go` are good references (BSD-2,
attribute them if code is adapted). This is roughly 600–900 lines and removes every item above.
`DialogServerSession` (UAS, phase 3) has the same CSeq and To-tag design. Use the same own
layer there.

### 2.7 UAS (phase 3)

Verified in the fake trunk:

```go
dua := &sipgo.DialogUA{Client: cli, ContactHDR: contact /*, RewriteContact: true behind NAT */}
srv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
    dlg, err := dua.ReadInvite(req, tx) // clones req, fixes the To tag, registers OnCancel/OnTerminate
    dialogs.Store(dlg.ID, dlg)
    dlg.Respond(100, "Trying", nil)
    dlg.Respond(180, "Ringing", nil)
    if err := dlg.RespondSDP(answerSDP); err != nil { /* no ACK, or tx died */ }
    // RespondSDP BLOCKS: it resends the 200 (T1→T2) until OnAck calls dlg.ReadAck.
})
srv.OnAck(func(req *sip.Request, tx sip.ServerTransaction) {
    id, _ := sip.DialogIDFromRequestUAS(req)
    if d, ok := dialogs.Load(id); ok { d.(*sipgo.DialogServerSession).ReadAck(req, tx) }
})
```

- **CANCEL of a pending INVITE:** handled by the transaction layer. It replies 200 to CANCEL
  and 487 to the INVITE by itself, then fires `tx.OnCancel`. `ReadInvite` hooks this, and
  `dlg.Context()` is cancelled with cause `sip.ErrTransactionCanceled` (verified). The CANCEL
  never reaches `srv.OnCancel`. A CANCEL with no matching transaction does reach it; reply 481
  there.
- **BYE:** `dlg.ReadBye(req, tx)` from `srv.OnBye`. To send one: `dlg.Bye(ctx)`. With
  `RewriteContact: true` it goes to the INVITE's source address, not the Contact.
- **No ACK:** `RespondSDP`'s loop recreates its 64×T1 `time.After` on every pass, so in practice
  it ends when the server transaction's Timer L ends the transaction (an error from
  `tx.Respond`), not with "No ACK received". Treat **any** error from `RespondSDP` as "no ACK"
  and send BYE. **(source; confirm in the simulated-trunk tests)**
- `sip.DialogUA` is the only way to set `RewriteContact`. `NewDialogServerCache` does not expose
  it.

### 2.8 OPTIONS and REGISTER (one-off, with digest)

Verified against the fake trunk, which challenges with 401:

```go
req := sip.NewRequest(sip.OPTIONS, sip.Uri{Scheme: "sip", Host: trunkHost, Port: 5060})
res, err := udpCli.Do(ctx, req)
if err == nil && (res.StatusCode == 401 || res.StatusCode == 407) {
    res, err = udpCli.DoDigestAuth(ctx, req, res, sipgo.DigestAuth{Username: u, Password: p})
}

reg := sip.NewRequest(sip.REGISTER, sip.Uri{Scheme: "sip", Host: registrar, Port: 5060})
aor := sip.Uri{Scheme: "sip", User: u, Host: domain}
reg.AppendHeader(&sip.ToHeader{Address: aor})
from := &sip.FromHeader{Address: aor, Params: sip.NewParams()}; from.Params.Add("tag", sip.GenerateTagN(16))
reg.AppendHeader(from)
reg.AppendHeader(&sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: u, Host: extIP, Port: 5060}})
reg.AppendHeader(sip.NewHeader("Expires", "300"))
res, err = udpCli.Do(ctx, reg, sipgo.ClientRequestRegisterBuild) // strips user from R-URI, bumps CSeq on reuse
// then DoDigestAuth as above -> "REGISTER final: 200 Expires: 300"
```

`Do` returns on the final response. Cancelling `ctx` does **not** send CANCEL (that only matters
for INVITE). For refresh loops, reuse the same request: the Call-ID stays the same and
`ClientRequestRegisterBuild` increments the CSeq. `DoDigestAuth` increments the CSeq and replaces
Via. For OPTIONS health checks, 3 consecutive failures (timeout, transport error or 5xx) mark the
trunk down. Any final response, even 404/405, proves the trunk is reachable. Decide this
mapping in the health ADR.

### 2.9 Header helpers

Only these headers are typed: Via, From, To, Contact, Call-ID, CSeq, Max-Forwards,
Content-Length, Content-Type, Route, Record-Route, Expires, Refer-To and Referred-By.
**Reason, Session-Expires, Min-SE, Require, Supported, RSeq/RAck and P-Asserted-Identity are
generic headers** (`*sip.genericHeader`, so only `Name()`/`Value()`). Verified output:

```
*sip.genericHeader Reason: Q.850;cause=16;text="Normal call clearing", SIP;cause=200;text="OK"
*sip.genericHeader Session-Expires: 1800;refresher=uac
*sip.genericHeader P-Asserted-Identity: "Bob" <sip:+919800000000@carrier.example;user=phone>
```

- PAI and PPI: `sip.ParseAddressValue(h.Value(), &uri, &params)` works. It returned
  display `"Bob"`, user `+919800000000` and URI params `user=phone`.
- **Reason:** write our own parser (comma-separated list; protocol `Q.850`/`SIP`; `cause`,
  `text`). `sip.UnmarshalHeaderParams` produced garbage for a quoted `text` with spaces in the
  spike, so do not use it for Reason.
- Session-Expires (`delta;refresher=uac|uas`), Min-SE, Require/Supported (comma tokens,
  case-insensitive) and RSeq/RAck: our own small parsers, each with a fuzz test.
- Repeated or comma-joined headers: `req.GetHeaders("Supported")` returns each header line as
  written. Split on commas ourselves.

### 2.10 Concurrency, fuzzing and TLS

- All spike tests pass under `-race`. Handlers run concurrently, one goroutine per request.
  `Dialog` state is atomic, but **`InviteRequest`/`InviteResponse` are documented as not thread
  safe**: treat them as read-only.
- `sip.ParseMessage([]byte) (sip.Message, error)` uses a shared default parser and is safe to
  fuzz. Our harness ran 1.1 M executions in 20 s with no crash:
  ```go
  func FuzzSipParse(f *testing.F) {
      f.Add([]byte("OPTIONS sip:a@b SIP/2.0\r\nVia: SIP/2.0/UDP 1.2.3.4;branch=z9hG4bK1\r\nContent-Length: 0\r\n\r\n"))
      f.Fuzz(func(t *testing.T, b []byte) { _, _ = sip.ParseMessage(b) })
  }
  ```
  sipgo has its own `FuzzParseSipMessage`. Its `sip` package tests pass with **58.2 %**
  coverage. Its root package tests **do not build from the module zip** because
  `testdata/certs/*.crt` is missing.
- **TLS later:** `Server.ListenAndServeTLS(ctx, "tls", addr, *tls.Config)` or
  `ServeTLS(net.Listener)`, `sipgo.WithUserAgenTLSConfig` (sic) for client TLS, and
  `sip.WithTransportLayerTLSServerName` for IP-literal next hops. The read filter covers TLS
  too. Using our own `net.Listener` (`ServeUDP`/`ServeTCP`/`ServeTLS`) keeps the TLS change in
  one place. A `sips:` Contact and URI scheme will be needed then.

### 2.11 What our sipgo conformance tests must keep covering

Keep the spike's scenarios as permanent tests in `internal/sip`, so that a sipgo upgrade cannot
silently break them: source port symmetry over UDP; EIP in Via and Contact; digest 401/407 with a
realm check; more than 10 provisionals; CANCEL→487; 200 racing CANCEL; PRACK then ACK CSeq;
far-end BYE, re-INVITE and UPDATE; silent drop by the read filter; and TCP with upper-case Via
transport.

---

## 3. diago v0.42.2: do not use

diago is a media-and-dialog layer on top of sipgo (it requires sipgo v1.7.2). Assessment against
our criteria:

| Criterion | Finding |
|---|---|
| RTP port range | **Package globals** `media.RTPPortStart/RTPPortEnd` (process-wide, not per instance or per test). |
| Latching | `RTPNAT == 1` latches to the **first packet from any source** (`learnedRTPFrom.CompareAndSwap(nil, from)`). There is no check against the signalled IP and no SSRC check, so one spoofed packet can hijack the stream (RTP-bleed class). Other sources are still parsed and passed up. |
| Jitter buffer | A **fixed** delay buffer (`RTPJitterBufferOptions{DelayPackets, MaxPackets}`), not adaptive 40–60 ms. Its doc comment ("3/10") disagrees with the constants (20/40). |
| Pacing | `RTPPacketWriter` blocks on a `time.Ticker` per `Write`. That is acceptable, but it couples pacing to the caller's goroutine, and comfort silence on underrun is ours to build. |
| A-law / RFC 4733 | Both supported (`CodecAudioAlaw`, `CodecTelephoneEvent8000`, a DTMF reader and writer). **Default codec order puts PCMU before PCMA.** |
| SIP features we need | **No UPDATE handler, no session timers, no 100rel.** re-INVITEs are renegotiated by diago itself, not "answered with the same SDP". It takes over the sipgo `Server` handlers (`OnInvite`, `OnAck`, `OnBye`, `OnInfo`, `OnOptions`, `OnRefer`, `OnNotify`). REFER is refused unless a callback is set, which is acceptable. |
| Dependencies | Pulls in `pion/webrtc/v3`, `ice/v4`, `dtls` (a fork, `emiago/dtls/v3`), `srtp`, `interceptor` and an Opus package (pure-Go by default, cgo with `with_opus_c`), about 18 k lines plus WebRTC code we would never run. |
| Stability / churn | Still v0.x. 12 minor releases this year (v0.27 → v0.42, including a jump from v0.32 to v0.40). Its own `TODO.md` lists open P0 security items for its WebRTC path. |
| Tests | `go test -cover ./...`: `media` 68.6 %, `diago` 49.3 %, `audio` 52.5 %, `media/sdp` 42.3 %. **Two failures out of the box:** `TestIntegrationBridgingMix` (fixed port 5090 already in use inside its own suite, then Timer B timeouts) and `audio/TestMonitorPCMReaderWriter` (1600 bytes where 1920 were expected). |
| Licence | **MPL-2.0** (file-level copyleft). Using it as a dependency is permitted, but the brief says copy no MPL code. It is also one more licence to track. |

**Recommendation:** use sipgo directly, with our own `internal/rtp` and `internal/media` on pion:
a port allocator over the configured range; latching that accepts the first packet only from the
signalled IP (or the trunk's pinned IP), with SSRC and payload-type checks, and counts other
packets as foreign; an adaptive 40–60 ms jitter buffer; a strict 20 ms paced sender with comfort
silence; RTCP SR/RR; an RFC 4733 parser; and a 30 s no-RTP timer. diago's
`media/rtp_dtmf_reader.go` and `rtp_jitter_buffer.go` are useful to read for ideas only (MPL:
do not copy).

---

## 4. pion: rtp v1.10.6, rtcp v1.2.20, sdp/v3 v3.0.20

Verified:

```go
p := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 8, SequenceNumber: 65535, Timestamp: 160, SSRC: ssrc, Marker: true}, Payload: alaw160}
raw, _ := p.Marshal() // 172 bytes; also p.MarshalTo(buf) to avoid allocation
var q rtp.Packet; _ = q.Unmarshal(raw)

comp, _ := rtcp.Marshal([]rtcp.Packet{&rtcp.SenderReport{…}, &rtcp.SourceDescription{…}}) // compound SR+SDES
pkts, _ := rtcp.Unmarshal(comp)                                                          // []rtcp.Packet
// rtcp.ReceiverReport{SSRC, Reports: []rtcp.ReceptionReport{{SSRC, FractionLost, TotalLost, LastSequenceNumber, Jitter, LastSenderReport, Delay}}}

var sd sdp.SessionDescription
_ = sd.Unmarshal(offer)
c, _ := sd.GetCodecForPayloadType(101) // -> telephone-event/8000 fmtp "0-15"
```

Answer building:

```go
md := &sdp.MediaDescription{MediaName: sdp.MediaName{Media: "audio", Port: sdp.RangedPort{Value: port}, Protos: []string{"RTP", "AVP"}}}
md.WithCodec(8, "PCMA", 8000, 0, "").WithCodec(101, "telephone-event", 8000, 0, "0-15").
    WithValueAttribute("ptime", "20").WithPropertyAttribute("sendrecv")
```

Gotchas:

- **`WithCodec` appends the payload type to `MediaName.Formats`.** Pre-filling `Formats` gave
  `m=audio 10002 RTP/AVP 8 101 8 101` in the spike. Leave `Formats` empty.
- `GetCodecForPayloadType` falls back to static payload types (0 → PCMU, 8 → PCMA) when there is
  no `rtpmap`. Some carriers omit `rtpmap` for static types, so this is useful.
- pion/rtp has **no RFC 4733 telephone-event parser** (only G.711/G.722/Opus helpers). Ours is a
  4-byte payload (event, E bit, R, volume, duration). Deduplicate end-of-event retransmissions
  by timestamp. Fuzz it.
- Session-level `c=` versus media-level `c=`: prefer the media-level one. Handle `a=sendonly`,
  `a=inactive` and `c=0.0.0.0` (hold) without tearing down the call.

---

## 5. coder/websocket v1.8.16

Verified API:

```go
h := http.Header{}
h.Set("Authorization", "Bearer "+token)
conn, resp, err := websocket.Dial(ctx, streamURL, &websocket.DialOptions{
    HTTPHeader:      h,
    CompressionMode: websocket.CompressionDisabled,
})
// on a failed handshake resp is still returned: "expected handshake response status code 101 but got 401", resp.StatusCode == 401
conn.SetReadLimit(64 << 10)            // default is 32 KiB
wctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
err = conn.Write(wctx, websocket.MessageText, frameJSON)
cancel()
typ, b, err := conn.Read(ctx)
conn.Close(websocket.StatusNormalClosure, "call ended")
```

Gotchas that shape the design:

- **If the context passed to `Write` expires, the whole connection is closed**
  (`setupWriteTimeout` → `c.close()`). A write timeout is a dead-peer detector, not
  back-pressure. Implement "drop oldest when the socket backs up" as a bounded ring or channel
  in front of **one writer goroutine** per call. Drop and count (`sip_media_ws_dropped_frames_total`)
  when the queue is full, and keep a generous per-write deadline (for example 2–5 s) for real
  stalls.
- Only one `Writer` at a time; concurrent `Write` calls block. Control frames (ping, pong,
  close) are only handled while someone is reading, so always run a reader goroutine (or
  `CloseRead`).
- `Dial` also accepts `HTTPClient` (use it for timeouts and our SSRF-safe dialler that refuses
  private, loopback and link-local destinations) and `Subprotocols`.

---

## 6. OpenAPI 3.1 and JSON Schema tooling

### 6.1 What was tried

A small 3.1 spec with `POST /v1/calls` and `GET /v1/calls/{id}`; `type: [string, "null"]`,
`type: [integer, "null"]`; a `oneOf` with a discriminator; `additionalProperties: false`;
`pattern`, `format: uri` and `default`. Config:

```yaml
package: api
output: gen.go
generate: {models: true, std-http-server: true, strict-server: true}
```

`oapi-codegen v2.9.0` (`go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.9.0`)
generated code that compiled with go1.27.4:

- `type: [integer, "null"]` → `*int` with **no `omitempty`**, so it is serialised as `null`.
  That is right for required nullable fields. A non-required nullable field is also always sent,
  as `null`.
- `oneOf` + discriminator → an `Outcome` union over `json.RawMessage` with
  `FromFailed`/`AsFailed`/`Discriminator()`/`ValueByDiscriminator()`.
- std-http-server uses Go 1.22 `ServeMux` patterns (`m.HandleFunc("POST "+base+"/v1/calls", …)`,
  `r.PathValue("id")`). The strict server gives typed request and response objects
  (`CreateCall201JSONResponse`, `GetCall404JSONResponse`, …).

**Problems found, and the spec rules that avoid them:**

1. `type: [string, "null"]` with `enum: [a, b, null]` generated a bogus constant
   `LessThannil CallEndedBy = "<nil>"`, which `Valid()` accepts. **Rule:** write a nullable enum as
   `anyOf: [{$ref: '#/components/schemas/EndedBy'}, {type: 'null'}]`. That generated
   `*EndedBy` with clean constants (verified).
2. `const: completed` generated `Status any`. **Rule:** write single-value tags as
   `{type: string, enum: [completed]}`. That generated a `CompletedStatus` type with a constant.
3. Generated code does **not validate** anything: required fields, `pattern`, `minimum`,
   `additionalProperties: false` and `format` are not checked, and `default` is not applied. A
   validator is needed at run time anyway.
4. `embedded-spec: true` pulls in `kin-openapi`. Prefer `//go:embed api/openapi.yaml` and hand the
   bytes to the validator.

### 6.2 Validators

- **libopenapi-validator v0.16.5** (on `pb33f/libopenapi` v0.43.2): native 3.1.
  `ValidateDocument()` passed. Request validation caught `idempotency_key got number, want null
  or string` and `additional properties 'extra' not allowed`. Response validation caught a bad
  enum (`$.state value must be one of …`) and accepted `null`s and the `oneOf` union. It needs no
  router: it matches the path itself.
  ```go
  doc, _ := libopenapi.NewDocument(specBytes)
  v, errs := validator.NewValidator(doc)          // config.WithFormatAssertions() for format: uri etc.
  ok, verrs := v.ValidateHttpRequest(req)         // body is re-readable afterwards
  ok, verrs = v.ValidateHttpResponse(req, res)    // res from httptest.ResponseRecorder.Result()
  for _, e := range verrs { for _, f := range e.SchemaValidationErrors { _ = f.FieldPath; _ = f.Reason } }
  ```
- **kin-openapi v0.153.0**: also passes with 3.1 (`doc.IsOpenAPI31OrLater()`, and
  `openapi3filter` switches to JSON Schema 2020-12 by itself for 3.1 routes). It needs a router
  (`routers/gorillamux` or `routers/legacy`). It is a viable fallback. We do not need both.
- **santhosh-tekuri/jsonschema/v6 v6.0.3**: draft 2020-12 is verified, with clear errors
  (`at '/sip_status': got string, want null or integer`). It accepts `enum` containing `null` and
  `const`, so callback and WS frame schemas may use them, because no code is generated from them.
  ```go
  doc, _ := jsonschema.UnmarshalJSON(r)
  c := jsonschema.NewCompiler(); _ = c.AddResource(id, doc)
  sch, _ := c.Compile(id)
  inst, _ := jsonschema.UnmarshalJSON(fixtureReader)
  err := sch.Validate(inst)
  ```

### 6.3 Recommended approach (no drift between code and spec)

1. `api/openapi.yaml` (3.1) is the source of truth. `go generate` runs pinned `oapi-codegen v2.9.0`
   (pin it with a `tool` directive in `go.mod`) to produce `internal/control/api/gen.go`
   (models + std-http-server + strict-server). CI runs `go generate ./... && git diff --exit-code`.
2. Spec rules: nullable enums through `anyOf` + `{type: 'null'}`; no bare `const` (use a
   one-value `enum`); `additionalProperties: false` on request bodies; nullable response
   fields listed as `required`, so they are always present as `null`.
3. Run-time middleware: libopenapi-validator `ValidateHttpRequest` before the strict handler.
   It turns failures into our typed `400 invalid_request` error. It enforces what the generated
   code does not.
4. Tests: one wrapper validates **every** request and response that passes through the real
   handler in the contract-conformance suite with `ValidateHttpResponse`. Fixtures
   `api/fixtures/*.json` are validated against their JSON Schemas with santhosh-tekuri/jsonschema/v6,
   and the callback and WS frame encoders are tested by validating their output against the same
   schemas.
5. Callbacks and WS frames have hand-written Go types (small and stable), checked by the schema
   tests above. Generating them is not worth it.

---

## 7. Tooling

- **govulncheck:** `go install golang.org/x/vuln/cmd/govulncheck@latest` installs v1.10.0 (built
  with go1.27.4, x/tools v0.53.0, the latest). In this container: (a) source mode fails while
  loading packages, with type errors in the go1.27.4 standard library such as
  `new(*u) requires go1.26 or later` and `generic method requires go1.27 or later`; (b) the
  session proxy refuses `vuln.go.dev` (HTTP 403), so even binary mode cannot fetch the database.
  CI (GitHub Actions) has network access. Run it there, and if the go1.27 type-check problem is
  also seen there, use `govulncheck -mode=binary ./bin/gossip` until x/vuln catches up. Do not
  block the build on it until it has been seen working once in CI.
- **SIPp:** `apt-get install -y sip-tester` fails with "Unable to locate package" until
  `apt-get update` has run. After the update it installs **SIPp v3.7.2-TLS-SCTP-PCAP** (Ubuntu
  24.04). Smoke test: `sipp -sn uas -i 127.0.0.1 -p 25100 -m 5 -bg` and
  `sipp -sn uac 127.0.0.1:25100 -i 127.0.0.1 -p 25101 -m 5 -r 5 -nostdin` exited 0. It is usable
  for a load smoke test against our inbound path, or as a UAS behind a test trunk.
- **golangci-lint:** v2.15.0 (built with go1.27.4) is already in `/root/go/bin`.

## 8. Open items for the phase-0 spike on real trunks

- Does the trunk accept a digest `uri=` without URI parameters (§2.5)?
- Do trunks send Via/Contact/PAI exactly as configured from behind the EIP? Capture a pcap.
- How many 180/183 responses do real trunks send while ringing (§2.6 item 1)?
- Do trunks send `Require: 100rel` (needs our PRACK and the ACK CSeq fix)?
- Who is the session-timer refresher, and is it UPDATE or re-INVITE?
- Reason header formats (Q.850 cause in BYE and in 4xx/5xx).

## 9. OpenTelemetry Go (added 2026-12-12)

GosSIP already builds every metric on `go.opentelemetry.io/otel` v1.48.0 with the SDK meter
provider and the Prometheus exporter v0.70.0 (`internal/telemetry`). OTLP export (ADR 0032)
adds the trace and log SDKs, the OTLP/HTTP exporters and the slog bridge. Versions were
checked with `go list -m -versions` and `go mod download -json` on 2026-12-12; every module
below requires exactly `go.opentelemetry.io/otel` v1.48.0 and go ≥ 1.26, so they combine with
what `go.mod` already pins without moving anything.

| Module | Version | Use |
|---|---|---|
| go.opentelemetry.io/otel/sdk | v1.48.0 | tracer provider, resource, samplers (already indirect) |
| go.opentelemetry.io/otel/trace | v1.48.0 | tracing API (already indirect) |
| go.opentelemetry.io/otel/log | v1.48.0 | logs API (already indirect) |
| go.opentelemetry.io/otel/sdk/log | v1.48.0 | logger provider |
| go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp | v1.48.0 | spans over OTLP/HTTP (protobuf) |
| go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp | v1.48.0 | metrics over OTLP/HTTP |
| go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp | v0.24.0 | logs over OTLP/HTTP (the log exporters are still versioned 0.x, built against sdk/log v1.48.0) |
| go.opentelemetry.io/contrib/bridges/otelslog | v0.21.1 | `slog.Handler` that emits OTel log records |
| go.opentelemetry.io/proto/otlp | v1.12.0 | protobuf types, for the in-process test receiver only (already pulled in by the exporters) |

Findings **(source)**, from reading the modules in the cache:

- **gRPC is not taken.** The `…grpc` exporters (v1.48.0 / v0.24.0) pull in
  `google.golang.org/grpc` v1.85.0 and its tree. Grafana Cloud's OTLP gateway is HTTP only,
  and a local collector or Alloy accepts OTLP/HTTP on 4318, so only `http/protobuf` is
  supported (ADR 0032).
- **`otelhttp` (contrib v0.73.0) is not taken.** It names server spans from the method and
  pattern of a `ServeMux` it wraps, records `url.full` and peer addresses, and has its own
  metrics. The control API routes through its own middleware chain (`reqInfo.route`), its
  paths carry phone numbers (`/v1/dids/{number}`), and its metrics already exist. A
  hand-written middleware (about 60 lines) and a propagating `RoundTripper` do the job.
- **The SDK batch processors do not count drops in a stable way.** `sdktrace`'s batch span
  processor counts dropped spans in an unexported field and reports them only through the
  experimental self-observability metrics (`OTEL_GO_X_OBSERVABILITY`, which also needs the
  global meter provider); `sdk/log`'s batch processor drops the *oldest* records when full and
  reports it only as a warning through the global internal logger. GosSIP therefore uses its
  own bounded batch processor in front of the exporters (ADR 0032), which counts every drop.
- **The SDK reads `OTEL_*` variables itself** for any option not given in code (endpoints,
  headers, timeouts, samplers, batch sizes, resource). GosSIP passes every option explicitly so
  that only `internal/config` decides what a variable means.
- **`otelslog` converts `slog.KindAny` values by reflection.** A struct is printed with
  `%+v` (so `core.Secret.Format` redacts it), but a `[]core.Secret` or a
  `map[string]core.Secret` is walked element by element and a string-kinded element is copied
  out **unredacted**: `core.Secret`'s `LogValue`, `MarshalJSON` and `String` are not called.
  The stdout JSON handler is not affected (it uses `encoding/json`). The log bridge must
  convert `KindAny` values itself before `otelslog` sees them (ADR 0033).
- **`prometheus/otlptranslator` v1.0.0** (already a dependency) is the code Mimir runs on OTLP
  ingestion. With `UnderscoreEscapingWithSuffixes` (Mimir's default) a monotonic sum gets
  `_total` exactly once (an existing `total` token is removed first), unit `s` adds `seconds`
  and `By` adds `bytes` unless the name already holds that token, a unit in braces
  (`{call}`) adds nothing, and a **gauge** with unit `1` gains `_ratio`. Non-monotonic sums
  (up-down counters) get no suffix. Resource attribute names are escaped the same way
  (`service.name` → `service_name`).
