package ws

import (
	"cmp"
	"net/url"
	"slices"
	"strings"

	"github.com/sapieonic/gossip/internal/urlpolicy"
)

// redactedMark replaces secret parts of the stream URL in error text.
const redactedMark = "REDACTED"

// scrubError makes sure no error returned by this package carries the query, fragment or
// userinfo of streamURL: stream URLs often hold tokens (api/asyncapi.yaml) and callers log
// dial errors. Every *url.Error in the chain gets the redacted URL (urlpolicy.Redact); if
// the text still contains a secret part, the error is wrapped with scrubbed text. The
// returned error still matches the original with errors.Is and errors.As.
func scrubError(err error, streamURL string) error {
	if err == nil {
		return nil
	}
	redactURLErrors(err, 0)
	secrets := secretParts(streamURL)
	msg := err.Error()
	scrubbed := msg
	for _, s := range secrets {
		scrubbed = strings.ReplaceAll(scrubbed, s, redactedMark)
	}
	if scrubbed == msg {
		return err
	}
	return &scrubbedError{msg: scrubbed, err: err}
}

// redactURLErrors rewrites the URL of every *url.Error reachable from err.
func redactURLErrors(err error, depth int) {
	if err == nil || depth > 32 {
		return
	}
	if ue, ok := err.(*url.Error); ok { //nolint:errorlint // walking the chain by hand
		ue.URL = urlpolicy.Redact(ue.URL)
	}
	switch u := err.(type) { //nolint:errorlint // walking the chain by hand
	case interface{ Unwrap() error }:
		redactURLErrors(u.Unwrap(), depth+1)
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			redactURLErrors(e, depth+1)
		}
	}
}

// secretParts returns the non-empty secret substrings of raw, longest first, in raw and
// unescaped form: the query, the fragment and the userinfo. An unparseable URL yields its
// part after the first '?' or '#'.
func secretParts(raw string) []string {
	var parts []string
	add := func(s string) {
		if s == "" {
			return
		}
		parts = append(parts, s)
		if u, err := url.QueryUnescape(s); err == nil && u != s && u != "" {
			parts = append(parts, u)
		}
	}
	if u, err := url.Parse(raw); err == nil {
		add(u.RawQuery)
		add(u.Fragment)
		add(u.RawFragment)
		if u.User != nil {
			add(u.User.String())
			add(u.User.Username())
			if p, ok := u.User.Password(); ok {
				add(p)
			}
		}
	} else if i := strings.IndexAny(raw, "?#"); i >= 0 {
		add(raw[i+1:])
	}
	// Longest first, so a substring never leaves part of a longer secret behind.
	slices.SortStableFunc(parts, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return parts
}

// scrubbedError carries error text with the stream URL's secret parts removed.
type scrubbedError struct {
	msg string
	err error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.err }
