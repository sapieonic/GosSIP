// Package repush runs the boot-id loop and pushes the desired trunks and DIDs to the edge
// (docs/test-portal-design.md §4.4). WP0 defines the seam and a fake; WP2 implements it.
package repush

import (
	"context"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Pusher serialises every PUT of trunks and DIDs (edits and re-pushes never interleave) and
// runs the boot-id loop. Safe for concurrent use.
type Pusher interface {
	PushTrunk(ctx context.Context, t model.DesiredTrunk) (edge.Exchange, error)
	PushDID(ctx context.Context, d model.DesiredDID) (edge.Exchange, error)
	Trigger() // asks the loop to check /v1/health now
	Status() Status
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
