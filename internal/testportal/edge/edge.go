// Package edge is the portal's client of the edge's control, admin and ops endpoints
// (docs/test-portal-design.md §4.3). WP0 defines the seam and a fake; WP2 implements it.
package edge

import (
	"context"
	"errors"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
)

// ErrNoAdmin is returned by the admin calls when no admin token is configured.
var ErrNoAdmin = errors.New("edge: no admin token configured")

// Exchange records one request to the edge and its answer, for the timeline and pages.
type Exchange struct {
	Method, Path string
	Status       int
	ReqBody      []byte // redacted
	RespBody     []byte
	BootID       string // X-Gossip-Boot-Id of the response
	// TraceID is the request's trace id: X-Gossip-Trace-Id of the response, or the one the
	// portal sent in traceparent when the edge returned none (tracing off).
	TraceID        string
	Duration       time.Duration
	Err            *api.Error // decoded error body, if any
	TransportError string
}

// Client talks to one edge. Methods return the decoded 2xx body (nil otherwise), the
// exchange (always filled, also on error) and an error for transport failures and non-2xx
// answers. Safe for concurrent use.
type Client interface {
	Health(ctx context.Context) (*api.Health, Exchange, error)
	ListTrunks(ctx context.Context) (*api.TrunkList, Exchange, error)
	PutTrunk(ctx context.Context, id string, body api.TrunkPutRequest) (*api.Trunk, Exchange, error)
	DeleteTrunk(ctx context.Context, id string) (Exchange, error)
	CheckTrunk(ctx context.Context, id string) (*api.TrunkCheckResult, Exchange, error)
	ListDIDs(ctx context.Context) (*api.DidList, Exchange, error)
	PutDID(ctx context.Context, number string, body api.DidPutRequest) (*api.Did, Exchange, error)
	DeleteDID(ctx context.Context, number string) (Exchange, error)
	Dial(ctx context.Context, req api.CallCreateRequest, idemKey string) (*api.Call, Exchange, error)
	GetCall(ctx context.Context, id string) (*api.Call, Exchange, error)
	Hangup(ctx context.Context, id string) (Exchange, error)
	StartRecording(ctx context.Context, id string) (*api.CallRecording, Exchange, error)
	RecordingLocation(ctx context.Context, id string) (location string, ex Exchange, err error)
	Readyz(ctx context.Context) (status int, body []byte, err error)
	Metrics(ctx context.Context) (*MetricsSnapshot, error)
	AdminHealth(ctx context.Context) (*api.Health, Exchange, error) // ErrNoAdmin when no token
	Drain(ctx context.Context, req api.DrainRequest) (*api.DrainStatus, Exchange, error)
	OnBootID(func(bootID string)) // called when a response carries a boot id not seen before
	MetricsHistory                // the kept scrapes (metrics.go)
}

// Sample is one metric series: its labels (including "consumer" where the metric has one)
// and its value.
type Sample struct {
	Labels map[string]string
	Value  float64
}

// MetricsSnapshot is one scrape of the edge's /metrics, keeping only the series of §4.3
// (and sip_trunks, sip_dids for the admin page). Each slice holds every series of that
// metric; the portal's own view filters with Select on consumer = its id or "none".
type MetricsSnapshot struct {
	At time.Time

	CallsActive          []Sample          // sip_calls_active{consumer,direction}
	TrunkUp              []Sample          // sip_trunk_up{consumer,trunk}
	RegistrationState    []Sample          // sip_registration_state{consumer,trunk}
	FinalResponses       []Sample          // sip_final_responses_total{consumer,direction,trunk,code}
	CallsEnded           []Sample          // sip_calls_ended_total{consumer,status,reason}
	CallbacksDropped     []Sample          // sip_callbacks_dropped_total{consumer,event,reason}
	MediaWSDroppedFrames []Sample          // sip_media_ws_dropped_frames_total{consumer,direction}
	LimitRefusals        []Sample          // sip_limit_refusals_total{consumer,limit}
	Trunks               []Sample          // sip_trunks{consumer}
	DIDs                 []Sample          // sip_dids{consumer}
	DrainState           float64           // sip_drain_state
	BuildInfo            map[string]string // labels of gossip_build_info
}

// Select returns the samples whose labels include every pair of match.
func Select(samples []Sample, match map[string]string) []Sample {
	var out []Sample
next:
	for _, s := range samples {
		for k, v := range match {
			if s.Labels[k] != v {
				continue next
			}
		}
		out = append(out, s)
	}
	return out
}
