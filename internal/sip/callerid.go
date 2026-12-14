package sip

import (
	"fmt"
	"net/url"
	"strings"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
)

// CallerIDHeader is where a trunk wants the caller ID
// (api/openapi.yaml CallerIdHeader).
type CallerIDHeader string

// Caller-ID placements. CallerIDFrom puts it in the From user part only; the
// other two add that header and put it in From too.
const (
	CallerIDFrom               CallerIDHeader = "from"
	CallerIDPAssertedIdentity  CallerIDHeader = "p_asserted_identity" //nolint:gosec // G101 false positive: a header name, not a credential
	CallerIDPPreferredIdentity CallerIDHeader = "p_preferred_identity"
)

// Header names of the identity headers.
const (
	HeaderPAI = "P-Asserted-Identity"
	HeaderPPI = "P-Preferred-Identity"
)

// ParseCallerIDHeader validates the API spelling.
func ParseCallerIDHeader(s string) (CallerIDHeader, error) {
	switch h := CallerIDHeader(s); h {
	case CallerIDFrom, CallerIDPAssertedIdentity, CallerIDPPreferredIdentity:
		return h, nil
	}
	return "", fmt.Errorf("sip: unknown caller_id_header %q", s)
}

// SetCallerID writes the caller ID user (already in the trunk's number
// format) into req according to h. From gets sip:user@host; an existing From
// keeps its tag and display name, and a new From gets a fresh tag. For PAI
// and PPI, any existing header of that name is replaced by <sip:user@host>.
func SetCallerID(req *siplib.Request, h CallerIDHeader, user, host string) {
	if from := req.From(); from != nil {
		from.Address.User = user
		from.Address.Host = host
		from.Address.Port = 0
	} else {
		f := &siplib.FromHeader{
			Address: siplib.Uri{Scheme: "sip", User: user, Host: host},
			Params:  siplib.NewParams(),
		}
		f.Params.Add("tag", core.NewSIPTag())
		req.AppendHeader(f)
	}
	name := ""
	switch h {
	case CallerIDPAssertedIdentity:
		name = HeaderPAI
	case CallerIDPPreferredIdentity:
		name = HeaderPPI
	default:
		return
	}
	for _, old := range req.GetHeaders(name) {
		req.RemoveHeader(old.Name())
	}
	u := siplib.Uri{Scheme: "sip", User: user, Host: host}
	req.AppendHeader(siplib.NewHeader(name, "<"+u.String()+">"))
}

// Identity is the calling party of a received request.
type Identity struct {
	User    string // user part of the URI (for tel: the number); "anonymous" when withheld
	Display string // display name, possibly empty; always empty when withheld
	// Header is the header it came from: P-Asserted-Identity,
	// P-Preferred-Identity or From, or HeaderPrivacy when the caller withheld it.
	Header string
}

// HeaderPrivacy is the Privacy header (RFC 3323, RFC 3325 §9.3).
const HeaderPrivacy = "Privacy"

// Anonymous is the caller of a call whose caller withheld their identity.
const Anonymous = "anonymous"

// CallerID returns the calling party of req, preferring P-Asserted-Identity,
// then P-Preferred-Identity, then From. Of a multi-valued identity header
// (sip URI and tel URI) the first parseable value is used.
//
// When req asks for privacy (PrivacyRequested) the caller is Anonymous, with
// no display name, whatever the identity headers say: the asserted identity
// is for the trust domain only (RFC 3325) and the edge gives it to a
// consumer that may show it to a person (ADR 0040).
func CallerID(req *siplib.Request) (Identity, bool) {
	if PrivacyRequested(req) { // guard:M46
		return Identity{User: Anonymous, Header: HeaderPrivacy}, true
	}
	for _, name := range []string{HeaderPAI, HeaderPPI} {
		for _, h := range req.GetHeaders(name) {
			v := h.Value()
			for len(v) > 0 {
				var item string
				item, v = nextItem(v)
				if id, ok := parseIdentity(strings.TrimSpace(item)); ok {
					id.Header = name
					return id, true
				}
			}
		}
	}
	if from := req.From(); from != nil {
		if user := URIUser(from.Address); user != "" {
			return Identity{User: user, Display: from.DisplayName, Header: "From"}, true
		}
	}
	return Identity{}, false
}

// URIUser returns the number of u: the user part of a sip: or sips: URI,
// the subscriber number of a tel: URI (RFC 3966, without its parameters),
// with percent-escapes decoded ("%2B91..." is "+91...", RFC 3261 §19.1.4;
// sipgo keeps them). Carriers put tel: URIs in the Request-URI, To and From
// as well as in P-Asserted-Identity.
func URIUser(u siplib.Uri) string {
	user := u.User
	if strings.EqualFold(u.Scheme, "tel") {
		user, _, _ = strings.Cut(u.Raw(), ";")
	}
	if strings.Contains(user, "%") {
		if dec, err := url.PathUnescape(user); err == nil {
			user = dec
		}
	}
	return user
}

func parseIdentity(v string) (Identity, bool) {
	if v == "" {
		return Identity{}, false
	}
	var u siplib.Uri
	params := siplib.NewParams()
	display, err := siplib.ParseAddressValue(v, &u, &params)
	if err != nil {
		return Identity{}, false
	}
	user := URIUser(u)
	if user == "" {
		return Identity{}, false
	}
	return Identity{User: user, Display: display}, true
}

// PrivacyRequested reports whether req carries a Privacy header with id
// (RFC 3325: withhold the asserted identity), user (RFC 3323: user-level
// privacy, the caller's own identity) or header (RFC 3323: privacy of headers
// that carry identity). This is the conservative reading: any of the three
// withholds the caller. "none", "session" and "critical" on their own do not;
// "critical" with one of them does. Values are separated by ";" (RFC 3323)
// and, as some carriers send it, by ","; case is ignored, and several
// Privacy headers count together.
func PrivacyRequested(req *siplib.Request) bool {
	for _, h := range req.Headers() {
		if !strings.EqualFold(h.Name(), HeaderPrivacy) {
			continue
		}
		for rest := h.Value(); rest != ""; {
			var v string
			if i := strings.IndexAny(rest, ";,"); i >= 0 {
				v, rest = rest[:i], rest[i+1:]
			} else {
				v, rest = rest, ""
			}
			v = strings.TrimSpace(v)
			if strings.EqualFold(v, "id") || strings.EqualFold(v, "user") || strings.EqualFold(v, "header") {
				return true
			}
		}
	}
	return false
}
