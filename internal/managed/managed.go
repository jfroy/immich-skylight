// Package managed is the contract between the recommender, which owns the
// managed publish tag's intent, and the existing sync engine, which alone
// writes to Skylight. Neither side imports the other: the recommender has no
// Skylight client, and sync has no recommendation policy.
package managed

import (
	"context"
	"time"

	"github.com/jfroy/immich-skylight/internal/media"
)

// Selection is what sync may deliver from the managed publish tag. It is
// derived from the last completed, observed projection intersected with
// current approvals; intermediate tag states during projection are never
// exposed.
type Selection struct {
	// TagID is the bound publish tag ("" before binding).
	TagID string
	// Ready is false until a projection has completed at least once; sync
	// then delivers nothing from the managed tag and removes nothing that is
	// managed.
	Ready bool
	// Generation identifies the completed projection.
	Generation  int64
	CompletedAt time.Time
	// Approved maps asset -> approved sanitized rendition digest. Only these
	// assets may be uploaded from the managed tag, and only when the bytes
	// sync prepares have exactly this digest.
	Approved map[string]string
	// Denied maps asset -> urgent revocation reason. Denied assets are
	// removed promptly without waiting for replacements, even while tag
	// projection is failing.
	Denied map[string]string
	// Pairs maps a routine outgoing asset to its incoming replacement: sync
	// deletes the outgoing photo from a frame only after the replacement is
	// confirmed on that frame.
	Pairs map[string]string
	// Known is every asset ever confirmed on the publish tag. Tracked frame
	// photos outside Known are legacy/manual selections.
	Known map[string]bool
	// TransitionApproved allows sync to remove legacy tracked photos that no
	// selector wants any more. Until an operator approves the selector
	// transition, legacy photos are retained.
	TransitionApproved bool
	// Rendition is the Immich rendition ("preview" or "fullsize") the
	// sanitized image is prepared from, with Media parameters. Sync must use
	// exactly these to reproduce the approved bytes.
	Rendition string
	Media     media.Options
}

// Gate is implemented by the recommender and consumed by sync.
type Gate interface {
	// Selection returns the current managed selection.
	Selection(ctx context.Context) (Selection, error)
	// CheckUpload authoritatively refreshes metadata and rechecks current
	// approval immediately before sync writes the prepared rendition.
	CheckUpload(ctx context.Context, assetID, digest string) (bool, error)
	// RequestReanalysis reports that sync prepared bytes whose digest does
	// not match the approval (edited or fallback rendition). The asset is
	// queued for reanalysis and is not uploaded meanwhile.
	RequestReanalysis(ctx context.Context, assetID, reason string)
}

// FrameReport is per-frame delivery status.
type FrameReport struct {
	FrameID                    string
	Tracked                    int
	PendingUploads             int
	PendingDeletes             int
	RetainedPendingReplacement int
}

// SyncReport is the read-only status of the existing sync engine.
type SyncReport struct {
	Ready          bool
	LastPassAt     time.Time
	LastResult     string
	Frames         []FrameReport
	ManagedEnabled bool
	ManagedReady   bool
	Generation     int64
	CompletedAt    time.Time
	Approved       int
	Denied         int
	Blocked        int
	LegacyRetained int
}

// SyncObserver lets the recommender read sync status and nudge a pass. It
// exposes no Skylight operations.
type SyncObserver interface {
	Report() SyncReport
	Trigger()
}
