package recommend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/state"
)

var jsonMarshal = json.Marshal

// readinessDelays is the retry schedule for new arrivals whose people or
// previews are not ready yet. After it, the asset is provisionally
// ineligible_people and a later full sweep re-checks it.
var readinessDelays = []time.Duration{2 * time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}

// incrementalOverlap re-reads a window before the watermark.
const incrementalOverlap = time.Hour

// maxVerifyPerScan bounds unseen-asset verification reads per full scan.
const maxVerifyPerScan = 2000

// metadataGate evaluates metadata scope and people. No face recognition or
// identity inference happens here: only Immich's recognized people.
func (s *Service) metadataGate(a immich.Asset) state.AssetMetadata {
	m := state.AssetMetadata{
		ID: a.ID, Visibility: visibility(a), MimeType: a.OriginalMimeType, ImmichUpdatedAt: a.UpdatedAt,
		ImageRevision: a.Checksum,
	}
	if a.Thumbhash != nil {
		m.ImageRevision += "|" + *a.Thumbhash
	}
	switch {
	case a.ExifInfo.DateTimeOriginal != nil:
		m.CapturedAt = a.ExifInfo.DateTimeOriginal.UTC()
	case !a.FileCreatedAt.IsZero():
		m.CapturedAt = a.FileCreatedAt.UTC()
	}
	switch {
	case !a.LocalDateTime.IsZero():
		m.CaptureDay = a.LocalDateTime.Format("2006-01-02") // local wall date
	case !m.CapturedAt.IsZero():
		m.CaptureDay = m.CapturedAt.Format("2006-01-02") // UTC fallback
	}
	if a.ExifInfo.ExifImageWidth != nil && a.ExifInfo.ExifImageHeight != nil {
		m.Width, m.Height = int(*a.ExifInfo.ExifImageWidth), int(*a.ExifInfo.ExifImageHeight)
	}
	if a.Stack != nil {
		m.StackID = a.Stack.ID
	}
	var people []string
	for _, p := range a.People {
		people = append(people, strings.ToLower(p.ID))
	}
	sort.Strings(people)
	people = slices.Compact(people)
	m.People = people
	for _, id := range s.rc.PersonIDs {
		if slices.Contains(people, id) {
			m.MatchedPeople = append(m.MatchedPeople, id)
		}
	}
	unavailable := func(code string) {
		m.MetadataStatus, m.MetadataReasons = state.StatusUnavailable, []string{code}
	}
	switch {
	case a.Type != "IMAGE":
		unavailable("not_image")
	case a.IsTrashed:
		unavailable("trashed")
	case a.IsOffline:
		unavailable("offline")
	case m.Visibility != "timeline":
		unavailable(m.Visibility)
	case a.Stack != nil && a.Stack.PrimaryAssetID != "" && a.Stack.PrimaryAssetID != a.ID:
		unavailable("stack_member")
	case m.Width > 0 && m.Height > 0 && min(m.Width, m.Height) < s.rc.MinEdge:
		unavailable("too_small")
	case a.People == nil:
		m.MetadataStatus, m.MetadataReasons = state.StatusPendingMetadata, []string{"people_unknown"}
	case s.rc.PersonMatch == config.MatchAll && len(m.MatchedPeople) != len(s.rc.PersonIDs),
		s.rc.PersonMatch == config.MatchAny && len(m.MatchedPeople) == 0:
		m.MetadataStatus, m.MetadataReasons = state.StatusIneligiblePeople, []string{"people_not_matched"}
	}
	// The metadata revision covers material fields only: tag changes (our
	// own projections included) never look like a material change.
	m.MetadataRevision = hashJSON([]any{a.Type, a.IsTrashed, a.IsOffline, m.Visibility, m.StackID, a.Stack != nil && a.Stack.PrimaryAssetID == a.ID,
		m.People, m.Width, m.Height, m.CaptureDay})
	return m
}

func visibility(a immich.Asset) string {
	switch {
	case a.Visibility != "":
		return a.Visibility
	case a.IsArchived:
		return "archive"
	}
	return "timeline"
}

// record upserts discovery metadata and schedules analysis for new or
// changed pixels. It returns the upsert result.
func (s *Service) record(ctx context.Context, m state.AssetMetadata, gen int64) (state.UpsertResult, error) {
	now := s.now()
	r, err := s.st.UpsertAssetMetadata(ctx, m, gen, now)
	if err != nil {
		return r, err
	}
	if r.Qualified && r.Status == state.StatusPendingAnalysis {
		if err := s.st.EnqueueWork(ctx, m.ID, state.WorkAnalyze, now, now); err != nil {
			return r, err
		}
	}
	return r, nil
}

