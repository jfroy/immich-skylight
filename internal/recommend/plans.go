package recommend

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/state"
)

// PlanETag is the If-Match value for applying a plan: it binds the plan to
// the selection revision it was computed against.
func PlanETag(p state.Plan) string {
	return fmt.Sprintf(`"%s.%d"`, p.ID, p.BaseRevision)
}

// ParsePlanETag extracts the revision from an ETag for plan id.
func ParsePlanETag(id, etag string) (int64, bool) {
	var gotID string
	var rev int64
	if len(etag) < 3 || etag[0] != '"' || etag[len(etag)-1] != '"' {
		return 0, false
	}
	body := etag[1 : len(etag)-1]
	for i := len(body) - 1; i >= 0; i-- {
		if body[i] == '.' {
			gotID = body[:i]
			n, err := strconv.ParseInt(body[i+1:], 10, 64)
			if err != nil {
				return 0, false
			}
			rev = n
			break
		}
	}
	return rev, gotID == id
}

// buildPlan computes an immutable preview from cached decisions only (no
// inference). Previews never consume epochs; applying a rotation does.
func (s *Service) buildPlan(ctx context.Context, kind, opID string) (state.Plan, error) {
	now := s.now()
	sched, err := s.st.GetSchedule(ctx, s.rc.RotationInterval, now)
	if err != nil {
		return state.Plan{}, err
	}
	sel, err := s.st.Selection(ctx)
	if err != nil {
		return state.Plan{}, err
	}
	_, haveSnap, err := s.st.LatestSnapshot(ctx)
	if err != nil {
		return state.Plan{}, err
	}
	eligible, err := s.planCandidates(ctx)
	if err != nil {
		return state.Plan{}, err
	}
	due, _ := dueEpoch(sched.Anchor, sched.NextRotationAt, now, s.rc.RotationInterval)
	if kind == "auto" {
		switch {
		case len(sel) == 0 && !haveSnap:
			kind = KindInitial
		case due:
			kind = KindRotation
		case len(sel) != s.rc.TargetCount:
			kind = KindTargetChange
		default:
			kind = KindRefill
		}
	}
	history, err := s.st.HistorySummaries(ctx)
	if err != nil {
		return state.Plan{}, err
	}
	var active []PlanActive
	for id := range sel {
		active = append(active, PlanActive{ID: id, Since: history[id].LastAdded})
	}
	epoch := sched.LastEpoch
	consumes := kind == KindRotation
	if consumes {
		epoch++
	}
	out := Plan(PlanInput{
		Kind: kind, Now: now, Target: s.rc.TargetCount, RotationFraction: s.rc.RotationFraction,
		MinResidence: s.rc.MinResidence, Cooldown: s.rc.RepeatCooldown, DayCap: s.rc.DayCap,
		Seed:     fmt.Sprintf("%s/%s/%d", s.installationSeed(ctx), s.policy.DecisionHash(), epoch),
		Eligible: eligible, Active: active,
	})
	p := state.Plan{
		ID: state.NewID(), Kind: kind, Status: state.PlanPreview, Epoch: epoch, ConsumesEpoch: consumes,
		PolicyHash: s.policy.Hash(), BaseRevision: sched.SelectionRevision, Target: s.rc.TargetCount,
		Shortfall: out.Shortfall, Warnings: out.Warnings, OperationID: opID, CreatedAt: now,
	}
	for _, c := range out.Desired {
		score := c.Score
		p.Desired = append(p.Desired, state.PlanItem{AssetID: c.ID, Digest: c.Digest, Score: &score})
	}
	for _, c := range out.Adds {
		score := c.Score
		p.Adds = append(p.Adds, state.PlanChange{AssetID: c.ID, Reason: c.Reason, Score: &score, Pair: c.Pair, Digest: c.Digest})
	}
	for _, c := range out.Removes {
		score := c.Score
		p.Removes = append(p.Removes, state.PlanChange{AssetID: c.ID, Reason: c.Reason, Urgent: c.Urgent, Score: &score, Pair: c.Pair})
	}
	frames := 0
	if o := s.syncObserver(); o != nil {
		frames = len(o.Report().Frames)
	}
	p.SyncImpact = state.SyncImpact{Frames: frames, UploadsExpected: frames * len(p.Adds), DeletesExpected: frames * len(p.Removes)}
	if s.rc.SyncPolicy == config.SyncAdditive {
		p.Warnings = append(p.Warnings, "additive sync policy: the target and AI guarantees cover only the recommender's collection, not other selectors")
	}
	if t, _ := s.st.Meta(ctx, "recommend_transition"); t == "pending" {
		p.Warnings = append(p.Warnings, "selector transition pending: tracked legacy frame photos are retained until approved via POST /api/v1/tag-adoptions")
	}
	if _, ok := s.binding(ctx, state.RolePublish); !ok {
		p.Warnings = append(p.Warnings, "publish tag is not usable: apply will wait for binding/adoption")
	}
	if s.cfg.DryRun {
		p.Warnings = append(p.Warnings, "DRY_RUN: this preview cannot be applied")
	}
	return p, s.st.CreatePlan(ctx, p)
}

// installationSeed is stable per installation.
func (s *Service) installationSeed(ctx context.Context) string {
	return s.st.Fingerprint
}

