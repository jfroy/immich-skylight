package recommend

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/state"
)

func (s *Service) rolePath(role string) string {
	if role == state.RoleCandidate {
		return s.rc.CandidateTag
	}
	return s.rc.PublishTag
}

// bindTags resolves both managed tags by exact full path and persists their
// IDs. A bound tag that was renamed or deleted pauses its projection rather
// than silently creating a second tag while sync still watches the first.
// A nonempty existing tag requires an approved adoption.
func (s *Service) bindTags(ctx context.Context) {
	now := s.now()
	bindings, err := s.st.TagBindings(ctx)
	if err != nil {
		s.setDegraded("tags", err.Error())
		return
	}
	tags, err := s.im.Tags(ctx)
	if err != nil {
		if errors.Is(err, immich.ErrForbidden) {
			s.setDegraded("tags", "API key lacks tag.read")
		} else {
			s.setDegraded("tags", "listing tags: "+err.Error())
		}
		return
	}
	byID := map[string]immich.Tag{}
	for _, t := range tags {
		byID[t.ID] = t
	}
	frameTags, _ := s.st.FrameTags(ctx)
	var problems []string
	for _, role := range []string{state.RoleCandidate, state.RolePublish} {
		path := s.rolePath(role)
		b, bound := bindings[role]
		if bound && b.Path != path && !strings.EqualFold(b.Path, path) {
			// Configuration moved to a new path: rebinding needs an explicit
			// adoption of the new tag; keep the old binding frozen.
			_ = s.st.SetTagState(ctx, role, state.TagRenamed, fmt.Sprintf("configured path %q differs from bound %q; approve a tag adoption to rebind", path, b.Path), now)
			problems = append(problems, role+": rebinding required")
			continue
		}
		if bound {
			cur, alive := byID[b.TagID]
			st, detail := state.TagOK, ""
			switch {
			case !alive:
				st, detail = state.TagMissing, "bound tag was deleted in Immich; projection paused"
			case !strings.EqualFold(cur.Value, b.Path):
				st, detail = state.TagRenamed, fmt.Sprintf("bound tag was renamed to %q; projection paused", cur.Value)
			case hasChildren(tags, b.TagID):
				st, detail = state.TagCollision, "managed tag has child tags (searches would include their assets)"
			case b.State == state.TagPendingAdoption:
				st, detail = state.TagPendingAdoption, "existing nonempty tag: approve adoption via POST /api/v1/tag-adoptions"
			case b.State == state.TagPermissionDenied && now.Sub(b.CheckedAt) < time.Hour:
				st, detail = b.State, b.Detail
			}
			if collides(b.TagID, frameTags) {
				st, detail = state.TagCollision, "tag is also a per-frame tag"
			}
			if st != b.State || detail != b.Detail {
				_ = s.st.SetTagState(ctx, role, st, detail, now)
			}
			if st != state.TagOK {
				problems = append(problems, role+": "+detail)
			}
			continue
		}
		var matches []immich.Tag
		for _, t := range tags {
			if strings.EqualFold(t.Value, path) {
				matches = append(matches, t)
			}
		}
		switch {
		case len(matches) > 1:
			problems = append(problems, role+": ambiguous tag path "+path)
			continue
		case len(matches) == 1:
			t := matches[0]
			if collides(t.ID, frameTags) || otherRoleHas(bindings, role, t.ID) {
				problems = append(problems, role+": tag collides with another managed/frame tag")
				continue
			}
			members, err := s.im.TagMembers(ctx, t.ID)
			if err != nil {
				problems = append(problems, role+": reading existing tag: "+err.Error())
				continue
			}
			nb := state.TagBinding{Role: role, TagID: t.ID, Path: t.Value, Mode: string(s.rc.TagMode), Adoption: "adopted", State: state.TagOK, BoundAt: now, CheckedAt: now}
			if len(members) > 0 {
				nb.Adoption, nb.State, nb.Detail = "pending_adoption", state.TagPendingAdoption, fmt.Sprintf("existing tag has %d assets: approve adoption via POST /api/v1/tag-adoptions", len(members))
				problems = append(problems, role+": pending adoption")
			}
			if err := s.st.SetTagBinding(ctx, nb); err != nil {
				problems = append(problems, err.Error())
				continue
			}
			if err := s.st.ReplaceObservedMembership(ctx, role, members, now); err != nil {
				problems = append(problems, err.Error())
			}
			bindings[role] = nb
		default:
			if s.rc.TagMode != "create" {
				problems = append(problems, fmt.Sprintf("%s: tag %q does not exist (RECOMMEND_TAG_MODE=require-existing)", role, path))
				continue
			}
			if s.cfg.DryRun {
				problems = append(problems, fmt.Sprintf("%s: dry-run: would create tag %q", role, path))
				continue
			}
			if !s.writesAllowed(ctx, false) {
				problems = append(problems, role+": tag creation paused")
				continue
			}
			created, err := s.im.UpsertTags(ctx, []string{path})
			if err != nil || len(created) != 1 {
				if errors.Is(err, immich.ErrForbidden) {
					problems = append(problems, role+": API key lacks tag.create")
				} else {
					problems = append(problems, fmt.Sprintf("%s: creating tag: %v", role, err))
				}
				continue
			}
			nb := state.TagBinding{Role: role, TagID: created[0].ID, Path: created[0].Value, Mode: string(s.rc.TagMode), Adoption: "created", State: state.TagOK, BoundAt: now, CheckedAt: now}
			if err := s.st.SetTagBinding(ctx, nb); err != nil {
				problems = append(problems, err.Error())
				continue
			}
			bindings[role] = nb
			s.log.Info("managed tag created", "role", role, "path", nb.Path, "tag_id", nb.TagID)
		}
	}
	s.setDegraded("tags", strings.Join(problems, "; "))
}