// scanCursor is a resumable scan checkpoint.
type scanCursor struct {
	Person    int    `json:"person"`
	Stacked   bool   `json:"stacked"`
	Page      string `json:"page"`
	Seen      int    `json:"seen"`
	Qualified int    `json:"qualified"`
	Verified  int    `json:"verified"`
}

// ScanResult summarizes a scan.
type ScanResult struct {
	Generation   int64  `json:"generation"`
	Kind         string `json:"kind"`
	Status       string `json:"status"`
	Seen         int    `json:"seen"`
	Qualified    int    `json:"qualified"`
	Verified     int    `json:"verified_absent"`
	Disqualified int    `json:"disqualified"`
	Error        string `json:"error,omitempty"`
}

// scan runs a full or incremental discovery pass. Every committed page is
// checkpointed; a failed or partial scan never implies that unseen assets
// were deleted. progress, if non-nil, receives checkpoints (and may return
// an error to stop, e.g. on cancellation).
func (s *Service) scan(ctx context.Context, kind, opID string, progress func(scanCursor) error) (ScanResult, error) {
	if !s.scanMu.TryLock() {
		return ScanResult{}, state.ErrBusy
	}
	defer s.scanMu.Unlock()
	now := s.now()
	sc := state.Scan{Kind: kind, PolicyHash: s.policy.Hash(), OperationID: opID, UpperBound: now}
	if kind == "incremental" {
		wm, err := s.st.Meta(ctx, "recommend_watermark")
		if err != nil {
			return ScanResult{}, err
		}
		lo, _ := time.Parse(time.RFC3339Nano, wm)
		if lo.IsZero() {
			return ScanResult{}, errors.New("incremental scan requires a completed full scan first")
		}
		sc.LowerBound = lo.Add(-incrementalOverlap)
	}
	sc, err := s.st.StartScan(ctx, sc, now)
	if err != nil {
		return ScanResult{}, err
	}
	res := ScanResult{Generation: sc.Generation, Kind: kind}
	fail := func(err error) (ScanResult, error) {
		res.Status, res.Error = "failed", err.Error()
		if errors.Is(err, context.Canceled) {
			res.Status = "canceled"
		}
		_ = s.st.FinishScan(context.WithoutCancel(ctx), sc.Generation, res.Status, res.Error, s.now())
		if s.metrics != nil {
			s.metrics.RecommendScan(kind, res.Status)
		}
		return res, err
	}
	people := slices.Clone(s.rc.PersonIDs)
	if s.rc.PersonMatch == config.MatchAll {
		people = people[:1] // query one person, verify the full set locally
	}
	// Search results never say whether an asset is stacked, and only the
	// primary of a stack qualifies. Each person is therefore searched twice:
	// first for unstacked assets, recorded as returned, then for all assets,
	// where whatever the first search did not return needs a detail read.
	recorded := map[string]bool{}
	var cur scanCursor
	for cur.Person < len(people) {
		q := immich.Query{PersonIDs: []string{people[cur.Person]}, Type: "IMAGE", Visibility: "timeline", WithPeople: true, Size: 500, Unstacked: !cur.Stacked}
		if kind == "incremental" {
			q.UpdatedAfter, q.UpdatedBefore = sc.LowerBound, sc.UpperBound
		}
		page, err := s.im.SearchPage(ctx, q, cur.Page)
		if err != nil {
			return fail(fmt.Errorf("searching person %d: %w", cur.Person, err))
		}
		for _, a := range page.Items {
			if recorded[a.ID] {
				continue
			}
			if cur.Stacked || a.People == nil {
				full, err := s.im.AssetInfo(ctx, a.ID)
				switch {
				case errors.Is(err, immich.ErrNotFound):
					continue // deleted since the search
				case ctx.Err() != nil:
					return fail(ctx.Err())
				case err != nil:
					// One unreadable asset must not fail the scan: the ingest
					// queue retries it with backoff.
					s.log.Warn("reading asset detail; queued for retry", "asset", a.ID, "err", err)
					now := s.now()
					if err := s.st.EnqueueWork(ctx, a.ID, state.WorkIngest, now.Add(time.Minute), now); err != nil {
						return fail(err)
					}
					continue
				}
				a = full
			}
			recorded[a.ID] = true
			r, err := s.record(ctx, s.metadataGate(a), sc.Generation)
			if err != nil {
				return fail(err)
			}
			res.Seen++
			if r.Qualified {
				res.Qualified++
			}
		}
		cur.Page = page.Next
		if cur.Page == "" {
			if cur.Stacked {
				cur.Person++
			}
			cur.Stacked = !cur.Stacked
		}
		cur.Seen, cur.Qualified = res.Seen, res.Qualified
		cb, _ := json.Marshal(cur)
		if err := s.st.CheckpointScan(ctx, sc.Generation, string(cb), res.Seen, res.Qualified); err != nil {
			return fail(err)
		}
		if progress != nil {
			if err := progress(cur); err != nil {
				return fail(err)
			}
		}
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
	}
	if kind == "full" {
		// Only after a complete pass: verify previously qualified assets the
		// sweep did not return, with authoritative detail reads.
		unseen, err := s.st.UnseenQualified(ctx, sc.Generation)
		if err != nil {
			return fail(err)
		}
		sort.Strings(unseen)
		for _, id := range unseen[:min(len(unseen), maxVerifyPerScan)] {
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			q, err := s.refreshAsset(ctx, id, sc.Generation)
			if err != nil {
				s.log.Warn("verifying unseen asset", "asset", id, "err", err)
				continue
			}
			res.Verified++
			if !q {
				res.Disqualified++
			}
		}
	}
	res.Status = "complete"
	if err := s.st.FinishScan(ctx, sc.Generation, "complete", "", s.now()); err != nil {
		return res, err
	}
	if err := s.st.SetMeta(ctx, "recommend_watermark", sc.UpperBound.UTC().Format(time.RFC3339Nano)); err != nil {
		return res, err
	}
	if kind == "full" {
		_ = s.st.SetMeta(ctx, "recommend_force_full_scan", "")
	}
	if s.metrics != nil {
		s.metrics.RecommendScan(kind, "complete")
	}
	s.log.Info("scan complete", "kind", kind, "generation", sc.Generation, "seen", res.Seen, "qualified", res.Qualified, "verified", res.Verified)
	s.nudge()
	return res, nil
}

