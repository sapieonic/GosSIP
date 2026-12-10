package netguard

import "bytes"

// SIPCallID returns the Call-ID of the SIP message at the start of b (after
// any leading CRLFs), without parsing it. It looks at the header section
// only: the header lines after the start line up to the first empty line or
// the end of b. A header named "Call-ID" or "i" (compact form), in any case
// and with white space around the name, counts, as in sipgo.
//
// It reports false unless there is exactly one such header and its value,
// trimmed of white space, is non-empty, unfolded and holds only visible
// ASCII without a comma: sipgo would use the last of several Call-ID
// headers and folds continuation lines, so anything it might read
// differently is refused rather than guessed. The result aliases b. It
// never panics and does not allocate.
func SIPCallID(b []byte) ([]byte, bool) {
	_, h := cutLine(skipCRLF(b)) // drop the start line
	var id []byte
	found := false
	for len(h) > 0 {
		line, rest := cutLine(h)
		if len(line) == 0 {
			break // end of headers
		}
		folded := false
		for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
			folded = true
			_, rest = cutLine(rest)
		}
		if c := bytes.IndexByte(line, ':'); c > 0 {
			name := trimLWS(line[:c])
			if equalFold(name, "call-id") || equalFold(name, "i") {
				if found || folded {
					return nil, false
				}
				found, id = true, trimLWS(line[c+1:])
			}
		}
		h = rest
	}
	if !found || !validCallID(id) {
		return nil, false
	}
	return id, true
}

// validCallID accepts a non-empty run of visible ASCII without a comma.
func validCallID(v []byte) bool {
	if len(v) == 0 {
		return false
	}
	for _, c := range v {
		if c <= ' ' || c >= 0x7f || c == ',' {
			return false
		}
	}
	return true
}
