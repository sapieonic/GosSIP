package edge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Request limits (§4.3).
const (
	DefaultTimeout     = 10 * time.Second // every request but POST /v1/calls
	DefaultDialTimeout = 15 * time.Second // POST /v1/calls: the edge blocks until the first 1xx
	MaxControlBody     = 1 << 20          // control API answers read at most
	MaxReadyzBody      = 64 << 10
	MaxMetricsBody     = 8 << 20
	BootIDHeader       = "X-Gossip-Boot-Id"
	TraceIDHeader      = "X-Gossip-Trace-Id"
	TraceParentHeader  = "traceparent"
	listPageLimit      = 500 // the API's maximum page size
	maxListPages       = 4
)

// ErrNoOps is returned by Readyz and Metrics when no ops URL is configured.
var ErrNoOps = errors.New("edge: no ops URL configured")

// StatusError is returned for an answer with an unexpected HTTP status. Err is the decoded
// error body, when the body is one.
type StatusError struct {
	Status int
	Err    *api.Error
}

func (e *StatusError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("edge: HTTP %d %s", e.Status, e.Err.Error.Code)
	}
	return fmt.Sprintf("edge: unexpected HTTP %d", e.Status)
}

// Options configure New. ControlURL and Token are required.
type Options struct {
	ControlURL string // EDGE_CONTROL_URL
	OpsURL     string // EDGE_OPS_URL; "" disables Readyz and Metrics
	Token      string // consumer token, secret
	AdminToken string // "" disables AdminHealth and Drain, secret

	// Transport is the round tripper under the client (nil: a clone of
	// http.DefaultTransport). Redirects are never followed, whatever it is.
	Transport http.RoundTripper
	Clock     func() time.Time // default time.Now

	Timeout        time.Duration // default DefaultTimeout
	DialTimeout    time.Duration // default DefaultDialTimeout
	ScrapeInterval time.Duration // RunScraper's period; default MetricsInterval
}

// RealClient is the Client of a real edge: the generated control API client (twice: consumer
// and admin token) over a doer that records every exchange, plus the ops endpoints.
type RealClient struct {
	opts   Options
	ctl    *api.ClientWithResponses
	admin  *api.ClientWithResponses // nil without an admin token
	http   *http.Client
	ops    string
	clock  func() time.Time
	ring   *MetricsRing
	scrape sync.Mutex // one scrape at a time

	mu       sync.Mutex
	lastBoot string
	bootFns  []func(string)
}

var _ Client = (*RealClient)(nil)

// New builds a client of the edge described by o.
func New(o Options) (*RealClient, error) {
	if o.Token == "" {
		return nil, errors.New("edge: no consumer token")
	}
	if err := checkBaseURL(o.ControlURL); err != nil {
		return nil, fmt.Errorf("edge: control URL: %w", err)
	}
	if o.OpsURL != "" {
		if err := checkBaseURL(o.OpsURL); err != nil {
			return nil, fmt.Errorf("edge: ops URL: %w", err)
		}
	}
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = DefaultDialTimeout
	}
	if o.ScrapeInterval <= 0 {
		o.ScrapeInterval = MetricsInterval
	}
	tr := o.Transport
	if tr == nil {
		tr = http.DefaultTransport.(*http.Transport).Clone()
	}
	c := &RealClient{
		opts:  o,
		http:  &http.Client{Transport: tr, CheckRedirect: noRedirect},
		ops:   strings.TrimSuffix(o.OpsURL, "/"),
		clock: o.Clock,
		ring:  NewMetricsRing(MetricsKeep),
	}
	var err error
	c.ctl, err = api.NewClientWithResponses(o.ControlURL, api.WithHTTPClient(c), api.WithRequestEditorFn(bearer(o.Token)))
	if err != nil {
		return nil, fmt.Errorf("edge: %w", err)
	}
	if o.AdminToken != "" {
		c.admin, err = api.NewClientWithResponses(o.ControlURL, api.WithHTTPClient(c), api.WithRequestEditorFn(bearer(o.AdminToken)))
		if err != nil {
			return nil, fmt.Errorf("edge: %w", err)
		}
	}
	return c, nil
}

func checkBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("not a URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("want http(s)://host[:port]")
	}
	return nil
}

// noRedirect makes the client return a 3xx as it is: the recording endpoint answers 302 to a
// presigned URL that the portal must never fetch (§4.9).
func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse // guard:M20 never follow a redirect
}