// refreshAsset re-reads one asset authoritatively and records it. It
// returns whether the asset is metadata-qualified. A missing asset is marked
// unavailable; other errors leave the record untouched. That includes 403,
// which means the API key lacks asset.read and says nothing about the asset.
func (s *Service) refreshAsset(ctx context.Context, id string, gen int64) (bool, error) {
	a, err := s.im.AssetInfo(ctx, id)
	if errors.Is(err, immich.ErrNotFound) {
		return false, s.st.MarkAssetUnavailable(ctx, id, "not_found", s.now())
	}
	if err != nil {
		return false, err
	}
	r, err := s.record(ctx, s.metadataGate(a), gen)
	return r.Qualified, err
}

func (s *Service) currentGeneration(ctx context.Context) int64 {
	sc, ok, err := s.st.LatestScan(ctx, "full", "")
	if err != nil || !ok {
		return 0
	}
	return sc.Generation
}

// autoScan runs the bootstrap/daily full sweep and incremental discovery.
func (s *Service) autoScan(ctx context.Context) {
	full, haveFull, err := s.st.LatestScan(ctx, "full", "complete")
	if err != nil {
		s.log.Warn("reading scans", "err", err)
		return
	}
	force, _ := s.st.Meta(ctx, "recommend_force_full_scan")
	kind := "incremental"
	if !haveFull || force != "" || s.now().Sub(full.FinishedAt) >= s.rc.FullScanInterval {
		kind = "full"
	}
	if _, err := s.scan(ctx, kind, "", nil); err != nil && !errors.Is(err, state.ErrBusy) && !errors.Is(err, context.Canceled) {
		s.setDegraded("discovery", kind+" scan failed: "+err.Error())
		return
	}
	s.setDegraded("discovery", "")
}

// Bootstrapped reports whether the initial sweep is complete and analysis
// has no qualified asset pending or deferred.
func (s *Service) Bootstrapped(ctx context.Context) (bool, error) {
	if done, _ := s.st.Meta(ctx, "recommend_bootstrap_complete"); done != "" {
		return true, nil
	}
	_, haveFull, err := s.st.LatestScan(ctx, "full", "complete")
	if err != nil || !haveFull {
		return false, err
	}
	counts, _, err := s.st.AssetCounts(ctx)
	if err != nil {
		return false, err
	}
	if counts[state.StatusPendingAnalysis] > 0 || counts[state.StatusPendingMetadata] > 0 || !s.rc.Inference.Enabled() {
		return false, nil
	}
	return true, s.st.SetMeta(ctx, "recommend_bootstrap_complete", s.now().UTC().Format(time.RFC3339))
}

