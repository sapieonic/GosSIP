package simtrunk

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo/sip"
)

// Registrar configures the trunk as a registrar (RFC 3261 section 10).
type Registrar struct {
	// Realm of the digest challenge (default "simtrunk").
	Realm string
	// Users maps usernames to passwords. Empty: no authentication.
	Users map[string]string
	// Challenge is 401 (default) or 407.
	Challenge int
	// FailureCode answers wrong credentials (default 403; -1 challenges
	// again).
	FailureCode int
	// MinExpires answers 423 with Min-Expires below this (0: none).
	MinExpires int
	// MaxExpires caps the granted expiry (0: no cap).
	MaxExpires int
	// DefaultExpires is used when the request has none (default 3600).
	DefaultExpires int
	// RejectCode answers every authenticated REGISTER with this status,
	// e.g. 503 (0: accept).
	RejectCode int
	// RetryAfter adds Retry-After to a RejectCode response (0: none).
	RetryAfter int
}

// Binding is a current registration of one contact for one address of
// record.
type Binding struct {
	AOR          string // To user
	Contact      string // contact URI
	Expires      int    // granted seconds
	ExpiresAt    time.Time
	RegisteredAt time.Time
	Source       string
	Transport    string
	CallID       string
	CSeq         uint32
}

// Registration is the outcome of one REGISTER request.
type Registration struct {
	Time      time.Time
	AOR       string
	Contacts  []string
	Requested int // requested expiry, -1 when none was given
	Granted   int // granted expiry in a 200, else 0
	Status    int
	AuthUser  string // set when the credentials were valid
	Source    string
	Transport string
	CallID    string
	CSeq      uint32
}

type registrarState struct {
	mu       sync.Mutex
	cfg      Registrar
	bindings map[string]Binding // by AOR + "|" + contact
	log      []Registration
}

func newRegistrarState(cfg Registrar) *registrarState {
	return &registrarState{cfg: cfg, bindings: make(map[string]Binding)}
}

// SetRegistrar enables or reconfigures the registrar. Existing bindings are
// kept.
func (t *Trunk) SetRegistrar(r Registrar) {
	t.mu.Lock()
	if t.registrar == nil {
		t.registrar = newRegistrarState(r)
		t.mu.Unlock()
		return
	}
	rs := t.registrar
	t.mu.Unlock()
	rs.mu.Lock()
	rs.cfg = r
	rs.mu.Unlock()
}

func (t *Trunk) reg() *registrarState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.registrar
}

// Bindings returns the bindings that have not expired, sorted by AOR and
// contact.
func (t *Trunk) Bindings() []Binding {
	rs := t.reg()
	if rs == nil {
		return nil
	}
	now := t.now()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	out := make([]Binding, 0, len(rs.bindings))
	for _, b := range rs.bindings {
		if b.ExpiresAt.After(now) {
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b Binding) int {
		return strings.Compare(a.AOR+"|"+a.Contact, b.AOR+"|"+b.Contact)
	})
	return out
}