func hasChildren(tags []immich.Tag, id string) bool {
	return slices.ContainsFunc(tags, func(t immich.Tag) bool { return t.ParentID == id })
}

func collides(id string, frameTags map[string]state.FrameTag) bool {
	for _, ft := range frameTags {
		if ft.TagID == id {
			return true
		}
	}
	return false
}

func otherRoleHas(b map[string]state.TagBinding, role, id string) bool {
	for r, x := range b {
		if r != role && x.TagID == id {
			return true
		}
	}
	return false
}

func (s *Service) binding(ctx context.Context, role string) (state.TagBinding, bool) {
	b, err := s.st.TagBindings(ctx)
	if err != nil {
		return state.TagBinding{}, false
	}
	x, ok := b[role]
	return x, ok && x.Usable()
}

// writesAllowed reports whether routine tag writes may proceed.
func (s *Service) writesAllowed(ctx context.Context, urgent bool) bool {
	if s.cfg.DryRun {
		return false
	}
	p, err := s.st.Pauses(ctx)
	if err != nil {
		return false
	}
	if p.Scopes["all_writes"] {
		return false
	}
	return urgent || !p.Scopes["projection"]
}

// ReflectResult summarizes one candidate reflection pass.
type ReflectResult struct {
	Desired    int  `json:"desired"`
	Observed   int  `json:"observed"`
	Added      int  `json:"added"`
	Removed    int  `json:"removed"`
	Unexpected int  `json:"unexpected"`
	Failed     int  `json:"failed"`
	DryRun     bool `json:"dry_run,omitempty"`
}

// errCandidateUnbound means that the candidate tag has no usable binding.
var errCandidateUnbound = errors.New("candidate tag is not bound")

// reflectCandidates converges the candidate tag onto metadata-qualified
// assets (pending, held and rejected included). Removals are limited to
// assets whose disqualification was established by an authoritative read;
// unknown members (e.g. manual additions, or state restored from a backup)
// are verified, never cleared blindly.
func (s *Service) reflectCandidates(ctx context.Context) (ReflectResult, error) {
	var res ReflectResult
	b, ok := s.binding(ctx, state.RoleCandidate)
	if !ok {
		return res, errCandidateUnbound
	}
	now := s.now()
	observed, err := s.im.TagMembers(ctx, b.TagID)
	if err != nil {
		return res, err
	}
	if err := s.st.ReplaceObservedMembership(ctx, state.RoleCandidate, observed, now); err != nil {
		return res, err
	}
	desired, err := s.st.QualifiedIDs(ctx)
	if err != nil {
		return res, err
	}
	known, err := s.st.KnownIDs(ctx)
	if err != nil {
		return res, err
	}
	res.Desired, res.Observed = len(desired), len(observed)
	var adds, removes []string
	for id := range desired {
		if !observed[id] {
			adds = append(adds, id)
		}
	}
	for id := range observed {
		switch {
		case desired[id]:
		case known[id]:
			removes = append(removes, id)
		default:
			res.Unexpected++
			_ = s.st.EnqueueWork(ctx, id, state.WorkIngest, now, now)
		}
	}
	if s.metrics != nil {
		s.metrics.RecommendTagDrift(state.RoleCandidate, len(adds), res.Unexpected)
	}
	if !s.writesAllowed(ctx, false) {
		res.DryRun = s.cfg.DryRun
		if len(adds)+len(removes) > 0 {
			s.log.Info("candidate reflection not written (dry-run or paused)", "would_add", len(adds), "would_remove", len(removes))
		}
		return res, nil
	}
	sort.Strings(adds)
	sort.Strings(removes)
	a, f1 := s.applyMembership(ctx, state.RoleCandidate, b.TagID, adds, true)
	r, f2 := s.applyMembership(ctx, state.RoleCandidate, b.TagID, removes, false)
	res.Added, res.Removed, res.Failed = len(a), len(r), f1+f2
	return res, nil
}

