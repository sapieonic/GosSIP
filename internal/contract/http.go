package contract

import (
	"net/http"

	validator "github.com/pb33f/libopenapi-validator"
)

// HTTPValidator checks HTTP requests and responses against the control API document. Build
// it with OpenAPI.NewHTTPValidator or NewControlAPIValidator. It is safe for concurrent use.
type HTTPValidator struct {
	v validator.Validator
}

// NewControlAPIValidator returns an HTTPValidator for the embedded control API document.
func NewControlAPIValidator() (*HTTPValidator, error) {
	o, err := ControlAPI()
	if err != nil {
		return nil, err
	}
	return o.NewHTTPValidator()
}

// ValidateRequest checks path, query and header parameters and the body of r. The body can be
// read again afterwards.
func (h *HTTPValidator) ValidateRequest(r *http.Request) error {
	ok, errs := h.v.ValidateHttpRequestSync(r)
	if ok {
		return nil
	}
	return fromValidatorErrors(r.Method+" "+r.URL.Path, errs)
}

// ValidateResponse checks res (status, headers and body) as the answer to req. In tests, get
// res from httptest.ResponseRecorder.Result().
func (h *HTTPValidator) ValidateResponse(req *http.Request, res *http.Response) error {
	ok, errs := h.v.ValidateHttpResponse(req, res)
	if ok {
		return nil
	}
	return fromValidatorErrors(req.Method+" "+req.URL.Path+" response", errs)
}

// InvalidFunc writes the response for a request that failed validation. err is always a
// *Error.
type InvalidFunc func(w http.ResponseWriter, r *http.Request, err *Error)

// Middleware validates every request before passing it to next. Requests that fail are
// answered by onInvalid and never reach next. Put it after authentication, so that
// unauthenticated requests get 401 rather than a validation error.
func (h *HTTPValidator) Middleware(onInvalid InvalidFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ok, errs := h.v.ValidateHttpRequestSync(r)
			if !ok {
				onInvalid(w, r, fromValidatorErrors(r.Method+" "+r.URL.Path, errs))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
