// Package sync pushes selected Immich assets to Skylight frames and keeps a
// record of what has been sent.
package sync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"text/template"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/httpx"
	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/managed"
	"github.com/jfroy/immich-skylight/internal/metrics"
	"github.com/jfroy/immich-skylight/internal/skylight"
	"github.com/jfroy/immich-skylight/internal/state"
)

var tracer = otel.Tracer("github.com/jfroy/immich-skylight/internal/sync")

// Syncer coordinates one or more sync passes.
type Syncer struct {
	cfg  *config.Config
	im   *immich.Client
	sky  *skylight.Client
	st   *state.State
	log  *slog.Logger
	rec  *metrics.Recorder
	tags []string // resolved Immich tag IDs (apply to all frames)
	// selectors are the IMMICH_TAGS entries that tags was resolved from.
	selectors []string
	frames    []string // resolved Skylight frame IDs, in configured order
	// frameTags maps Immich tag ID -> Skylight frame ID for per-frame tags.
	frameTags map[string]string

	// gate is the recommender's managed publish-tag contract (nil when the
	// recommender is disabled). With a gate, remote writes are journaled so
	// unknown outcomes are held rather than replayed.
	gate   managed.Gate
	report atomic.Pointer[managed.SyncReport]

	// oversized holds assets already reported as over the upload limit.
	oversized map[string]bool

	ready   atomic.Bool
	trigger chan struct{}
}

// passState carries per-pass managed selection details.
type passState struct {
	sel     managed.Selection
	managed map[string]string // asset -> approved digest (managed source)
	holds   map[string]map[string]bool
	blocked int
	legacy  int
	desired map[string]map[string]bool
	// retainedByFrame counts outgoing photos kept until their replacement lands.
	retainedByFrame map[string]int
}

// Options for New.
type Options struct {
	Config  *config.Config
	State   *state.State
	Logger  *slog.Logger
	Metrics *metrics.Recorder
	// SkylightBaseURL overrides the Skylight API base (tests).
	SkylightBaseURL string
	// Version is reported in the Immich User-Agent.
	Version string
	// Gate connects the recommender's managed publish tag (optional).
	Gate managed.Gate
}

// New wires up clients and resolves tags and frames. It fails fast on bad
// credentials or unknown tag/frame names.
func New(ctx context.Context, o Options) (*Syncer, error) {
	ctx, span := tracer.Start(ctx, "sync.Setup")
	defer span.End()

	cfg := o.Config
	s := &Syncer{cfg: cfg, st: o.State, log: o.Logger, rec: o.Metrics, trigger: make(chan struct{}, 1), gate: o.Gate, oversized: map[string]bool{}}
	var err error

	s.im, err = immich.New(immich.Options{
		BaseURL:    cfg.ImmichURL,
		APIKey:     cfg.ImmichAPIKey,
		HTTPClient: httpx.NewClient(o.Metrics, func(*http.Request) string { return "immich" }, 5*time.Minute),
		UserAgent:  "immich-skylight/" + o.Version,
	})
	if err != nil {
		return nil, fail(span, err)
	}

	skyHTTP := httpx.NewClient(o.Metrics, nil, 5*time.Minute)
	s.sky, err = skylight.New(skylight.Options{
		Email:       cfg.SkylightEmail,
		Password:    cfg.SkylightPassword,
		Fingerprint: o.State.Fingerprint,
		Store:       &tokenStore{o.State},
		HTTPClient:  skyHTTP,
		Logger:      o.Logger,
		Metrics:     o.Metrics,
		BaseURL:     o.SkylightBaseURL,
	})
	if err != nil {
		return nil, err
	}

	if _, err := s.im.Me(ctx); err != nil {
		return nil, fail(span, fmt.Errorf("immich auth check failed: %w", err))
	}
	// The managed publish tag is resolved by the recommender (exact ID,
	// adoption-checked) and consumed only through the gate; resolving it
	// here by name would bypass the approval guard.
	selectors := cfg.Tags
	if s.gate != nil && cfg.Recommend != nil {
		selectors = nil
		for _, t := range cfg.Tags {
			if !strings.EqualFold(t, cfg.Recommend.PublishTag) {
				selectors = append(selectors, t)
			}
		}
	}
	s.selectors = selectors
	if s.tags, err = s.im.ResolveTags(ctx, selectors); err != nil {
		return nil, fail(span, err)
	}
	if err := s.sky.Authenticate(ctx); err != nil {
		return nil, fail(span, err)
	}
	frames, err := s.sky.Frames(ctx)
	if err != nil {
		return nil, fail(span, fmt.Errorf("listing skylight frames: %w", err))
	}
	if s.frames, err = selectFrames(frames, cfg.FrameIDs, cfg.FrameNames); err != nil {
		return nil, fail(span, err)
	}
	var targets []skylight.Frame
	for _, id := range s.frames {
		for _, f := range frames {
			if f.ID == id {
				targets = append(targets, f)
				s.log.Info("target frame", "id", f.ID, "name", f.Name)
			}
		}
	}
	if err := s.setupFrameTags(ctx, targets); err != nil {
		return nil, fail(span, err)
	}
	s.ready.Store(true)
	return s, nil
}