// applyMembership adds/removes ids in bounded batches, parses per-asset
// outcomes, records confirmed observations and returns the confirmed IDs.
// Ambiguous outcomes are left for the next readback.
func (s *Service) applyMembership(ctx context.Context, role, tagID string, ids []string, add bool) (confirmed []string, failed int) {
	now := s.now()
	for len(ids) > 0 {
		if !s.writesAllowed(ctx, false) {
			return confirmed, failed + len(ids)
		}
		n := min(len(ids), immich.MaxTagBatch)
		batch := ids[:n]
		ids = ids[n:]
		results, err := s.im.TagAssets(ctx, tagID, batch, add)
		if err != nil {
			if errors.Is(err, immich.ErrForbidden) {
				_ = s.st.SetTagState(ctx, role, state.TagPermissionDenied, "API key lacks tag.asset", now)
			}
			if errors.Is(err, immich.ErrNotFound) {
				_ = s.st.SetTagState(ctx, role, state.TagMissing, "tag not found during membership update", now)
			}
			s.log.Warn("tag membership update failed; will read back", "role", role, "add", add, "count", len(batch), "err", err)
			failed += len(batch)
			continue
		}
		for _, r := range results {
			ok := r.Success || (add && r.Error == immich.BulkDuplicate) || (!add && r.Error == immich.BulkNotFound)
			if !ok {
				failed++
				s.recheckRefused(ctx, r)
				continue
			}
			_ = s.st.SetObserved(ctx, role, r.ID, add, now)
			confirmed = append(confirmed, r.ID)
		}
	}
	return confirmed, failed
}

// recheckRefused re-reads an asset Immich refused to tag. A key without
// tag.asset gets 403 for the whole request, so a per-asset refusal means that
// this asset was deleted or is out of reach, and says nothing about the tag.
func (s *Service) recheckRefused(ctx context.Context, r immich.BulkResult) {
	if r.Error != immich.BulkNoPermission && r.Error != immich.BulkNotFound {
		return
	}
	qualified, err := s.refreshAsset(ctx, r.ID, s.currentGeneration(ctx))
	if err != nil || qualified {
		s.log.Warn("Immich refused to tag an asset", "asset", r.ID, "reason", r.Error, "err", err)
	}
}

// applyRevocations revokes selected/observed/snapshot members that lost
// approval. Revocations enter the durable deny set sync applies at once and
// need no replacement.
func (s *Service) applyRevocations(ctx context.Context) {
	sel, err := s.st.Selection(ctx)
	if err != nil {
		return
	}
	observed, _ := s.st.ObservedMembers(ctx, state.RolePublish)
	snap, _, _ := s.st.LatestSnapshot(ctx)
	revoked, _ := s.st.Revocations(ctx)
	ids := map[string]bool{}
	for id := range sel {
		ids[id] = true
	}
	maps.Copy(ids, observed)
	for id := range snap.Members {
		ids[id] = true
	}
	now := s.now()
	for id := range ids {
		if _, done := revoked[id]; done {
			continue
		}
		a, err := s.st.GetAsset(ctx, id)
		reason := ""
		switch {
		case errors.Is(err, state.ErrNotFound):
			if _, inSel := sel[id]; !inSel {
				continue // manual drift, handled by projection
			}
			reason = "unknown_asset"
		case err != nil:
			continue
		case a.Status == state.StatusEligible && (sel[id].Digest == "" || a.RenditionDigest == sel[id].Digest):
			continue
		case a.Status == state.StatusEligible:
			reason = "rendition_changed"
		case a.Status == state.StatusRejectedSafety:
			reason = "revoked_safety"
		case a.Status == state.StatusRejectedContent:
			reason = "revoked_content"
		case a.Status == state.StatusIneligiblePeople:
			reason = "revoked_people"
		case a.Status == state.StatusUnavailable:
			reason = "unavailable"
		case a.Status == state.StatusRejectedQuality:
			reason = "revoked_quality"
		default:
			reason = "approval_withdrawn" // pending reanalysis under a new safety policy, held, ...
		}
		if _, inSel := sel[id]; !inSel && !observed[id] && snap.Members[id] == "" {
			continue
		}
		if err := s.st.Revoke(ctx, id, reason, now); err != nil {
			s.log.Warn("revoking asset", "asset", id, "err", err)
			continue
		}
		s.log.Info("urgent revocation", "asset", id, "reason", reason)
		s.nudgeSync()
	}
}