func bearer(token string) api.RequestEditorFn {
	return func(_ context.Context, req *http.Request) error {
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
}

// OnBootID registers fn, called (outside any lock) when a response carries a boot id that
// differs from the last one seen.
func (c *RealClient) OnBootID(fn func(bootID string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bootFns = append(c.bootFns, fn)
}

func (c *RealClient) sawBootID(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	if id == c.lastBoot {
		c.mu.Unlock()
		return
	}
	c.lastBoot = id
	fns := append([]func(string){}, c.bootFns...)
	c.mu.Unlock()
	for _, fn := range fns {
		fn(id)
	}
}

type recKey struct{}

// Do is the HttpRequestDoer of the generated clients: it applies the timeout, sends the
// request, reads the whole (bounded) answer and records the exchange in the recorder carried
// by the request's context.
func (c *RealClient) Do(req *http.Request) (*http.Response, error) {
	x, _ := req.Context().Value(recKey{}).(*Exchange)
	if x == nil {
		x = &Exchange{}
	}
	x.Method, x.Path = req.Method, req.URL.Path
	if req.Header.Get(TraceParentHeader) == "" {
		tp, _ := req.Context().Value(traceParentKey{}).(string)
		if model.TraceIDFromTraceParent(tp) == "" {
			tp = NewTraceParent()
		}
		req.Header.Set(TraceParentHeader, tp)
	}
	x.TraceID = model.TraceIDFromTraceParent(req.Header.Get(TraceParentHeader))
	if req.GetBody != nil {
		if b, err := req.GetBody(); err == nil {
			raw, _ := io.ReadAll(io.LimitReader(b, MaxControlBody))
			_ = b.Close()
			x.ReqBody = model.Redact(raw)
		}
	}
	timeout := c.opts.Timeout
	if req.Method == http.MethodPost && req.URL.Path == "/v1/calls" {
		timeout = c.opts.DialTimeout
	}
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()
	start := c.clock()
	resp, err := c.http.Do(req.WithContext(ctx)) //nolint:gosec // G704: only the configured EDGE_CONTROL_URL (§7.1)
	if err != nil {
		x.Duration = c.clock().Sub(start)
		x.TransportError = transportError(err)
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxControlBody+1))
	x.Duration = c.clock().Sub(start)
	x.Status = resp.StatusCode
	x.BootID = resp.Header.Get(BootIDHeader)
	if id := resp.Header.Get(TraceIDHeader); model.ValidTraceID(id) {
		x.TraceID = id
	}
	if err != nil {
		x.TransportError = transportError(err)
		return nil, err
	}
	if len(body) > MaxControlBody {
		x.TransportError = "response body larger than 1 MiB"
		return nil, errors.New("edge: " + x.TransportError)
	}
	x.RespBody = model.Redact(body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		x.Err = DecodeError(body)
	}
	c.sawBootID(x.BootID)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return resp, nil
}

type traceParentKey struct{}

// WithTraceParent makes the control requests made with ctx carry tp (a W3C traceparent)
// instead of a fresh one; an invalid tp is ignored.
func WithTraceParent(ctx context.Context, tp string) context.Context {
	return context.WithValue(ctx, traceParentKey{}, tp)
}

// NewTraceParent returns a fresh W3C traceparent: version 00, a random 16-byte trace id,
// a random 8-byte parent id and the sampled flag, so the edge (whose sampler follows a
// sampled parent) traces the request.
func NewTraceParent() string {
	var b [24]byte
	for {
		_, _ = rand.Read(b[:])
		tp := "00-" + hex.EncodeToString(b[:16]) + "-" + hex.EncodeToString(b[16:]) + "-01"
		if model.TraceIDFromTraceParent(tp) != "" { // all-zero ids are invalid
			return tp
		}
	}
}

// transportError describes a transport failure without the request URL's query (there is
// none in the control API, but be safe) and without any header.
func transportError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Op + ": " + ue.Err.Error()
	}
	return err.Error()
}

// DecodeError decodes a control API error body; nil when body is not one.
func DecodeError(body []byte) *api.Error {
	var e api.Error
	if err := json.Unmarshal(body, &e); err != nil || e.Error.Code == "" {
		return nil
	}
	return &e
}

// run calls f with a context that records the exchange, and turns the outcome into the
// exchange and an error: a transport error, a decoding error, or a StatusError when the
// status is not one of ok.
func (c *RealClient) run(ctx context.Context, f func(context.Context) error, ok ...int) (Exchange, error) {
	x := &Exchange{}
	err := f(context.WithValue(ctx, recKey{}, x))
	if err != nil {
		if x.TransportError == "" {
			x.TransportError = err.Error()
		}
		return *x, err
	}
	for _, s := range ok {
		if x.Status == s {
			return *x, nil
		}
	}
	return *x, &StatusError{Status: x.Status, Err: x.Err}
}

// Health is GET /v1/health with the consumer token.
func (c *RealClient) Health(ctx context.Context) (*api.Health, Exchange, error) {
	return c.health(ctx, c.ctl)
}

