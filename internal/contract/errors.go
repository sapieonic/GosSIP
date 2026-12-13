package contract

import (
	"errors"
	"strings"
)

// Violation is one reason a payload does not match its contract.
type Violation struct {
	// Location is a JSON pointer into the payload ("/sip_status"), "" for the whole document,
	// or for HTTP checks the part of the request that failed ("header X-Foo", "query limit",
	// "path").
	Location string
	// Rule is the rule that failed, as a short word that never holds a value from the
	// payload: the JSON Schema keyword ("pattern", "format", "required", "type",
	// "maxLength", "additionalProperties", ...) or one of invalid_json, unknown_path,
	// content_type, unknown_event, wrong_direction and invalid.
	Rule string
	// Reason says what is wrong, in the validator's words. It often quotes the value that
	// failed (a URL with its token, a number): never log it or send it to a client. Error
	// leaves it out; Detail includes it, for tests and test tools.
	Reason string
}

// Error reports why a payload or HTTP exchange does not match its contract.
type Error struct {
	// Subject names what was checked: a schema ("callback-hangup.json"), an OpenAPI component
	// ("#/components/schemas/Call") or an operation ("POST /v1/calls").
	Subject    string
	Violations []Violation
}

// Error names the subject and, for each violation, its location and rule. It never holds
// a value from the payload (ADR 0040), so it is safe to log: a location segment that is
// not a property name of the contract (a key the client chose in a map such as
// stream_params) is shown as "*".
func (e *Error) Error() string {
	return e.render(safeLocation, func(v Violation) string { return v.rule() }) // guard:M47 — no submitted value in a contract error
}

// Detail is Error with each violation's full location and Reason, in the validator's
// words. Reasons quote the values that failed: use it only in tests and test tools, never
// in a log line or a response of the edge.
func (e *Error) Detail() string {
	return e.render(func(loc string) string { return loc }, func(v Violation) string { return v.Reason })
}

// Detail returns err's Detail when it is an *Error, else err.Error().
func Detail(err error) string {
	var ce *Error
	if errors.As(err, &ce) {
		return ce.Detail()
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

func (v Violation) rule() string {
	if v.Rule == "" {
		return RuleInvalid
	}
	return v.Rule
}

func (e *Error) render(where func(string) string, what func(Violation) string) string {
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
			b.WriteString(where(v.Location))
			b.WriteString(": ")
		}
		b.WriteString(what(v))
	}
	return b.String()
}

// Rules that are not JSON Schema keywords.
const (
	RuleInvalid        = "invalid"
	RuleInvalidJSON    = "invalid_json"
	RuleUnknownPath    = "unknown_path"
	RuleContentType    = "content_type"
	RuleUnknownEvent   = "unknown_event"
	RuleWrongDirection = "wrong_direction"
)

// ruleWord keeps a keyword only if it is a plain word (letters, digits, '_'), so that a
// rule can never carry anything else; otherwise it is RuleInvalid.
func ruleWord(s string) string {
	if s == "" || len(s) > 40 {
		return RuleInvalid
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '$' {
			return RuleInvalid
		}
	}
	return s
}

// First returns the first violation, or a zero Violation when there is none. The control API
// uses it to fill details.field and details.problem of invalid_request.
func (e *Error) First() Violation {
	if len(e.Violations) == 0 {
		return Violation{}
	}
	return e.Violations[0]
}