// ProjectResult summarizes a publish projection pass.
type ProjectResult struct {
	Added      int    `json:"added"`
	Removed    int    `json:"removed"`
	Pending    int    `json:"pending"`
	Unknown    int    `json:"unknown"`
	Completed  bool   `json:"completed"`
	Generation int64  `json:"generation,omitempty"`
	Blocked    string `json:"blocked,omitempty"`
}

// projectPublish drains the publish-tag outbox: candidate membership before
// publish additions, publish additions before paired routine removals,
// urgent removals immediately; per-asset outcomes are persisted and unknown
// outcomes read back. Once observed membership equals the committed
// selection, a completed snapshot is recorded for sync.
func (s *Service) projectPublish(ctx context.Context) (ProjectResult, error) {
	s.projMu.Lock()
	defer s.projMu.Unlock()
	var res ProjectResult
	pb, ok := s.binding(ctx, state.RolePublish)
	if !ok {
		res.Blocked = "publish tag not bound"
		return res, nil
	}
	now := s.now()
	ops, err := s.st.PendingTagOperations(ctx, state.RolePublish, now)
	if err != nil {
		return res, err
	}
	sel, err := s.st.Selection(ctx)
	if err != nil {
		return res, err
	}
	snap, haveSnap, err := s.st.LatestSnapshot(ctx)
	if err != nil {
		return res, err
	}
	sched, err := s.st.GetSchedule(ctx, s.rc.RotationInterval, now)
	if err != nil {
		return res, err
	}
	if len(ops) == 0 && haveSnap && sameKeys(snap.Members, sel) && sched.ActivePlanID == "" {
		return res, nil // converged
	}
	if len(ops) == 0 && !haveSnap && len(sel) == 0 && sched.ActivePlanID == "" {
		return res, nil // nothing selected yet
	}
	urgentOnly := !s.writesAllowed(ctx, false)
	if !s.writesAllowed(ctx, true) {
		res.Blocked = "dry-run or all writes paused"
		return res, nil
	}
	observed, err := s.im.TagMembers(ctx, pb.TagID)
	if err != nil {
		s.setDegraded("projection", "reading publish tag: "+err.Error())
		return res, err
	}
	if err := s.st.ReplaceObservedMembership(ctx, state.RolePublish, observed, now); err != nil {
		s.setDegraded("projection", "recording publish tag members: "+err.Error())
		return res, err
	}
	candObserved, _ := s.st.ObservedMembers(ctx, state.RoleCandidate)
	cb, candOK := s.binding(ctx, state.RoleCandidate)
	revoked, _ := s.st.Revocations(ctx)

	// Resolve unknown outcomes by readback.
	var adds, removes []state.TagOperation
	for _, op := range ops {
		if op.Status == state.TagOpUnknown {
			member := observed[op.AssetID]
			if (op.Action == "add") == member {
				s.confirmPublish(ctx, op, now)
				continue
			}
		}
		if op.Action == "add" {
			adds = append(adds, op)
		} else {
			removes = append(removes, op)
		}
	}

	// Additions (routine; frozen while projection is paused).
	if !urgentOnly {
		var toAdd []state.TagOperation
		var needCandidate []string
		for _, op := range adds {
			a, err := s.st.GetAsset(ctx, op.AssetID)
			_, isRevoked := revoked[op.AssetID]
			if err != nil || a.Status != state.StatusEligible || isRevoked || (sel[op.AssetID].Digest != "" && a.RenditionDigest != sel[op.AssetID].Digest) {
				// Revalidate winners before tagging.
				_ = s.st.ResolveTagOperation(ctx, op.ID, state.TagOpSuperseded, "no longer approved", now, now)
				continue
			}
			if observed[op.AssetID] {
				s.confirmPublish(ctx, op, now)
				continue
			}
			if !candObserved[op.AssetID] {
				needCandidate = append(needCandidate, op.AssetID)
			}
			toAdd = append(toAdd, op)
		}
		if len(needCandidate) > 0 {
			if !candOK {
				res.Blocked = "candidate tag not bound; publish must be a subset of candidates"
				toAdd = nil
			} else {
				ok, _ := s.applyMembership(ctx, state.RoleCandidate, cb.TagID, needCandidate, true)
				for _, id := range ok {
					candObserved[id] = true
				}
			}
		}
		var ids []string
		byAsset := map[string]state.TagOperation{}
		for _, op := range toAdd {
			if candObserved[op.AssetID] {
				ids = append(ids, op.AssetID)
				byAsset[op.AssetID] = op
			}
		}
		res.Added += s.executeOps(ctx, pb.TagID, ids, byAsset, true, now)
	}

	// Removals: urgent always; routine only after the paired addition is
	// confirmed (or the pair is void, in which case the outgoing photo stays).
	var rmIDs []string
	rmOps := map[string]state.TagOperation{}
	for _, op := range removes {
		if !observed[op.AssetID] {
			s.confirmPublish(ctx, op, now)
			continue
		}
		if !op.Urgent {
			if urgentOnly {
				continue
			}
			if op.PairAssetID != "" {
				st, _ := s.st.TagOpStatus(ctx, state.RolePublish, op.PlanID, op.PairAssetID, "add")
				switch st {
				case state.TagOpDone:
				case state.TagOpSuperseded, state.TagOpFailed:
					// Replacement impossible: keep the safe outgoing photo.
					_ = s.st.ResolveTagOperation(ctx, op.ID, state.TagOpSuperseded, "paired replacement failed; kept", now, now)
					if a, err := s.st.GetAsset(ctx, op.AssetID); err == nil && a.Status == state.StatusEligible {
						_ = s.restoreSelection(ctx, op, a)
					}
					continue
				default:
					continue // wait for the replacement
				}
			}
		}
		rmIDs = append(rmIDs, op.AssetID)
		rmOps[op.AssetID] = op
	}
	res.Removed += s.executeOps(ctx, pb.TagID, rmIDs, rmOps, false, now)

	pending, unknown, _ := s.st.TagOpCounts(ctx, state.RolePublish)
	res.Pending, res.Unknown = pending, unknown
	if pending > 0 || unknown > 0 || urgentOnly {
		return res, nil
	}
	return s.completeProjection(ctx, pb, res)
}