// setupFrameTags reconciles per-frame Immich tags with the target frames:
//
//   - a frame with no recorded tag gets one upserted from the template;
//   - a frame whose recorded tag no longer matches the rendered path is
//     renamed in place when only the leaf changed (frame renamed in
//     Skylight), otherwise a new tag is upserted and the old one left alone
//     with a warning;
//   - recorded tags for frames that are no longer targets are deleted when
//     PRUNE_FRAME_TAGS is set, else reported.
func (s *Syncer) setupFrameTags(ctx context.Context, frames []skylight.Frame) error {
	s.frameTags = map[string]string{}
	if s.cfg.FrameTagTemplate == "" {
		return nil
	}
	ctx, span := tracer.Start(ctx, "sync.SetupFrameTags")
	defer span.End()

	tmpl, err := template.New("frame_tag").Parse(s.cfg.FrameTagTemplate)
	if err != nil {
		return fmt.Errorf("IMMICH_FRAME_TAG_TEMPLATE: %w", err)
	}
	recorded, err := s.st.FrameTags(ctx)
	if err != nil {
		return fmt.Errorf("reading frame tags: %w", err)
	}
	existing, err := s.im.Tags(ctx)
	if err != nil {
		return err
	}
	byID := map[string]immich.Tag{}
	for _, t := range existing {
		byID[t.ID] = t
	}

	var toUpsert []string
	var upsertFrames []skylight.Frame
	seenValue := map[string]string{}
	for _, f := range frames {
		var b strings.Builder
		if err := tmpl.Execute(&b, f); err != nil {
			return fmt.Errorf("rendering frame tag for %q: %w", f.Name, err)
		}
		want := strings.Trim(strings.TrimSpace(b.String()), "/")
		if want == "" {
			return fmt.Errorf("frame tag template rendered empty for frame %q", f.Name)
		}
		if other, dup := seenValue[want]; dup {
			return fmt.Errorf("frame tag %q resolves to both frame %s and %s; make the template unique per frame", want, other, f.ID)
		}
		seenValue[want] = f.ID

		rec, have := recorded[f.ID]
		cur, alive := byID[rec.TagID]
		switch {
		case have && alive && strings.EqualFold(cur.Value, want):
			s.frameTags[cur.ID] = f.ID
			if cur.Value != rec.TagValue {
				_ = s.st.SetFrameTag(ctx, state.FrameTag{FrameID: f.ID, TagID: cur.ID, TagValue: cur.Value})
			}
		case have && alive && parentOf(cur.Value) == parentOf(want):
			// Frame renamed: rename our tag so its photos follow.
			if !s.remoteWritesAllowed(ctx) {
				return errBlocked
			}
			if err := s.im.RenameTag(ctx, cur.ID, leafOf(want)); err != nil {
				return fmt.Errorf("renaming frame tag %q -> %q (needs tag.update): %w", cur.Value, want, err)
			}
			s.log.InfoContext(ctx, "frame tag renamed", "frame", f.Name, "from", cur.Value, "to", want)
			if err := s.st.SetFrameTag(ctx, state.FrameTag{FrameID: f.ID, TagID: cur.ID, TagValue: want}); err != nil {
				return err
			}
			s.frameTags[cur.ID] = f.ID
		default:
			if have && alive {
				n, _ := s.tagAssetCount(ctx, cur.ID)
				s.log.WarnContext(ctx, "frame tag path changed beyond a rename; leaving old tag in place",
					"frame", f.Name, "old", cur.Value, "new", want, "assets_on_old_tag", n)
			}
			toUpsert = append(toUpsert, want)
			upsertFrames = append(upsertFrames, f)
		}
	}

	if len(toUpsert) > 0 {
		if !s.remoteWritesAllowed(ctx) {
			return errBlocked
		}
		tags, err := s.im.UpsertTags(ctx, toUpsert)
		if err != nil {
			return err
		}
		for i, t := range tags {
			f := upsertFrames[i]
			s.frameTags[t.ID] = f.ID
			if err := s.st.SetFrameTag(ctx, state.FrameTag{FrameID: f.ID, TagID: t.ID, TagValue: t.Value}); err != nil {
				return err
			}
			s.log.InfoContext(ctx, "frame tag", "frame", f.Name, "tag", t.Value, "tag_id", t.ID)
		}
	}

	// Stale records: frames no longer targeted.
	targets := map[string]bool{}
	for _, f := range frames {
		targets[f.ID] = true
	}
	for frameID, rec := range recorded {
		if targets[frameID] {
			continue
		}
		cur, alive := byID[rec.TagID]
		if !alive {
			_ = s.st.ForgetFrameTag(ctx, frameID)
			continue
		}
		if !s.cfg.PruneFrameTags {
			n, _ := s.tagAssetCount(ctx, cur.ID)
			s.log.WarnContext(ctx, "frame is no longer a target; its tag remains (set PRUNE_FRAME_TAGS=true to delete)",
				"frame_id", frameID, "tag", cur.Value, "assets", n)
			continue
		}
		if !s.remoteWritesAllowed(ctx) {
			return errBlocked
		}
		if err := s.im.DeleteTag(ctx, cur.ID); err != nil {
			return fmt.Errorf("pruning frame tag %q (needs tag.delete): %w", cur.Value, err)
		}
		s.log.InfoContext(ctx, "frame tag pruned", "frame_id", frameID, "tag", cur.Value)
		if err := s.st.ForgetFrameTag(ctx, frameID); err != nil {
			return err
		}
	}
	return nil
}