// Registrations returns every REGISTER outcome, in order.
func (t *Trunk) Registrations() []Registration {
	rs := t.reg()
	if rs == nil {
		return nil
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return slices.Clone(rs.log)
}

// WaitRegistration waits for a REGISTER outcome that matches.
func (t *Trunk) WaitRegistration(ctx context.Context, match func(Registration) bool) (Registration, error) {
	var found Registration
	err := t.Wait(ctx, func() bool {
		for _, r := range t.Registrations() {
			if match(r) {
				found = r
				return true
			}
		}
		return false
	})
	return found, err
}

func (t *Trunk) onRegister(req *sip.Request, tx sip.ServerTransaction) {
	rs := t.reg()
	if rs == nil {
		t.respond(tx, req, 405, "", nil)
		return
	}
	rs.mu.Lock()
	cfg := rs.cfg
	rs.mu.Unlock()

	reg := Registration{Time: t.now(), Requested: -1, Source: req.Source(), Transport: strings.ToUpper(req.Transport())}
	if to := req.To(); to != nil {
		reg.AOR = to.Address.User
	}
	if h := req.CallID(); h != nil {
		reg.CallID = h.Value()
	}
	if h := req.CSeq(); h != nil {
		reg.CSeq = h.SeqNo
	}
	var contacts []*sip.ContactHeader
	for _, h := range req.GetHeaders("Contact") {
		if ch, ok := h.(*sip.ContactHeader); ok {
			contacts = append(contacts, ch)
			reg.Contacts = append(reg.Contacts, ch.Address.String())
		}
	}
	headerExpires := -1
	if h := req.GetHeader("Expires"); h != nil {
		if v, err := strconv.Atoi(strings.TrimSpace(h.Value())); err == nil && v >= 0 {
			headerExpires = v
		}
	}
	expiresOf := func(ch *sip.ContactHeader) int {
		if v, ok := ch.Params.Get("expires"); ok {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				return n
			}
		}
		return headerExpires
	}
	if len(contacts) > 0 {
		reg.Requested = expiresOf(contacts[0])
	} else {
		reg.Requested = headerExpires
	}

	finish := func(code int, hdrs ...sip.Header) {
		reg.Status = code
		rs.mu.Lock()
		rs.log = append(rs.log, reg)
		rs.mu.Unlock()
		t.respond(tx, req, code, "", nil, hdrs...)
		t.notify()
	}

	if len(cfg.Users) > 0 {
		code := cfg.Challenge
		if code == 0 {
			code = 401
		}
		realm := cfg.Realm
		if realm == "" {
			realm = "simtrunk"
		}
		res, user := t.auth.verify(req, code, func(u string) (string, bool) {
			p, ok := cfg.Users[u]
			return p, ok
		})
		switch res {
		case authValid:
			reg.AuthUser = user
		case authInvalid:
			if cfg.FailureCode >= 0 {
				fc := cfg.FailureCode
				if fc == 0 {
					fc = 403
				}
				finish(fc)
				return
			}
			finish(code, t.auth.challenge(code, realm, "", false))
			return
		default:
			finish(code, t.auth.challenge(code, realm, "", false))
			return
		}
	}
	if cfg.RejectCode != 0 {
		var hdrs []sip.Header
		if cfg.RetryAfter > 0 {
			hdrs = append(hdrs, sip.NewHeader("Retry-After", strconv.Itoa(cfg.RetryAfter)))
		}
		finish(cfg.RejectCode, hdrs...)
		return
	}

	now := t.now()
	// Validate first, then apply, so a 423 changes nothing.
	for _, ch := range contacts {
		e := expiresOf(ch)
		if ch.Address.Wildcard {
			continue
		}
		if e < 0 {
			e = cfg.DefaultExpires
			if e == 0 {
				e = 3600
			}
		}
		if e > 0 && cfg.MinExpires > 0 && e < cfg.MinExpires {
			finish(423, sip.NewHeader("Min-Expires", strconv.Itoa(cfg.MinExpires)))
			return
		}
	}
	rs.mu.Lock()
	granted := 0
	for _, ch := range contacts {
		if ch.Address.Wildcard {
			for k, b := range rs.bindings {
				if b.AOR == reg.AOR {
					delete(rs.bindings, k)
				}
			}
			continue
		}
		e := expiresOf(ch)
		if e < 0 {
			e = cfg.DefaultExpires
			if e == 0 {
				e = 3600
			}
		}
		if cfg.MaxExpires > 0 && e > cfg.MaxExpires {
			e = cfg.MaxExpires
		}
		key := reg.AOR + "|" + ch.Address.String()
		if e == 0 {
			delete(rs.bindings, key)
			continue
		}
		granted = e
		rs.bindings[key] = Binding{
			AOR: reg.AOR, Contact: ch.Address.String(), Expires: e,
			ExpiresAt: now.Add(time.Duration(e) * time.Second), RegisteredAt: now,
			Source: reg.Source, Transport: reg.Transport, CallID: reg.CallID, CSeq: reg.CSeq,
		}
	}
	// The 200 lists every current binding of the AOR.
	var hdrs []sip.Header
	for _, b := range rs.bindings {
		if b.AOR == reg.AOR && b.ExpiresAt.After(now) {
			left := int(b.ExpiresAt.Sub(now) / time.Second)
			hdrs = append(hdrs, sip.NewHeader("Contact", fmt.Sprintf("<%s>;expires=%d", b.Contact, left)))
		}
	}
	rs.mu.Unlock()
	reg.Granted = granted
	if granted > 0 {
		hdrs = append(hdrs, sip.NewHeader("Expires", strconv.Itoa(granted)))
	}
	finish(200, hdrs...)
}

// ContactTarget returns the "ip:port" and user part of the binding's Contact
// URI: where a registrar-style trunk delivers calls for this binding, and the
// Request-URI user it uses (DialOptions.Target and RequestURIUser). A Contact
// without a port means 5060.
func (b Binding) ContactTarget() (target, user string, err error) {
	var u sip.Uri
	if err := sip.ParseUri(b.Contact, &u); err != nil {
		return "", "", fmt.Errorf("simtrunk: contact %q: %w", b.Contact, err)
	}
	port := u.Port
	if port == 0 {
		port = 5060
	}
	return net.JoinHostPort(u.Host, strconv.Itoa(port)), u.User, nil
}