func (s *Service) restoreSelection(ctx context.Context, op state.TagOperation, a state.Asset) error {
	return s.st.RestoreSelection(ctx, op.AssetID, op.PlanID, a.RenditionDigest, a.Score, s.now())
}

// executeOps performs one membership batch for outbox operations.
func (s *Service) executeOps(ctx context.Context, tagID string, ids []string, ops map[string]state.TagOperation, add bool, now time.Time) int {
	if len(ids) == 0 {
		return 0
	}
	sort.Strings(ids)
	done := 0
	for len(ids) > 0 {
		n := min(len(ids), immich.MaxTagBatch)
		batch := ids[:n]
		ids = ids[n:]
		// Recheck between network calls: a pause can arrive while an earlier
		// batch is in flight. Only urgent removals bypass projection pause.
		batch = slices.DeleteFunc(slices.Clone(batch), func(id string) bool {
			return !s.writesAllowed(ctx, !add && ops[id].Urgent)
		})
		if len(batch) == 0 {
			continue
		}
		results, err := s.im.TagAssets(ctx, tagID, batch, add)
		if err != nil {
			status := state.TagOpPending
			if errors.Is(err, immich.ErrAmbiguous) {
				status = state.TagOpUnknown
			}
			if errors.Is(err, immich.ErrForbidden) {
				_ = s.st.SetTagState(ctx, state.RolePublish, state.TagPermissionDenied, "API key lacks tag.asset", now)
			}
			for _, id := range batch {
				_ = s.st.ResolveTagOperation(ctx, ops[id].ID, status, err.Error(), now.Add(time.Minute), now)
			}
			continue
		}
		for _, r := range results {
			op := ops[r.ID]
			ok := r.Success || (add && r.Error == immich.BulkDuplicate) || (!add && r.Error == immich.BulkNotFound)
			if !ok {
				s.recheckRefused(ctx, r)
			}
			switch {
			case ok:
				s.confirmPublish(ctx, op, now)
				done++
			case r.Error == immich.BulkUnknown:
				_ = s.st.ResolveTagOperation(ctx, op.ID, state.TagOpUnknown, "per-asset outcome unknown", now, now)
			case r.Error == immich.BulkNotFound && add:
				_ = s.st.ResolveTagOperation(ctx, op.ID, state.TagOpFailed, "asset not found", now, now)
			default:
				if op.Attempts >= 5 {
					_ = s.st.ResolveTagOperation(ctx, op.ID, state.TagOpFailed, r.Error, now, now)
				} else {
					_ = s.st.ResolveTagOperation(ctx, op.ID, state.TagOpPending, r.Error, now.Add(backoff(op.Attempts+1)), now)
				}
			}
		}
	}
	return done
}

