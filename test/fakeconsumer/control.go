package fakeconsumer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/control/api"
)

var controlValidator = sync.OnceValues(contract.NewControlAPIValidator)

// Control is a control API client acting as the consumer: it wraps the generated client
// with the consumer's bearer token, does not follow redirects (so 302 is visible), and
// validates every response against api/openapi.yaml, recording mismatches as violations of
// the owning Consumer.
type Control struct {
	*api.ClientWithResponses
	c       *Consumer
	baseURL string
	http    *http.Client
}

// Control returns a control API client for the edge at baseURL (for example
// "http://127.0.0.1:8081") using the consumer's token.
func (c *Consumer) Control(baseURL string) *Control { return c.ControlWithToken(baseURL, c.token) }

// ControlWithToken is Control with another bearer token ("" sends none), for admin or
// wrong-token tests.
func (c *Consumer) ControlWithToken(baseURL, token string) *Control {
	v, err := controlValidator()
	if err != nil {
		c.tb.Fatalf("fakeconsumer: control API validator: %v", err)
	}
	hc := &http.Client{
		Transport: &validatingTransport{next: http.DefaultTransport, v: v, c: c, token: token},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	cl, err := api.NewClientWithResponses(baseURL, api.WithHTTPClient(hc))
	if err != nil {
		c.tb.Fatalf("fakeconsumer: control API client: %v", err)
	}
	return &Control{ClientWithResponses: cl, c: c, baseURL: baseURL, http: hc}
}

// validatingTransport adds the bearer token and validates each response against the spec.
type validatingTransport struct {
	next  http.RoundTripper
	v     *contract.HTTPValidator
	mu    sync.Mutex // the validator is not documented as safe for concurrent use
	c     *Consumer
	token string
}

func (t *validatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if t.token != "" {
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	res, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("fakeconsumer: reading control API response: %w", err)
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	t.mu.Lock()
	verr := t.v.ValidateResponse(req, res)
	t.mu.Unlock()
	if verr != nil {
		t.c.violate("control "+req.Method+" "+req.URL.Path, "", "response %d breaks the OpenAPI contract: %v (body %s)", res.StatusCode, verr, body)
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
}

// Dial creates an outbound call (POST /v1/calls). idempotencyKey may be empty.
func (k *Control) Dial(ctx context.Context, req api.CallCreateRequest, idempotencyKey string) (*api.CreateCallResponse, error) {
	var p api.CreateCallParams
	if idempotencyKey != "" {
		p.IdempotencyKey = &idempotencyKey
	}
	return k.CreateCallWithResponse(ctx, &p, req)
}

// Hangup ends a call (DELETE /v1/calls/{id}).
func (k *Control) Hangup(ctx context.Context, callID string) (*api.HangUpCallResponse, error) {
	return k.HangUpCallWithResponse(ctx, callID)
}

// GetCall reads a call (GET /v1/calls/{id}).
func (k *Control) GetCall(ctx context.Context, callID string) (*api.GetCallResponse, error) {
	return k.GetCallWithResponse(ctx, callID)
}

// PutTrunk creates or replaces a trunk (PUT /v1/trunks/{id}).
func (k *Control) PutTrunk(ctx context.Context, id string, t api.TrunkPutRequest) (*api.PutTrunkResponse, error) {
	return k.PutTrunkWithResponse(ctx, id, t)
}

// GetTrunk reads a trunk.
func (k *Control) GetTrunk(ctx context.Context, id string) (*api.GetTrunkResponse, error) {
	return k.GetTrunkWithResponse(ctx, id)
}

// DeleteTrunk deletes a trunk.
func (k *Control) DeleteTrunk(ctx context.Context, id string) (*api.DeleteTrunkResponse, error) {
	return k.DeleteTrunkWithResponse(ctx, id)
}

// CheckTrunk runs an OPTIONS check on a trunk.
func (k *Control) CheckTrunk(ctx context.Context, id string) (*api.CheckTrunkResponse, error) {
	return k.CheckTrunkWithResponse(ctx, id)
}

// ListTrunks lists the consumer's trunks (first page).
func (k *Control) ListTrunks(ctx context.Context) (*api.ListTrunksResponse, error) {
	return k.ListTrunksWithResponse(ctx, &api.ListTrunksParams{})
}

// PutDID claims or updates a DID (PUT /v1/dids/{number}).
func (k *Control) PutDID(ctx context.Context, number string, d api.DidPutRequest) (*api.PutDidResponse, error) {
	return k.PutDidWithResponse(ctx, number, d)
}

// GetDID reads a DID.
func (k *Control) GetDID(ctx context.Context, number string) (*api.GetDidResponse, error) {
	return k.GetDidWithResponse(ctx, number)
}

// DeleteDID releases a DID.
func (k *Control) DeleteDID(ctx context.Context, number string) (*api.DeleteDidResponse, error) {
	return k.DeleteDidWithResponse(ctx, number)
}

// ListDIDs lists the consumer's DIDs (first page).
func (k *Control) ListDIDs(ctx context.Context) (*api.ListDidsResponse, error) {
	return k.ListDidsWithResponse(ctx, &api.ListDidsParams{})
}

// Health reads /v1/health.
func (k *Control) Health(ctx context.Context) (*api.GetHealthResponse, error) {
	return k.GetHealthWithResponse(ctx)
}

// Do sends a raw request (for invalid-body tests) through the same token and validation and
// returns the status and body. path is relative to the base URL, for example "/v1/calls".
func (k *Control) Do(ctx context.Context, method, path string, body []byte, header http.Header) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.baseURL+path, r)
	if err != nil {
		return 0, nil, err
	}
	for name, vals := range header {
		req.Header[name] = vals
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := k.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, b, err
}
