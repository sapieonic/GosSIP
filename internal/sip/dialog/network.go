package dialog

import (
	"context"
	"net/netip"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sip"
)

// network is what the layer needs from the SIP stack. *sip.Stack provides
// it through stackNetwork; tests and the fuzz target use fakes.
type network interface {
	// request starts a client transaction for a fully built request.
	request(ctx context.Context, t sip.Transport, req *siplib.Request) (siplib.ClientTransaction, error)
	// write sends a request outside any transaction (ACK).
	write(t sip.Transport, req *siplib.Request) error
	// contact is our Contact for t.
	contact(t sip.Transport, user string) *siplib.ContactHeader
	// advertised is ExternalIP with the listening port of t (Via sent-by).
	advertised(t sip.Transport) netip.AddrPort
	// connAlive reports whether the stack still holds an open connection
	// to dest over a reliable transport. It is always true for UDP.
	connAlive(t sip.Transport, dest netip.AddrPort) bool
	// handle registers h for method (nil restores the default).
	handle(method siplib.RequestMethod, h sip.Handler) error
	// onUnhandledResponse routes responses that match no transaction.
	onUnhandledResponse(f func(*siplib.Response))
}

type stackNetwork struct{ s *sip.Stack }

func (n stackNetwork) request(ctx context.Context, t sip.Transport, req *siplib.Request) (siplib.ClientTransaction, error) {
	return n.s.Client(t).TransactionRequest(ctx, req)
}

func (n stackNetwork) write(t sip.Transport, req *siplib.Request) error {
	return n.s.Client(t).WriteRequest(req)
}

func (n stackNetwork) contact(t sip.Transport, user string) *siplib.ContactHeader {
	return n.s.Contact(t, user)
}

func (n stackNetwork) advertised(t sip.Transport) netip.AddrPort { return n.s.AdvertisedAddr(t) }

// connAlive looks the connection up in sipgo's pool, where the TCP
// transport removes it as soon as its read loop ends (peer close, reset or
// read error). sipgo has no public close notification for connections
// without a pending transaction (LE §2.6), hence the polling.
func (n stackNetwork) connAlive(t sip.Transport, dest netip.AddrPort) bool {
	if t != sip.TCP {
		return true
	}
	pool := n.s.UA().TransportLayer().Pool(t.Network())
	if pool == nil {
		return false
	}
	c := pool.Get(dest.String())
	if c == nil {
		return false
	}
	_, _ = c.TryClose() // Get took a reference; the read loop and idle hold theirs
	return true
}

func (n stackNetwork) handle(method siplib.RequestMethod, h sip.Handler) error {
	return n.s.Handle(method, h)
}

func (n stackNetwork) onUnhandledResponse(f func(*siplib.Response)) { n.s.OnUnhandledResponse(f) }