func parentOf(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[:i]
	}
	return ""
}

func leafOf(path string) string {
	return path[strings.LastIndex(path, "/")+1:]
}

// Trigger requests a sync pass from Run: at once, or triggerGap after the
// previous pass if that is later. It never blocks; if a pass is already queued
// the request is coalesced.
func (s *Syncer) Trigger() {
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

// Ready reports whether setup completed (used by the readiness probe).
func (s *Syncer) Ready() bool { return s != nil && s.ready.Load() }

// triggerGap is the minimum time between a pass and the next triggered one.
// Immich sends a webhook for each tagged photo, so tagging many of them, as
// the recommender does, would otherwise run passes back to back.
const triggerGap = 10 * time.Second

// Run performs sync passes until ctx is cancelled.
func (s *Syncer) Run(ctx context.Context) error { return s.loop(ctx, s.Once) }

func (s *Syncer) loop(ctx context.Context, pass func(context.Context) error) error {
	t := time.NewTicker(s.cfg.Interval)
	defer t.Stop()
	for {
		if err := pass(ctx); err != nil && !errors.Is(err, context.Canceled) {
			s.log.Error("sync pass failed", "err", err)
		}
		gap := time.After(triggerGap)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		case <-s.trigger:
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-gap:
			}
			// The next pass also serves requests made during the wait.
			select {
			case <-s.trigger:
			default:
			}
			s.log.Info("sync triggered by webhook")
		}
	}
}

