package sync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/managed"
	"github.com/jfroy/immich-skylight/internal/media"
	"github.com/jfroy/immich-skylight/internal/skylight"
	"github.com/jfroy/immich-skylight/internal/state"
)

// remoteWritesAllowed is checked at each mutation boundary, including
// between frames. Pausing cannot roll back a request already in flight.
func (s *Syncer) remoteWritesAllowed(ctx context.Context) bool {
	if s.gate == nil {
		return true // legacy sync has no recommender pause controls
	}
	p, err := s.st.Pauses(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "cannot read write pause; withholding remote mutation", "err", err)
		return false
	}
	return !p.Scopes[state.PauseAllWrites]
}

// fetchManaged downloads the recommender's configured rendition and
// prepares the sanitized bytes with the shared helper. Only the exact
// approved digest may be uploaded; there is no fallback rendition.
func (s *Syncer) fetchManaged(ctx context.Context, a immich.Asset, sel managed.Selection) (data []byte, digest, rendition string, err error) {
	r := immich.RenditionPreview
	if sel.Rendition == "fullsize" {
		r = immich.RenditionFullsize
	}
	rendition = string(r)
	blob, err := s.im.Download(ctx, a.ID, r, s.cfg.MaxUploadBytes)
	if err != nil {
		return nil, "", rendition, fmt.Errorf("download %s: %w", r, err)
	}
	prep, err := media.Prepare(blob.Data, sel.Media)
	if err != nil {
		return nil, "", rendition, fmt.Errorf("preparing rendition: %w", err)
	}
	return prep.JPEG, prep.Digest, rendition, nil
}

// journaledUpload uploads with a durable per-frame intent. Frames whose
// remote acceptance is unknown stay journaled as unknown outcomes and are
// held (not retried) until an operator records a verified resolution.
func (s *Syncer) journaledUpload(ctx context.Context, a immich.Asset, frames []string, existing state.Sent, ext string, data []byte, caption, digest, rendition string) error {
	rec := state.Sent{Messages: map[string][]int{}, Checksum: a.Checksum, SentAt: time.Now()}
	for f, m := range existing.Messages {
		rec.Messages[f] = m
	}
	var errs []error
	landed := 0
	for _, frame := range frames {
		if !s.remoteWritesAllowed(ctx) {
			return errors.Join(append(errs, errBlocked)...)
		}
		if digest != "" {
			allowed, err := s.gate.CheckUpload(ctx, a.ID, digest)
			if err != nil {
				return errors.Join(append(errs, fmt.Errorf("revalidating managed upload: %w", err))...)
			}
			if !allowed {
				return errors.Join(append(errs, errBlocked)...)
			}
		}
		// The metadata read may have blocked while the operator paused writes.
		if !s.remoteWritesAllowed(ctx) {
			return errors.Join(append(errs, errBlocked)...)
		}
		ids, err := s.st.BeginSyncUpload(ctx, a.ID, []string{frame}, digest, time.Now())
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("journaling upload intent: %w", err))...)
		}
		var o skylight.FrameOutcome
		if !s.remoteWritesAllowed(ctx) {
			// No remote request was issued: this intent is definitely canceled.
			_ = s.st.EndSyncOp(context.WithoutCancel(ctx), ids[frame], false, "", time.Now())
			return errors.Join(append(errs, errBlocked)...)
		}
		o = s.sky.UploadEach(ctx, []string{frame}, ext, data, caption)[0]
		if o.Err == nil {
			rec.Messages[o.FrameID] = o.MessageIDs
			landed++
			// Record each frame before starting another: a pause or a crash
			// must not lose ownership of a previously completed upload.
			if serr := s.st.MarkSent(context.WithoutCancel(ctx), a.ID, rec); serr != nil {
				return fmt.Errorf("recording upload of %s (message ids %v): %w", a.ID, rec.Messages, serr)
			}
		}
		wctx := context.WithoutCancel(ctx)
		id := ids[o.FrameID]
		switch {
		case o.Err == nil:
			_ = s.st.EndSyncOp(wctx, id, false, "", time.Now())
		case o.Ambiguous:
			_ = s.st.EndSyncOp(wctx, id, true, o.Err.Error(), time.Now())
			s.log.WarnContext(ctx, "upload outcome unknown; holding asset on frame until resolved", "asset", a.ID, "frame", o.FrameID, "err", o.Err)
			errs = append(errs, o.Err)
		default:
			_ = s.st.EndSyncOp(wctx, id, false, "", time.Now())
			errs = append(errs, o.Err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		s.record(ctx, "upload_failed", rendition, len(data))
		return err
	}
	s.record(ctx, "success", rendition, len(data))
	s.log.InfoContext(ctx, "uploaded", "asset", a.ID, "rendition", rendition, "format", ext, "bytes", len(data), "frames", landed)
	return nil
}

