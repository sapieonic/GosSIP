package edge

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/control/api"
)

// FieldError is one local validation problem, shown next to its form field. Field is the
// JSON path with dots ("auth.username"), "" for the whole body.
type FieldError struct {
	Field, Problem string
}

// Patterns of the path parameters (api/openapi.yaml, common schemas).
var (
	TrunkIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	E164Pattern    = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	CallIDPattern  = regexp.MustCompile(`^call_[0-9A-HJKMNP-TV-Z]{26}$`)
)

// ValidateTrunk checks a trunk body against TrunkPutRequest before it is sent.
func ValidateTrunk(b api.TrunkPutRequest) []FieldError { return validate("TrunkPutRequest", b) }

// ValidateDID checks a DID body against DidPutRequest before it is sent.
func ValidateDID(b api.DidPutRequest) []FieldError { return validate("DidPutRequest", b) }

// ValidateCall checks a dial body against CallCreateRequest before it is sent.
func ValidateCall(b api.CallCreateRequest) []FieldError {
	return validate("CallCreateRequest", b)
}

func validate(component string, body any) []FieldError {
	raw, err := json.Marshal(body)
	if err != nil {
		return []FieldError{{Problem: err.Error()}}
	}
	return Violations(contract.ValidateComponent(component, raw))
}

// Violations turns a contract error into field errors (nil for nil).
func Violations(err error) []FieldError {
	if err == nil {
		return nil
	}
	var ce *contract.Error
	if !errors.As(err, &ce) {
		return []FieldError{{Problem: err.Error()}}
	}
	if len(ce.Violations) == 0 {
		return []FieldError{{Problem: "invalid"}}
	}
	out := make([]FieldError, 0, len(ce.Violations))
	for _, v := range ce.Violations {
		f := strings.ReplaceAll(strings.Trim(v.Location, "/"), "/", ".")
		out = append(out, FieldError{Field: f, Problem: v.Reason})
	}
	return out
}