// Once performs a single sync pass.
func (s *Syncer) Once(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "sync.Pass", trace.WithNewRoot())
	start := time.Now()
	selected := 0
	defer func() {
		result := "success"
		if err != nil {
			result = "failure"
			fail(span, err)
		}
		if s.rec != nil {
			tracked, _ := s.st.Count(context.WithoutCancel(ctx))
			s.rec.SyncFinished(ctx, result, time.Since(start), selected, tracked)
		}
		span.End()
	}()
	log := s.log

	ps := &passState{managed: map[string]string{}}
	defer func() { s.publishReport(context.WithoutCancel(ctx), ps, err) }()
	desired, assets, err := s.desired(ctx, ps)
	if err != nil {
		return err
	}
	ps.desired = desired
	selected = len(desired)

	tracked, err := s.st.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("reading state: %w", err)
	}
	if s.gate != nil {
		// Unknown remote outcomes hold that asset on that frame: never
		// replay an upload whose acceptance is unknown.
		if ps.holds, err = s.st.UnknownSyncHolds(ctx); err != nil {
			return fmt.Errorf("reading sync journal: %w", err)
		}
	}

	// Diff desired (asset -> frames) against tracked (asset -> frame -> msgs).
	type job struct {
		asset  immich.Asset
		frames []string
	}
	var uploads []job
	for _, a := range assets { // Search order is newest-first; reversed below
		want := desired[a.ID]
		have := tracked[a.ID].Messages
		var missing []string
		for _, f := range s.frames {
			if want[f] && len(have[f]) == 0 && !ps.holds[a.ID][f] {
				missing = append(missing, f)
			}
		}
		if len(missing) > 0 {
			uploads = append(uploads, job{a, missing})
		}
	}
	span.SetAttributes(attribute.Int("selected", len(desired)), attribute.Int("pending", len(uploads)))
	log.InfoContext(ctx, "sync pass", "selected", len(desired), "pending_uploads", len(uploads))

	var sent, failed, oversized int
	for i := len(uploads) - 1; i >= 0; i-- { // oldest first so the frame stays chronological
		j := uploads[i]
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.upload(ctx, j.asset, j.frames, tracked[j.asset.ID], ps); err != nil {
			if errors.Is(err, errBlocked) {
				continue
			}
			if errors.Is(err, immich.ErrTooLarge) {
				// Permanent until Immich has a smaller rendition: not a failed
				// pass, and worth one warning rather than one per pass.
				oversized++
				level := slog.LevelWarn
				if s.oversized[j.asset.ID] {
					level = slog.LevelDebug
				}
				s.oversized[j.asset.ID] = true
				log.Log(ctx, level, "asset skipped: every rendition exceeds the upload limit", "asset", j.asset.ID, "file", j.asset.OriginalFileName, "err", err)
				continue
			}
			failed++
			log.WarnContext(ctx, "upload failed", "asset", j.asset.ID, "file", j.asset.OriginalFileName, "err", err)
			continue
		}
		sent++
	}

	var removed int
	if s.cfg.RemoveUnselected {
		// Re-read: uploads above changed per-frame records (e.g. an asset moved
		// between frames), and removal must not act on the stale snapshot.
		if tracked, err = s.st.Snapshot(ctx); err != nil {
			return fmt.Errorf("re-reading state: %w", err)
		}
		removed = s.removeUnselected(ctx, desired, tracked, ps)
	}

	span.SetAttributes(attribute.Int("sent", sent), attribute.Int("failed", failed), attribute.Int("too_large", oversized), attribute.Int("removed", removed))
	log.InfoContext(ctx, "sync pass done", "sent", sent, "failed", failed, "too_large", oversized, "removed", removed, "blocked", ps.blocked, "took", time.Since(start).Round(time.Millisecond))
	if failed > 0 && sent == 0 && len(uploads) > 0 {
		return fmt.Errorf("all %d uploads failed", failed)
	}
	return nil
}

// errBlocked marks a managed upload withheld by the approval guard.
var errBlocked = errors.New("managed upload withheld")