// EnqueueArrival durably records a new-photo event (webhook). Duplicate and
// out-of-order events coalesce by asset; an event during an active lease
// records a newer dirty generation. The payload is never trusted beyond the
// asset ID: the asset is read afresh from Immich.
func (s *Service) EnqueueArrival(ctx context.Context, assetID string) error {
	if !s.webhooks.allow() {
		return ErrOverloaded
	}
	n, err := s.st.PendingWorkCount(ctx, state.WorkIngest)
	if err != nil {
		return err
	}
	if n >= s.rc.WebhookQueueLimit {
		return ErrOverloaded
	}
	now := s.now()
	return s.st.EnqueueWork(ctx, strings.ToLower(assetID), state.WorkIngest, now.Add(s.rc.ArrivalDebounce), now)
}

// ErrOverloaded reports webhook/queue overload (HTTP 429).
var ErrOverloaded = errors.New("recommend: overloaded")

// ingestLoop processes arrivals: debounced, with readiness retries for
// missing people/previews, and without inference for tag-only changes
// (unchanged material/image revisions enqueue nothing).
func (s *Service) ingestLoop(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if s.isDegraded("immich") || s.isDegraded("people") {
			continue
		}
		items, err := s.st.ClaimWork(ctx, state.WorkIngest, s.owner, 20, 5*time.Minute, s.now())
		if err != nil {
			s.log.Warn("claiming ingest work", "err", err)
			continue
		}
		for _, w := range items {
			s.ingestOne(ctx, w)
		}
	}
}

func (s *Service) ingestOne(ctx context.Context, w state.Work) {
	now := s.now()
	a, err := s.im.AssetInfo(ctx, w.AssetID)
	switch {
	case errors.Is(err, immich.ErrNotFound):
		if _, gerr := s.st.GetAsset(ctx, w.AssetID); gerr == nil {
			_ = s.st.MarkAssetUnavailable(ctx, w.AssetID, "not_found", now)
		}
		_ = s.st.CompleteWork(ctx, w, now)
		return
	case err != nil:
		_ = s.st.RetryWork(ctx, w, "pending", "immich_error", now.Add(backoff(w.Attempts)), now)
		return
	}
	m := s.metadataGate(a)
	if m.MetadataStatus == state.StatusPendingMetadata || m.MetadataStatus == state.StatusIneligiblePeople {
		// Face recognition may lag the upload: retry on the readiness
		// schedule before recording a provisional people decision.
		if w.Attempts <= len(readinessDelays) {
			if prev, gerr := s.st.GetAsset(ctx, w.AssetID); gerr == nil && prev.Qualified {
				// Known qualified asset now reports fewer people: record it
				// (authoritative) rather than wait.
				_, _ = s.record(ctx, m, s.currentGeneration(ctx))
				_ = s.st.CompleteWork(ctx, w, now)
				return
			}
			_ = s.st.RetryWork(ctx, w, "pending", "awaiting_people", now.Add(readinessDelays[w.Attempts-1]), now)
			return
		}
		if m.MetadataStatus == state.StatusPendingMetadata {
			m.MetadataStatus, m.MetadataReasons = state.StatusIneligiblePeople, []string{"people_not_ready"}
		}
	}
	if _, err := s.record(ctx, m, s.currentGeneration(ctx)); err != nil {
		_ = s.st.RetryWork(ctx, w, "pending", "state_error", now.Add(time.Minute), now)
		return
	}
	_ = s.st.CompleteWork(ctx, w, now)
	s.nudge()
}

// revalidateSelection re-reads every committed/observed publish member so
// deletions, visibility and face reassignment revoke promptly.
func (s *Service) revalidateSelection(ctx context.Context) {
	sel, err := s.st.Selection(ctx)
	if err != nil {
		return
	}
	observed, err := s.st.ObservedMembers(ctx, state.RolePublish)
	if err != nil {
		return
	}
	ids := map[string]bool{}
	for id := range sel {
		ids[id] = true
	}
	for id := range observed {
		ids[id] = true
	}
	gen := s.currentGeneration(ctx)
	failed, lastErr := 0, error(nil)
	for id := range ids {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.refreshAsset(ctx, id, gen); err != nil {
			failed, lastErr = failed+1, err
		}
	}
	if failed > 0 {
		s.log.Warn("could not revalidate selected assets; retrying next pass", "failed", failed, "of", len(ids), "err", lastErr)
	}
}

func backoff(attempt int) time.Duration {
	d := time.Minute << min(max(attempt-1, 0), 8)
	return min(d, 6*time.Hour)
}