// mayRemove applies the managed-tag removal rules inside the existing sync
// engine (without a gate, removal behaves as before):
//
//   - urgent revocations (deny set) are removed immediately;
//   - a routine outgoing managed photo is removed from a frame only after
//     its paired replacement is confirmed on that frame, bounding overage and
//     retaining safe photos when a replacement fails;
//   - legacy/manual tracked photos are retained until the operator approves
//     the selector transition.
func (s *Syncer) mayRemove(id, frame string, desired map[string]map[string]bool, tracked map[string]state.Sent, ps *passState) bool {
	if s.gate == nil {
		return true
	}
	sel := ps.sel
	if _, denied := sel.Denied[id]; denied {
		return true
	}
	if sel.Known[id] {
		pair, ok := sel.Pairs[id]
		if !ok {
			return true
		}
		if !desired[pair][frame] {
			// A failed/revoked replacement cannot justify deleting the
			// still-safe outgoing photo. The next plan may choose another.
			ps.retained(frame)
			return false
		}
		if len(tracked[pair].Messages[frame]) > 0 {
			return true
		}
		ps.retained(frame)
		return false
	}
	if sel.TransitionApproved {
		return true
	}
	ps.legacy++
	return false
}

func (ps *passState) retained(frame string) {
	if ps.retainedByFrame == nil {
		ps.retainedByFrame = map[string]int{}
	}
	ps.retainedByFrame[frame]++
}

// publishReport computes the read-only status exposed to the control API.
func (s *Syncer) publishReport(ctx context.Context, ps *passState, passErr error) {
	r := managed.SyncReport{Ready: s.Ready(), LastPassAt: time.Now(), LastResult: "success", ManagedEnabled: s.gate != nil}
	if passErr != nil {
		r.LastResult = "failure: " + passErr.Error()
	}
	if ps != nil {
		r.ManagedReady, r.Generation, r.CompletedAt = ps.sel.Ready, ps.sel.Generation, ps.sel.CompletedAt
		r.Approved, r.Denied, r.Blocked, r.LegacyRetained = len(ps.sel.Approved), len(ps.sel.Denied), ps.blocked, ps.legacy
	}
	tracked, err := s.st.Snapshot(ctx)
	if err == nil {
		for _, f := range s.frames {
			fr := managed.FrameReport{FrameID: f}
			for id, rec := range tracked {
				if len(rec.Messages[f]) == 0 {
					continue
				}
				fr.Tracked++
				if ps != nil && ps.desired != nil && !ps.desired[id][f] {
					fr.PendingDeletes++
				}
			}
			if ps != nil {
				for id, frames := range ps.desired {
					if frames[f] && len(tracked[id].Messages[f]) == 0 {
						fr.PendingUploads++
					}
				}
				fr.RetainedPendingReplacement = ps.retainedByFrame[f]
			}
			r.Frames = append(r.Frames, fr)
		}
	}
	s.report.Store(&r)
}

// Report implements managed.SyncObserver.
func (s *Syncer) Report() managed.SyncReport {
	if s == nil {
		return managed.SyncReport{}
	}
	if r := s.report.Load(); r != nil {
		return *r
	}
	return managed.SyncReport{Ready: s.Ready(), ManagedEnabled: s.gate != nil}
}