// desired computes, for every selected asset, the set of frames it should be
// on: favorites and IMMICH_TAGS go to all target frames; a per-frame tag adds
// only its frame. Assets are returned in search order (newest first).
func (s *Syncer) desired(ctx context.Context, ps *passState) (map[string]map[string]bool, []immich.Asset, error) {
	desired := map[string]map[string]bool{}
	var order []immich.Asset
	add := func(a immich.Asset, frames []string) {
		set, ok := desired[a.ID]
		if !ok {
			set = map[string]bool{}
			desired[a.ID] = set
			order = append(order, a)
		}
		for _, f := range frames {
			set[f] = true
		}
	}

	// Each query is a separate search so the union is computed here.
	type q struct {
		query  immich.Query
		frames []string
		what   string
	}
	var queries []q
	if s.cfg.Favorites {
		queries = append(queries, q{immich.Query{IsFavorite: true, IncludeVideo: s.cfg.IncludeVideo}, s.frames, "favorites"})
	}
	if len(s.tags) > 0 {
		queries = append(queries, q{immich.Query{TagIDs: s.tags, IncludeVideo: s.cfg.IncludeVideo}, s.frames, "tags"})
	}
	for tagID, frameID := range s.frameTags {
		queries = append(queries, q{immich.Query{TagIDs: []string{tagID}, IncludeVideo: s.cfg.IncludeVideo}, []string{frameID}, "frame tag"})
	}
	skippedVideos := 0
	for _, qq := range queries {
		qq.query.IncludeVideo = true // filter here so skipped videos can be reported
		for a, err := range s.im.Assets(ctx, qq.query) {
			if err != nil {
				return nil, nil, fmt.Errorf("searching %s: %w", qq.what, err)
			}
			if a.Type == "VIDEO" && !s.cfg.IncludeVideo {
				skippedVideos++
				continue
			}
			add(a, qq.frames)
		}
	}
	if err := s.verifyTags(ctx); err != nil {
		return nil, nil, err
	}
	if skippedVideos > 0 {
		s.log.InfoContext(ctx, "videos selected but INCLUDE_VIDEOS is false; skipping", "count", skippedVideos)
	}
	if s.gate != nil {
		if err := s.managedDesired(ctx, ps, add); err != nil {
			return nil, nil, err
		}
	}
	return desired, order, nil
}

// verifyTags checks that the tags just searched still exist. Immich answers a
// search for a deleted tag with no results, which REMOVE_UNSELECTED would take
// for an empty selection. It runs after the searches so that a tag deleted
// meanwhile is caught too. A renamed tag keeps its ID and stays selected.
func (s *Syncer) verifyTags(ctx context.Context) error {
	if len(s.tags) == 0 && len(s.frameTags) == 0 {
		return nil
	}
	all, err := s.im.Tags(ctx)
	if err != nil {
		return fmt.Errorf("verifying selected tags: %w", err)
	}
	alive := map[string]bool{}
	byValue := map[string]string{}
	for _, t := range all {
		alive[t.ID] = true
		byValue[strings.ToLower(t.Value)] = t.ID
	}
	for id, frame := range s.frameTags {
		if alive[id] {
			continue
		}
		if err := s.replaceFrameTag(ctx, id, frame, byValue); err != nil {
			return err
		}
	}
	for _, id := range s.tags {
		if alive[id] {
			continue
		}
		tags, err := s.im.ResolveTags(ctx, s.selectors)
		if err != nil {
			return fmt.Errorf("a selected tag was deleted in Immich; nothing was changed: %w", err)
		}
		s.tags = tags
		return errors.New("a selected tag was replaced in Immich; the next pass uses the new one")
	}
	return nil
}

// replaceFrameTag handles the deletion of a frame's tag. A tag recreated under
// the same path is adopted for the next pass. An unused tag (Immich's tag
// cleanup deletes those) is created again. Otherwise the pass must stop: the
// photos on the frame may have been selected by the lost tag.
func (s *Syncer) replaceFrameTag(ctx context.Context, tagID, frame string, byValue map[string]string) error {
	recorded, err := s.st.FrameTags(ctx)
	if err != nil {
		return fmt.Errorf("reading frame tags: %w", err)
	}
	path := recorded[frame].TagValue
	newID, recreated := byValue[strings.ToLower(path)]
	if !recreated {
		tracked, err := s.st.Snapshot(ctx)
		if err != nil {
			return fmt.Errorf("reading state: %w", err)
		}
		for _, rec := range tracked {
			if len(rec.Messages[frame]) > 0 {
				return fmt.Errorf("frame tag %q was deleted in Immich; no photos were changed. Create it again and tag its photos, or restart to start over with an empty tag", path)
			}
		}
		if !s.remoteWritesAllowed(ctx) {
			return errBlocked
		}
		tags, err := s.im.UpsertTags(ctx, []string{path})
		if err != nil {
			return err
		}
		newID = tags[0].ID
	}
	if err := s.st.SetFrameTag(ctx, state.FrameTag{FrameID: frame, TagID: newID, TagValue: path}); err != nil {
		return err
	}
	delete(s.frameTags, tagID)
	s.frameTags[newID] = frame
	if recreated {
		return fmt.Errorf("frame tag %q was replaced in Immich; the next pass uses the new one", path)
	}
	s.log.InfoContext(ctx, "frame tag created again", "frame_id", frame, "tag", path)
	return nil
}