// AdminHealth is GET /v1/health with the admin token (every consumer's trunks).
func (c *RealClient) AdminHealth(ctx context.Context) (*api.Health, Exchange, error) {
	if c.admin == nil {
		return nil, Exchange{Method: http.MethodGet, Path: "/v1/health"}, ErrNoAdmin
	}
	return c.health(ctx, c.admin)
}

func (c *RealClient) health(ctx context.Context, cl *api.ClientWithResponses) (*api.Health, Exchange, error) {
	var out *api.Health
	x, err := c.run(ctx, func(ctx context.Context) error {
		r, err := cl.GetHealthWithResponse(ctx)
		if r != nil {
			out = r.JSON200
		}
		return err
	}, http.StatusOK)
	if err != nil {
		return nil, x, err
	}
	return out, x, nil
}

// ListTrunks lists the consumer's trunks, following next_cursor for a few pages.
func (c *RealClient) ListTrunks(ctx context.Context) (*api.TrunkList, Exchange, error) {
	all := &api.TrunkList{Items: []api.Trunk{}}
	var cursor *string
	var x Exchange
	for range maxListPages {
		var page *api.TrunkList
		var err error
		x, err = c.run(ctx, func(ctx context.Context) error {
			limit := listPageLimit
			r, err := c.ctl.ListTrunksWithResponse(ctx, &api.ListTrunksParams{Limit: &limit, Cursor: cursor})
			if r != nil {
				page = r.JSON200
			}
			return err
		}, http.StatusOK)
		if err != nil {
			return nil, x, err
		}
		all.Items = append(all.Items, page.Items...)
		all.NextCursor = page.NextCursor
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	return all, x, nil
}

// PutTrunk is PUT /v1/trunks/{id}.
func (c *RealClient) PutTrunk(ctx context.Context, id string, body api.TrunkPutRequest) (*api.Trunk, Exchange, error) {
	var out *api.Trunk
	x, err := c.run(ctx, func(ctx context.Context) error {
		r, err := c.ctl.PutTrunkWithResponse(ctx, id, body)
		if r != nil {
			out = r.JSON200
			if out == nil {
				out = r.JSON201
			}
		}
		return err
	}, http.StatusOK, http.StatusCreated)
	if err != nil {
		return nil, x, err
	}
	return out, x, nil
}

// DeleteTrunk is DELETE /v1/trunks/{id}.
func (c *RealClient) DeleteTrunk(ctx context.Context, id string) (Exchange, error) {
	return c.run(ctx, func(ctx context.Context) error {
		_, err := c.ctl.DeleteTrunkWithResponse(ctx, id)
		return err
	}, http.StatusNoContent, http.StatusOK)
}

// CheckTrunk is POST /v1/trunks/{id}/check.
func (c *RealClient) CheckTrunk(ctx context.Context, id string) (*api.TrunkCheckResult, Exchange, error) {
	var out *api.TrunkCheckResult
	x, err := c.run(ctx, func(ctx context.Context) error {
		r, err := c.ctl.CheckTrunkWithResponse(ctx, id)
		if r != nil {
			out = r.JSON200
		}
		return err
	}, http.StatusOK)
	if err != nil {
		return nil, x, err
	}
	return out, x, nil
}

// ListDIDs lists the consumer's DIDs, following next_cursor for a few pages.
func (c *RealClient) ListDIDs(ctx context.Context) (*api.DidList, Exchange, error) {
	all := &api.DidList{Items: []api.Did{}}
	var cursor *string
	var x Exchange
	for range maxListPages {
		var page *api.DidList
		var err error
		x, err = c.run(ctx, func(ctx context.Context) error {
			limit := listPageLimit
			r, err := c.ctl.ListDidsWithResponse(ctx, &api.ListDidsParams{Limit: &limit, Cursor: cursor})
			if r != nil {
				page = r.JSON200
			}
			return err
		}, http.StatusOK)
		if err != nil {
			return nil, x, err
		}
		all.Items = append(all.Items, page.Items...)
		all.NextCursor = page.NextCursor
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	return all, x, nil
}

// PutDID is PUT /v1/dids/{number}.
func (c *RealClient) PutDID(ctx context.Context, number string, body api.DidPutRequest) (*api.Did, Exchange, error) {
	var out *api.Did
	x, err := c.run(ctx, func(ctx context.Context) error {
		r, err := c.ctl.PutDidWithResponse(ctx, number, body)
		if r != nil {
			out = r.JSON200
			if out == nil {
				out = r.JSON201
			}
		}
		return err
	}, http.StatusOK, http.StatusCreated)
	if err != nil {
		return nil, x, err
	}
	return out, x, nil
}

// DeleteDID is DELETE /v1/dids/{number}.
func (c *RealClient) DeleteDID(ctx context.Context, number string) (Exchange, error) {
	return c.run(ctx, func(ctx context.Context) error {
		_, err := c.ctl.DeleteDidWithResponse(ctx, number)
		return err
	}, http.StatusNoContent, http.StatusOK)
}

// Dial is POST /v1/calls with an Idempotency-Key (none when idemKey is "").
func (c *RealClient) Dial(ctx context.Context, req api.CallCreateRequest, idemKey string) (*api.Call, Exchange, error) {
	var out *api.Call
	params := &api.CreateCallParams{}
	if idemKey != "" {
		params.IdempotencyKey = &idemKey
	}
	x, err := c.run(ctx, func(ctx context.Context) error {
		r, err := c.ctl.CreateCallWithResponse(ctx, params, req)
		if r != nil {
			out = r.JSON201
		}
		return err
	}, http.StatusCreated)
	if err != nil {
		return nil, x, err
	}
	return out, x, nil
}

// GetCall is GET /v1/calls/{id}.
func (c *RealClient) GetCall(ctx context.Context, id string) (*api.Call, Exchange, error) {
	var out *api.Call
	x, err := c.run(ctx, func(ctx context.Context) error {
		r, err := c.ctl.GetCallWithResponse(ctx, id)
		if r != nil {
			out = r.JSON200
		}
		return err
	}, http.StatusOK)
	if err != nil {
		return nil, x, err
	}
	return out, x, nil
}

// Hangup is DELETE /v1/calls/{id}.
func (c *RealClient) Hangup(ctx context.Context, id string) (Exchange, error) {
	return c.run(ctx, func(ctx context.Context) error {
		_, err := c.ctl.HangUpCallWithResponse(ctx, id)
		return err
	}, http.StatusAccepted, http.StatusOK)
}

// StartRecording is POST /v1/calls/{id}/recording.
func (c *RealClient) StartRecording(ctx context.Context, id string) (*api.CallRecording, Exchange, error) {
	var out *api.CallRecording
	x, err := c.run(ctx, func(ctx context.Context) error {
		r, err := c.ctl.StartRecordingWithResponse(ctx, id)
		if r != nil {
			out = r.JSON200
			if out == nil {
				out = r.JSON202
			}
		}
		return err
	}, http.StatusOK, http.StatusAccepted)
	if err != nil {
		return nil, x, err
	}
	return out, x, nil
}

// RecordingLocation is GET /v1/calls/{id}/recording without following the redirect: on 302
// it returns the Location header. The location is never put in the exchange (it is a
// presigned URL); callers must not log or store it either.
func (c *RealClient) RecordingLocation(ctx context.Context, id string) (string, Exchange, error) {
	var loc string
	x, err := c.run(ctx, func(ctx context.Context) error {
		r, err := c.ctl.GetRecordingWithResponse(ctx, id)
		if r != nil && r.HTTPResponse != nil && r.HTTPResponse.StatusCode == http.StatusFound {
			loc = r.HTTPResponse.Header.Get("Location")
		}
		return err
	}, http.StatusFound)
	if err != nil {
		return "", x, err
	}
	x.RespBody = nil // a 302 body could repeat the URL
	return loc, x, nil
}

// Drain is POST /v1/admin/drain with the admin token.
func (c *RealClient) Drain(ctx context.Context, req api.DrainRequest) (*api.DrainStatus, Exchange, error) {
	if c.admin == nil {
		return nil, Exchange{Method: http.MethodPost, Path: "/v1/admin/drain"}, ErrNoAdmin
	}
	var out *api.DrainStatus
	x, err := c.run(ctx, func(ctx context.Context) error {
		r, err := c.admin.StartDrainWithResponse(ctx, req)
		if r != nil {
			out = r.JSON202
		}
		return err
	}, http.StatusAccepted)
	if err != nil {
		return nil, x, err
	}
	return out, x, nil
}

// opsGet fetches path from the ops listener (no token), reading at most limit bytes.
func (c *RealClient) opsGet(ctx context.Context, path string, limit int64) (int, []byte, error) {
	if c.ops == "" {
		return 0, nil, ErrNoOps
	}
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.ops+path, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("edge: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, errors.New("edge: " + transportError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return resp.StatusCode, nil, errors.New("edge: " + transportError(err))
	}
	if int64(len(body)) > limit {
		return resp.StatusCode, nil, fmt.Errorf("edge: %s body larger than %d bytes", path, limit)
	}
	return resp.StatusCode, body, nil
}

// Readyz is GET {ops}/readyz; the body is returned as it is.
func (c *RealClient) Readyz(ctx context.Context) (int, []byte, error) {
	return c.opsGet(ctx, "/readyz", MaxReadyzBody)
}
