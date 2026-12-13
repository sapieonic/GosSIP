package contract

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/pb33f/libopenapi"
	validator "github.com/pb33f/libopenapi-validator"
	"github.com/pb33f/libopenapi-validator/config"
	verrors "github.com/pb33f/libopenapi-validator/errors"
	"github.com/pb33f/libopenapi-validator/helpers"
	"github.com/pb33f/libopenapi-validator/schema_validation"
	v3 "github.com/pb33f/libopenapi/datamodel/high/v3"

	controlapi "github.com/sapieonic/gossip/internal/control/api"
)

// OpenAPI is the bundled control API document, parsed once. It is safe for concurrent use.
type OpenAPI struct {
	// mu serialises the builders that render the shared model (libopenapi mutates it while
	// rendering schemas), so validators can be built from several goroutines.
	mu     sync.Mutex
	doc    libopenapi.Document
	model  *v3.Document
	schema schema_validation.SchemaValidator
}

// NewOpenAPI parses an OpenAPI 3.1 document with no external references (such as the bundle
// in internal/control/api) and builds its model.
func NewOpenAPI(spec []byte) (*OpenAPI, error) {
	doc, err := libopenapi.NewDocument(spec)
	if err != nil {
		return nil, fmt.Errorf("contract: parsing OpenAPI document: %w", err)
	}
	m, err := doc.BuildV3Model()
	if err != nil {
		return nil, fmt.Errorf("contract: building OpenAPI model: %w", err)
	}
	return &OpenAPI{
		doc:    doc,
		model:  &m.Model,
		schema: schema_validation.NewSchemaValidator(config.WithFormatAssertions()),
	}, nil
}

var defaultOpenAPI = sync.OnceValues(func() (*OpenAPI, error) { return NewOpenAPI(controlapi.Spec()) })

// ControlAPI returns the bundled control API document embedded in internal/control/api.
func ControlAPI() (*OpenAPI, error) { return defaultOpenAPI() }

// Model returns the high-level libopenapi model. Callers must not modify it.
func (o *OpenAPI) Model() *v3.Document { return o.model }

// Document returns the libopenapi document the model was built from.
func (o *OpenAPI) Document() libopenapi.Document { return o.doc }

// ValidateComponent checks doc (JSON) against components/schemas/<name>. name may also be
// given as a JSON pointer, "#/components/schemas/<name>", as used in api/fixtures/index.json.
func (o *OpenAPI) ValidateComponent(name string, doc []byte) error {
	short := strings.TrimPrefix(name, "#/components/schemas/")
	subject := "#/components/schemas/" + short
	if o.model.Components == nil || o.model.Components.Schemas == nil {
		return fmt.Errorf("contract: document has no component schemas")
	}
	proxy, ok := o.model.Components.Schemas.Get(short)
	if !ok || proxy == nil {
		return fmt.Errorf("contract: unknown component %q", subject)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	sch, err := proxy.BuildSchema()
	if err != nil || sch == nil {
		return fmt.Errorf("contract: building component %q: %w", subject, err)
	}
	ok, errs := o.schema.ValidateSchemaBytes(sch, doc)
	if ok {
		return nil
	}
	return fromValidatorErrors(subject, errs)
}

// ValidateComponent checks doc against a component schema of the embedded control API.
func ValidateComponent(name string, doc []byte) error {
	o, err := defaultOpenAPI()
	if err != nil {
		return err
	}
	return o.ValidateComponent(name, doc)
}

// NewHTTPValidator builds a request and response validator for this document. Security
// requirements are not checked (authentication is the control layer's job and is answered
// with 401 before validation), formats are asserted.
func (o *OpenAPI) NewHTTPValidator() (*HTTPValidator, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	v := validator.NewValidatorFromV3Model(o.model,
		config.WithFormatAssertions(),
		config.WithoutSecurityValidation(),
	)
	return &HTTPValidator{v: v}, nil
}

// ValidateDocument checks the document against the OpenAPI 3.1 meta-schema.
func (o *OpenAPI) ValidateDocument() error {
	v, errs := validator.NewValidator(o.doc)
	if len(errs) > 0 {
		return fmt.Errorf("contract: building validator: %w", errors.Join(errs...))
	}
	ok, verrs := v.ValidateDocument()
	if ok {
		return nil
	}
	return fromValidatorErrors("OpenAPI document", verrs)
}

func fromValidatorErrors(subject string, errs []*verrors.ValidationError) *Error {
	e := &Error{Subject: subject}
	for _, ve := range errs {
		if ve == nil {
			continue
		}
		if len(ve.SchemaValidationErrors) == 0 {
			loc := ve.ParameterName
			if loc != "" {
				loc = ve.ValidationSubType + " " + loc
			}
			rule := RuleInvalid
			switch {
			case ve.ValidationType == helpers.PathValidation && ve.ParameterName == "":
				rule, loc = RuleUnknownPath, "path"
			case ve.ValidationSubType == helpers.RequestBodyContentType:
				rule = RuleContentType
			}
			reason := ve.Message
			if ve.Reason != "" && ve.Reason != ve.Message {
				reason += ": " + ve.Reason
			}
			e.Violations = append(e.Violations, Violation{Location: loc, Rule: rule, Reason: reason})
			continue
		}
		for _, f := range ve.SchemaValidationErrors {
			if f == nil {
				continue
			}
			loc := f.FieldPath
			switch {
			case len(f.InstancePath) > 0:
				loc = "/" + strings.Join(escapeAll(f.InstancePath), "/")
			case loc == "" && ve.ParameterName != "":
				// A parameter's own schema failed (minimum, pattern, …): name the parameter.
				loc = ve.ValidationSubType + " " + ve.ParameterName
			}
			rule := RuleInvalid
			if kl := f.KeywordLocation; kl != "" {
				rule = ruleWord(kl[strings.LastIndexByte(kl, '/')+1:])
			}
			e.Violations = append(e.Violations, Violation{Location: loc, Rule: rule, Reason: f.Reason})
		}
	}
	return e
}

func escapeAll(tokens []string) []string {
	out := make([]string, len(tokens))
	r := strings.NewReplacer("~", "~0", "/", "~1")
	for i, t := range tokens {
		out[i] = r.Replace(t)
	}
	return out
}