// managedDesired adds the managed publish selection: members of the last
// completed projection whose approval is still current, excluding urgent
// revocations. Membership observed on the tag but not approved (a manual
// insertion, or an in-progress projection) is never delivered. Any read
// failure aborts the pass so no deletion acts on an uncertain selection.
func (s *Syncer) managedDesired(ctx context.Context, ps *passState, add func(immich.Asset, []string)) error {
	sel, err := s.gate.Selection(ctx)
	if err != nil {
		return fmt.Errorf("reading managed selection: %w", err)
	}
	ps.sel = sel
	if !sel.Ready {
		return nil
	}
	if sel.TagID == "" {
		// A completed projection without a bound tag is inconsistent: never
		// let an empty managed selection look authoritative.
		return errors.New("managed selection is ready but the publish tag is unbound")
	}
	found := map[string]immich.Asset{}
	drift := 0
	for a, err := range s.im.Assets(ctx, immich.Query{TagIDs: []string{sel.TagID}, IncludeVideo: true}) {
		if err != nil {
			return fmt.Errorf("searching managed tag: %w", err)
		}
		if _, ok := sel.Approved[a.ID]; ok {
			found[a.ID] = a
		} else if _, denied := sel.Denied[a.ID]; !denied {
			drift++
		}
	}
	if drift > 0 {
		s.log.InfoContext(ctx, "managed tag has members without current approval; not delivered", "count", drift)
	}
	for id, digest := range sel.Approved {
		a, ok := found[id]
		if !ok {
			// Tag removed during an in-progress projection: the completed
			// snapshot still governs routine delivery.
			var err error
			a, err = s.im.AssetInfo(ctx, id)
			if errors.Is(err, immich.ErrNotFound) {
				continue
			}
			if err != nil {
				return fmt.Errorf("reading managed asset %s: %w", id, err)
			}
		}
		if a.Type != "IMAGE" || a.IsTrashed || a.IsOffline || a.Visibility != "timeline" {
			continue
		}
		ps.managed[id] = digest
		add(a, s.frames)
	}
	return nil
}