// planCandidates loads eligible assets with history for the planner.
func (s *Service) planCandidates(ctx context.Context) ([]PlanCandidate, error) {
	assets, err := s.st.ListAssets(ctx, state.AssetFilter{Status: state.StatusEligible})
	if err != nil {
		return nil, err
	}
	history, err := s.st.HistorySummaries(ctx)
	if err != nil {
		return nil, err
	}
	revoked, err := s.st.Revocations(ctx)
	if err != nil {
		return nil, err
	}
	dups := s.duplicateGroups(ctx, assets)
	var out []PlanCandidate
	for _, a := range assets {
		if _, r := revoked[a.ID]; r || a.RenditionDigest == "" || a.Score == nil || !a.Qualified {
			continue
		}
		h := history[a.ID]
		out = append(out, PlanCandidate{
			ID: a.ID, Score: *a.Score, Digest: a.RenditionDigest, Day: a.CaptureDay, CapturedAt: a.CapturedAt,
			People: a.MatchedPeople, DuplicateID: dups[a.ID], PHash: a.PerceptualHash,
			LastAdded: h.LastAdded, LastRemoved: h.LastRemoved, Times: h.Times,
		})
	}
	return out, nil
}

// duplicateGroups groups exact duplicates by approved digest and stack.
func (s *Service) duplicateGroups(_ context.Context, assets []state.Asset) map[string]string {
	out := map[string]string{}
	for _, a := range assets {
		switch {
		case a.StackID != "":
			out[a.ID] = "stack:" + a.StackID
		case a.RenditionDigest != "":
			out[a.ID] = "digest:" + a.RenditionDigest
		}
	}
	return out
}

// applyPlan commits a preview and starts projection. It never calls
// Skylight; the existing sync engine delivers the projected tag.
func (s *Service) applyPlan(ctx context.Context, planID string, revision int64, approver string) (state.Plan, error) {
	if s.cfg.DryRun {
		return state.Plan{}, ErrDryRun
	}
	if _, ok := s.binding(ctx, state.RolePublish); !ok {
		return state.Plan{}, errors.New("publish tag is not bound or awaits adoption")
	}
	if _, ok := s.binding(ctx, state.RoleCandidate); !ok {
		return state.Plan{}, errors.New("candidate tag is not bound or awaits adoption")
	}
	s.projMu.Lock()
	now := s.now()
	p, err := s.st.GetPlan(ctx, planID)
	if err != nil {
		s.projMu.Unlock()
		return p, err
	}
	next := time.Time{}
	if p.ConsumesEpoch {
		sched, err := s.st.GetSchedule(ctx, s.rc.RotationInterval, now)
		if err != nil {
			s.projMu.Unlock()
			return p, err
		}
		_, next = dueEpoch(sched.Anchor, sched.NextRotationAt, now, s.rc.RotationInterval)
		if !next.After(now) {
			next = now.Add(s.rc.RotationInterval)
		}
	}
	p, err = s.st.ApplyPlan(ctx, planID, revision, approver, next, now)
	s.projMu.Unlock()
	if err != nil {
		return p, err
	}
	s.log.Info("plan applied", "plan", p.ID, "kind", p.Kind, "adds", len(p.Adds), "removes", len(p.Removes), "by", approver)
	if _, err := s.projectPublish(ctx); err != nil {
		s.log.Warn("projection after apply", "err", err)
	}
	return p, nil
}

// ErrDryRun reports a mutation refused in DRY_RUN.
var ErrDryRun = errors.New("DRY_RUN is enabled: publication changes are previews only")

// autoPublish applies scheduled plans in automatic mode after bootstrap:
// the initial selection, vacancy refills, target changes and due weekly
// rotations. New arrivals never churn a full set midweek.
func (s *Service) autoPublish(ctx context.Context) {
	if s.rc.Publication != config.PublicationAutomatic || s.cfg.DryRun || s.paused(ctx, state.PauseAutomaticPublication) {
		return
	}
	if ok, err := s.Bootstrapped(ctx); err != nil || !ok {
		return
	}
	if _, ok := s.binding(ctx, state.RolePublish); !ok {
		return
	}
	now := s.now()
	sched, err := s.st.GetSchedule(ctx, s.rc.RotationInterval, now)
	if err != nil || sched.ActivePlanID != "" {
		return // resume the unfinished projection instead of rotating again
	}
	sel, err := s.st.Selection(ctx)
	if err != nil {
		return
	}
	due, _ := dueEpoch(sched.Anchor, sched.NextRotationAt, now, s.rc.RotationInterval)
	kind := ""
	switch {
	case len(sel) == 0:
		kind = KindInitial
	case due:
		kind = KindRotation
	case len(sel) > s.rc.TargetCount:
		kind = KindTargetChange
	case len(sel) < s.rc.TargetCount:
		kind = KindRefill
	default:
		return
	}
	p, err := s.buildPlan(ctx, kind, "")
	if err != nil {
		s.log.Warn("automatic plan", "err", err)
		return
	}
	if len(p.Adds) == 0 && len(p.Removes) == 0 && !p.ConsumesEpoch {
		_ = s.st.SetPlanStatus(ctx, p.ID, state.PlanSuperseded, now)
		return
	}
	if _, err := s.applyPlan(ctx, p.ID, p.BaseRevision, "system:automatic"); err != nil {
		s.log.Warn("automatic apply", "plan", p.ID, "err", err)
	}
}
