package control

import (
	"context"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
)

// The interfaces below are what the control API needs from the rest of the edge. The app
// wiring adapts the real packages (session.Manager, trunks.Registry, dids table, drain) to
// them.
//
// Rules for every implementation:
//
//   - Every lookup is scoped to the consumer passed in. A resource that does not exist, or
//     that belongs to another consumer, is reported the same way: an error whose code is
//     core.ErrNotFound (NotFound(resource, id) is the easy way). Never 403, never a hint.
//   - Outcomes other than success are returned as errors carrying a contract code: an
//     *Error, any error implementing Coded (optionally with ErrorDetails, ErrorSIPStatus,
//     RetryAfterSeconds), *limits.QuotaError, *limits.CapacityError or *netguard.HostError.
//     Errors may be wrapped. Anything else is answered as 500 internal_error.
//   - Returned api models are rendered as they are, except that every "*_at" timestamp is
//     rewritten to UTC with millisecond precision.
//   - The handlers have already authenticated the consumer, validated the request against
//     the schema, and checked consumer URLs against the allowlist (ADR 0022).

// Calls is the call manager (session.Manager) as seen by the control API.
type Calls interface {
	// Dial sends an INVITE and blocks until the first 1xx (returns the call, in state
	// core.StateDialing or core.StateRinging), a final response before any 1xx, or the dial
	// response timeout. ctx is not
	// cancelled when the HTTP client goes away, so the outcome is always known; the method
	// must bound its own wait. Errors, in contract order: not_found (trunk, details.resource =
	// "trunk"), destination_not_allowed, draining, trunk_down, quota_exceeded,
	// capacity_exceeded (all before any INVITE), then auth_rejected, refused, rate_limited,
	// not_sent (after the INVITE; see Pre1xxError for building them). An internal_error after
	// which an INVITE cannot be ruled out has InviteMaybeSent set, and call_id in its details;
	// one before which certainly none left has InviteNotSent set (or, for a Coded error,
	// InviteMaybeSent() false).
	Dial(ctx context.Context, consumer core.ConsumerID, req api.CallCreateRequest) (api.Call, error)
	// Get returns a live call or one that ended less than 24 h ago.
	Get(ctx context.Context, consumer core.ConsumerID, callID string) (api.Call, error)
	// Hangup sends CANCEL or BYE and returns the call in state ending. A call that is
	// already ending returns it again; one that has ended returns not_found.
	Hangup(ctx context.Context, consumer core.ConsumerID, callID string) (api.Call, error)
	// EndFailed ends a call whose dial the consumer is told has failed: like Hangup, but the
	// call ends with internal_error, ended by the system.
	EndFailed(ctx context.Context, consumer core.ConsumerID, callID string) error
	// StartRecording turns recording on for a live call. started is true when recording was
	// off (202) and false when it was already on (200). An ended call gives conflict.
	StartRecording(ctx context.Context, consumer core.ConsumerID, callID string) (rec api.CallRecording, started bool, err error)
	// RecordingURL returns a presigned GET URL for an uploaded recording. A call that was
	// never recorded gives not_found; one still recording or uploading gives conflict with
	// details.recording_status and a retry_after_s.
	RecordingURL(ctx context.Context, consumer core.ConsumerID, callID string) (string, error)
}

// Page selects one page of a list. Limit is 1–500 (default 100 already applied); Cursor is
// the opaque next_cursor of the previous page, "" for the first page. An unknown cursor is
// an invalid_request error.
type Page struct {
	Limit  int
	Cursor string
}

// DefaultPageLimit is the page size when the request has no limit.
const DefaultPageLimit = 100

// Trunks is the trunk registry as seen by the control API.
type Trunks interface {
	// Put creates or replaces the consumer's trunk, resolving and pinning its host
	// (*netguard.HostError → invalid_trunk_host). created reports 201 versus 200.
	Put(ctx context.Context, consumer core.ConsumerID, id string, spec api.TrunkPutRequest) (t api.Trunk, created bool, err error)
	Get(ctx context.Context, consumer core.ConsumerID, id string) (api.Trunk, error)
	// Delete removes the trunk; conflict (details.did_count) while DIDs point at it.
	Delete(ctx context.Context, consumer core.ConsumerID, id string) error
	// List returns one page of the consumer's trunks sorted by id.
	List(ctx context.Context, consumer core.ConsumerID, page Page) (api.TrunkList, error)
	// Check probes the trunk now (at most about 5 s) and returns the result.
	Check(ctx context.Context, consumer core.ConsumerID, id string) (api.TrunkCheckResult, error)
	// Health returns trunk states for the health endpoint: the consumer's own trunks, or
	// every trunk when all is true (admin view; consumer is then empty).
	Health(ctx context.Context, consumer core.ConsumerID, all bool) []api.TrunkHealth
}

// DIDFilter selects one page of DIDs, optionally only those on one trunk.
type DIDFilter struct {
	Page
	TrunkID string // "" for every trunk
}

// DIDs is the DID table as seen by the control API (phase 3).
type DIDs interface {
	// Put claims or updates the consumer's DID. A number owned by another consumer gives
	// did_owned_by_other_consumer (details.number); a trunk_id that is not one of the
	// consumer's trunks gives not_found with details.resource = "trunk"; an unknown fallback
	// clip gives invalid_request. created reports 201 versus 200.
	Put(ctx context.Context, consumer core.ConsumerID, number string, spec api.DidPutRequest) (d api.Did, created bool, err error)
	Get(ctx context.Context, consumer core.ConsumerID, number string) (api.Did, error)
	Delete(ctx context.Context, consumer core.ConsumerID, number string) error
	// List returns one page of the consumer's DIDs sorted by number.
	List(ctx context.Context, consumer core.ConsumerID, filter DIDFilter) (api.DidList, error)
}

// Drainer starts and reports drain mode (ADR 0013).
type Drainer interface {
	// Drain starts draining, or replaces the deadline when already draining, and returns the
	// drain status.
	Drain(ctx context.Context, deadline time.Time) (api.DrainStatus, error)
	// DrainStatus returns the current drain status, or nil when not draining.
	DrainStatus() *api.DrainStatus
}
