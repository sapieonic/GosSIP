// Package repush runs the boot-id loop and pushes the desired trunks and DIDs to the edge
// (docs/test-portal-design.md §4.4). WP0 defines the seam and a fake; WP2 implements it.
package repush

import (
	"context"
	"net/http"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Pusher serialises every change of trunks and DIDs on the edge together with the change of
// the desired set (edits, deletes and re-pushes never interleave, so a re-push never undoes
// an edit or a delete) and runs the boot-id loop. Safe for concurrent use.
type Pusher interface {
	// SaveTrunk PUTs t and, on 2xx, keeps it as desired, both under the push lock. A
	// *KeepError means the PUT succeeded but the store refused it.
	SaveTrunk(ctx context.Context, t model.DesiredTrunk) (edge.Exchange, error)
	// SaveDID PUTs d and, on 2xx, keeps it as desired, both under the push lock.
	SaveDID(ctx context.Context, d model.DesiredDID) (edge.Exchange, error)
	// DeleteTrunk DELETEs the trunk and, on 2xx or 404, forgets it as desired, under the
	// push lock.
	DeleteTrunk(ctx context.Context, id string) (edge.Exchange, error)
	// DeleteDID DELETEs the DID and, on 2xx or 404, forgets it as desired, under the lock.
	DeleteDID(ctx context.Context, number string) (edge.Exchange, error)
	Trigger() // asks the loop to check /v1/health now
	Status() Status
}

// KeepError is returned by SaveTrunk and SaveDID when the edge took the PUT but the store
// would not keep it for re-push.
type KeepError struct{ Err error }

func (e *KeepError) Error() string { return "pushed, but not kept for re-push: " + e.Err.Error() }

func (e *KeepError) Unwrap() error { return e.Err }

// save keeps what put pushed when it succeeded.
func save(x edge.Exchange, err error, keep func() error) (edge.Exchange, error) {
	if err != nil {
		return x, err
	}
	if kerr := keep(); kerr != nil {
		return x, &KeepError{Err: kerr}
	}
	return x, nil
}

// forget drops the desired entry when the delete succeeded or the edge did not know it.
func forget(x edge.Exchange, err error, drop func()) (edge.Exchange, error) {
	if err == nil || x.Status == http.StatusNotFound {
		drop()
	}
	return x, err
}

// Status is the loop's view of the edge, shown in the layout and on the Status page.
type Status struct {
	BootID, Version string
	Draining        bool
	LastSynced      string // boot id whose re-push fully succeeded
	LastCheck       time.Time
	LastPushOK      bool
	LastPushError   string
	History         []BootSeen // newest first, at most 20
}

// BootSeen is one boot id the loop has seen.
type BootSeen struct {
	BootID, Version string
	FirstSeen       time.Time
	PushOK          bool
	PushError       string
}
