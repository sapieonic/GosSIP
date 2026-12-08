package contract

import (
	"strings"
)

// Violation is one reason a payload does not match its contract.
type Violation struct {
	// Location is a JSON pointer into the payload ("/sip_status"), "" for the whole document,
	// or for HTTP checks the part of the request that failed ("header X-Foo", "query limit").
	Location string
	// Reason says what is wrong, in the validator's words.
	Reason string
}

// Error reports why a payload or HTTP exchange does not match its contract.
type Error struct {
	// Subject names what was checked: a schema ("callback-hangup.json"), an OpenAPI component
	// ("#/components/schemas/Call") or an operation ("POST /v1/calls").
	Subject    string
	Violations []Violation
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("contract: ")
	b.WriteString(e.Subject)
	b.WriteString(": ")
	if len(e.Violations) == 0 {
		b.WriteString("invalid")
		return b.String()
	}
	for i, v := range e.Violations {
		if i > 0 {
			b.WriteString("; ")
		}
		if v.Location != "" {
			b.WriteString(v.Location)
			b.WriteString(": ")
		}
		b.WriteString(v.Reason)
	}
	return b.String()
}

// First returns the first violation, or a zero Violation when there is none. The control API
// uses it to fill details.field and details.problem of invalid_request.
func (e *Error) First() Violation {
	if len(e.Violations) == 0 {
		return Violation{}
	}
	return e.Violations[0]
}