// tagAssetCount counts assets carrying a tag (for diagnostics only).
func (s *Syncer) tagAssetCount(ctx context.Context, tagID string) (int, error) {
	n := 0
	for _, err := range s.im.Assets(ctx, immich.Query{TagIDs: []string{tagID}, IncludeVideo: true}) {
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func (s *Syncer) upload(ctx context.Context, a immich.Asset, frames []string, existing state.Sent, ps *passState) (err error) {
	ctx, span := tracer.Start(ctx, "sync.UploadAsset", trace.WithAttributes(
		attribute.String("asset_id", a.ID), attribute.String("file", a.OriginalFileName),
		attribute.StringSlice("frame_ids", frames)))
	defer func() { fail(span, err); span.End() }()

	var data []byte
	var ext, rendition, digest string
	if approved, ok := ps.managed[a.ID]; ok {
		data, digest, rendition, err = s.fetchManaged(ctx, a, ps.sel)
		switch {
		case err != nil:
			s.record(ctx, "fetch_failed", rendition, 0)
			return err
		case digest != approved:
			// Changed or fallback rendition: never upload unchecked bytes.
			ps.blocked++
			s.record(ctx, "blocked", rendition, 0)
			s.log.WarnContext(ctx, "managed rendition differs from approved bytes; withheld and queued for reanalysis", "asset", a.ID)
			s.gate.RequestReanalysis(ctx, a.ID, "digest_mismatch")
			return errBlocked
		}
		ext = "jpg"
	} else {
		data, ext, rendition, err = s.fetch(ctx, a)
		if err != nil {
			result := "fetch_failed"
			if errors.Is(err, immich.ErrTooLarge) {
				result = "too_large"
			}
			s.record(ctx, result, rendition, 0)
			return err
		}
	}
	span.SetAttributes(attribute.String("rendition", rendition), attribute.String("format", ext), attribute.Int("bytes", len(data)))

	caption := ""
	if s.cfg.UseCaption {
		caption = a.Description()
	}

	if s.cfg.DryRun {
		s.log.InfoContext(ctx, "dry-run: would upload", "asset", a.ID, "file", a.OriginalFileName, "rendition", rendition, "format", ext, "bytes", len(data), "caption", caption)
		s.record(ctx, "dry_run", rendition, len(data))
		return nil
	}
	if s.gate != nil {
		err := s.journaledUpload(ctx, a, frames, existing, ext, data, caption, digest, rendition)
		if errors.Is(err, errBlocked) {
			ps.blocked++
		}
		return err
	}
	if !s.remoteWritesAllowed(ctx) {
		return errBlocked
	}
	results, err := s.sky.Upload(ctx, frames, ext, data, caption)
	if len(results) > 0 {
		// Persist whatever landed (merged with frames already present) so
		// partial multi-frame uploads are not repeated.
		rec := state.Sent{Messages: map[string][]int{}, Checksum: a.Checksum, SentAt: time.Now()}
		for f, ids := range existing.Messages {
			rec.Messages[f] = ids
		}
		for _, r := range results {
			rec.Messages[r.FrameID] = r.MessageIDs
		}
		if serr := s.st.MarkSent(context.WithoutCancel(ctx), a.ID, rec); serr != nil {
			return fmt.Errorf("recording upload of %s (message ids %v): %w", a.ID, rec.Messages, errors.Join(serr, err))
		}
	}
	if err != nil {
		s.record(ctx, "upload_failed", rendition, len(data))
		return err
	}
	s.record(ctx, "success", rendition, len(data))
	s.log.InfoContext(ctx, "uploaded", "asset", a.ID, "file", a.OriginalFileName, "rendition", rendition, "format", ext, "bytes", len(data), "frames", len(results))
	return nil
}

// fetch downloads the configured rendition, falling back to Immich's preview
// when the original/fullsize is unavailable or not a format Skylight accepts.
// It returns immich.ErrTooLarge only if size alone ruled the asset out: a
// failed download of another rendition may succeed later and takes precedence.
func (s *Syncer) fetch(ctx context.Context, a immich.Asset) (data []byte, ext, rendition string, err error) {
	var chain []immich.Rendition
	switch s.cfg.ImageSource {
	case config.SourceOriginal:
		chain = []immich.Rendition{immich.RenditionOriginal, immich.RenditionFullsize, immich.RenditionPreview}
	case config.SourceFullsize:
		chain = []immich.Rendition{immich.RenditionFullsize, immich.RenditionPreview}
	default:
		chain = []immich.Rendition{immich.RenditionPreview}
	}
	if a.Type == "VIDEO" {
		// Prefer Immich's transcode (smaller, H.264 MP4); the original is the
		// only alternative and frequently exceeds Skylight's size limit.
		chain = []immich.Rendition{immich.RenditionPlayback, immich.RenditionOriginal}
	}

	var lastErr, failed error
	for _, r := range chain {
		rendition = string(r)
		if r == immich.RenditionOriginal && skylight.SupportedExt(a.OriginalMimeType) == "" {
			lastErr = fmt.Errorf("original type %s not supported by skylight", a.OriginalMimeType)
			continue
		}
		blob, err := s.im.Download(ctx, a.ID, r, s.cfg.MaxUploadBytes)
		if err != nil {
			if errors.Is(err, immich.ErrTooLarge) {
				lastErr = fmt.Errorf("%w (MAX_UPLOAD_BYTES=%d)", err, s.cfg.MaxUploadBytes)
			} else {
				lastErr = fmt.Errorf("download %s: %w", r, err)
				failed = lastErr
			}
			continue
		}
		if ext = skylight.SupportedExt(blob.ContentType); ext == "" {
			lastErr = fmt.Errorf("rendition %s has unsupported type %q", r, blob.ContentType)
			continue
		}
		data = blob.Data
		return data, ext, rendition, nil
	}
	if failed != nil {
		lastErr = failed
	}
	return nil, "", rendition, lastErr
}

// removeUnselected deletes photos from frames they are no longer desired on
// (un-favorited / untagged / deleted in Immich, or moved to a different frame).
func (s *Syncer) removeUnselected(ctx context.Context, desired map[string]map[string]bool, tracked map[string]state.Sent, ps *passState) int {
	ctx, span := tracer.Start(ctx, "sync.RemoveUnselected")
	defer span.End()

	byFrame := map[string][]int{}  // frame -> message ids to delete
	stale := map[string][]string{} // asset -> frames to drop from state
	for id, rec := range tracked {
		for f, ids := range rec.Messages {
			if desired[id][f] || !s.mayRemove(id, f, desired, tracked, ps) {
				continue
			}
			byFrame[f] = append(byFrame[f], ids...)
			stale[id] = append(stale[id], f)
		}
	}
	span.SetAttributes(attribute.Int("stale_assets", len(stale)))
	if len(stale) == 0 {
		return 0
	}
	if s.cfg.DryRun {
		s.log.InfoContext(ctx, "dry-run: would remove", "assets", len(stale))
		return 0
	}
	failedFrames := map[string]bool{}
	for f, ids := range byFrame {
		if !s.remoteWritesAllowed(ctx) {
			failedFrames[f] = true
			continue
		}
		if err := s.sky.Delete(ctx, f, ids); err != nil {
			s.log.WarnContext(ctx, "removing photos from frame failed", "frame", f, "count", len(ids), "err", err)
			if s.rec != nil {
				s.rec.Removed(ctx, "failure", len(ids))
			}
			fail(span, err)
			failedFrames[f] = true
		}
	}
	removed := 0
	for id, frames := range stale {
		rec := tracked[id]
		for _, f := range frames {
			if !failedFrames[f] {
				delete(rec.Messages, f)
			}
		}
		var err error
		if len(rec.Messages) == 0 {
			err = s.st.Forget(context.WithoutCancel(ctx), id)
		} else {
			err = s.st.MarkSent(context.WithoutCancel(ctx), id, rec)
		}
		if err != nil {
			s.log.ErrorContext(ctx, "updating state after removal failed", "asset", id, "err", err)
			continue
		}
		removed++
	}
	if s.rec != nil && removed > 0 {
		s.rec.Removed(ctx, "success", removed)
	}
	return removed
}

func (s *Syncer) record(ctx context.Context, result, rendition string, n int) {
	if s.rec != nil {
		s.rec.Upload(ctx, result, rendition, n)
	}
}

func selectFrames(all []skylight.Frame, ids, names []string) ([]string, error) {
	if len(all) == 0 {
		return nil, errors.New("skylight account has no frames")
	}
	if len(ids) == 0 && len(names) == 0 {
		if len(all) == 1 {
			return []string{all[0].ID}, nil
		}
		var opts []string
		for _, f := range all {
			opts = append(opts, fmt.Sprintf("%s (%s)", f.Name, f.ID))
		}
		return nil, fmt.Errorf("multiple frames found, set SKYLIGHT_FRAME_IDS or SKYLIGHT_FRAME_NAMES: %s", strings.Join(opts, ", "))
	}
	var out []string
	for _, want := range ids {
		found := false
		for _, f := range all {
			if f.ID == want {
				out, found = append(out, f.ID), true
			}
		}
		if !found {
			return nil, fmt.Errorf("skylight frame id %q not found", want)
		}
	}
	for _, want := range names {
		found := false
		for _, f := range all {
			if strings.EqualFold(f.Name, want) && !contains(out, f.ID) {
				out, found = append(out, f.ID), true
			}
		}
		if !found {
			return nil, fmt.Errorf("skylight frame named %q not found", want)
		}
	}
	return out, nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func fail(span trace.Span, err error) error {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

// tokenStore adapts state.State to skylight.TokenStore.
type tokenStore struct{ st *state.State }

func (t *tokenStore) Tokens() (string, string, time.Time) {
	tk, err := t.st.GetTokens(context.Background())
	if err != nil {
		return "", "", time.Time{}
	}
	return tk.AccessToken, tk.RefreshToken, tk.Expiry
}

func (t *tokenStore) SaveTokens(access, refresh string, expiry time.Time) error {
	return t.st.SetTokens(context.Background(), state.Tokens{AccessToken: access, RefreshToken: refresh, Expiry: expiry})
}