// confirmPublish records a confirmed publish-tag change and its history.
// Residence starts at confirmed addition; cooldown at confirmed removal.
func (s *Service) confirmPublish(ctx context.Context, op state.TagOperation, now time.Time) {
	add := op.Action == "add"
	_ = s.st.ResolveTagOperation(ctx, op.ID, state.TagOpDone, "", now, now)
	_ = s.st.SetObserved(ctx, state.RolePublish, op.AssetID, add, now)
	ev := "removed"
	if add {
		ev = "added"
	}
	_ = s.st.AppendHistory(ctx, state.HistoryEvent{AssetID: op.AssetID, Event: ev, PlanID: op.PlanID, Reason: op.Reason, At: now})
}

// completeProjection verifies full observed membership against the
// committed selection. Manual drift is repaired from current intent (never
// treated as authorization); only an exact match completes a snapshot.
func (s *Service) completeProjection(ctx context.Context, pb state.TagBinding, res ProjectResult) (ProjectResult, error) {
	now := s.now()
	observed, err := s.im.TagMembers(ctx, pb.TagID)
	if err != nil {
		return res, err
	}
	if err := s.st.ReplaceObservedMembership(ctx, state.RolePublish, observed, now); err != nil {
		return res, err
	}
	sel, err := s.st.Selection(ctx)
	if err != nil {
		return res, err
	}
	var repair []state.TagOperation
	for id := range observed {
		if _, ok := sel[id]; !ok {
			repair = append(repair, state.TagOperation{Role: state.RolePublish, AssetID: id, Action: "remove", Reason: "drift", Urgent: true})
		}
	}
	for id := range sel {
		if !observed[id] {
			repair = append(repair, state.TagOperation{Role: state.RolePublish, AssetID: id, Action: "add", Reason: "drift_repair"})
		}
	}
	if s.metrics != nil {
		missing := 0
		for _, r := range repair {
			if r.Action == "add" {
				missing++
			}
		}
		s.metrics.RecommendTagDrift(state.RolePublish, missing, len(repair)-missing)
	}
	if len(repair) > 0 {
		slices.SortFunc(repair, func(a, b state.TagOperation) int { return strings.Compare(a.AssetID, b.AssetID) })
		s.log.Warn("publish tag drift: repairing from committed intent", "changes", len(repair))
		res.Blocked = fmt.Sprintf("repairing %d drifted memberships", len(repair))
		return res, s.st.EnqueueTagOperations(ctx, repair, now)
	}
	sched, err := s.st.GetSchedule(ctx, s.rc.RotationInterval, now)
	if err != nil {
		return res, err
	}
	members := map[string]string{}
	for id, it := range sel {
		members[id] = it.Digest
	}
	pairs := map[string]string{}
	if sched.ActivePlanID != "" {
		if p, err := s.st.GetPlan(ctx, sched.ActivePlanID); err == nil {
			for _, r := range p.Removes {
				if r.Pair != "" && !r.Urgent {
					pairs[r.AssetID] = r.Pair
				}
			}
		}
	}
	gen, err := s.st.CompleteProjection(ctx, sched.ActivePlanID, members, pairs, 5, now)
	if err != nil {
		return res, err
	}
	res.Completed, res.Generation = true, gen
	s.setDegraded("projection", "")
	s.log.Info("publish projection complete", "generation", gen, "members", len(members), "plan", sched.ActivePlanID)
	s.nudgeSync()
	return res, nil
}

func sameKeys[V1, V2 any](a map[string]V1, b map[string]V2) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}
