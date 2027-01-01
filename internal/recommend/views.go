package recommend

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/jfroy/immich-skylight/internal/managed"
	"github.com/jfroy/immich-skylight/internal/state"
)

// --- sync gate (managed.Gate) ---------------------------------------------------

// Selection implements managed.Gate: the last completed observed projection
// intersected with current approvals, plus the urgent deny set.
func (s *Service) Selection(ctx context.Context) (managed.Selection, error) {
	sel := managed.Selection{
		Approved: map[string]string{}, Denied: map[string]string{}, Pairs: map[string]string{},
		Rendition: string(s.rc.Rendition), Media: s.mediaOptions(),
	}
	bindings, err := s.st.TagBindings(ctx)
	if err != nil {
		return sel, err
	}
	if b, ok := bindings[state.RolePublish]; ok {
		sel.TagID = b.TagID
	}
	if sel.Denied, err = s.st.Revocations(ctx); err != nil {
		return sel, err
	}
	if sel.Known, err = s.st.EverPublished(ctx); err != nil {
		return sel, err
	}
	t, err := s.st.Meta(ctx, "recommend_transition")
	if err != nil {
		return sel, err
	}
	sel.TransitionApproved = strings.HasPrefix(t, "approved")
	snap, ok, err := s.st.LatestSnapshot(ctx)
	if err != nil || !ok {
		return sel, err
	}
	sel.Ready, sel.Generation, sel.CompletedAt, sel.Pairs = true, snap.Generation, snap.CompletedAt, snap.Pairs
	for id, digest := range snap.Members {
		if _, denied := sel.Denied[id]; denied {
			continue
		}
		a, err := s.st.GetAsset(ctx, id)
		if err != nil || a.Status != state.StatusEligible || a.RenditionDigest != digest {
			continue // approval no longer current
		}
		sel.Approved[id] = digest
	}
	return sel, nil
}

// CheckUpload uses the same metadata gate as discovery, with a fresh Immich
// detail read. Metadata-only changes cannot be detected by a rendition digest.
func (s *Service) CheckUpload(ctx context.Context, assetID, digest string) (bool, error) {
	qualified, err := s.refreshAsset(ctx, assetID, s.currentGeneration(ctx))
	if err != nil {
		return false, err
	}
	if !qualified {
		if err := s.st.Revoke(ctx, assetID, "metadata_changed", s.now()); err != nil {
			return false, err
		}
		s.nudge()
		s.nudgeSync()
		return false, nil
	}
	sel, err := s.Selection(ctx)
	if err != nil {
		return false, err
	}
	return digest != "" && sel.Approved[assetID] == digest, nil
}

// RequestReanalysis implements managed.Gate: sync prepared bytes that do not
// match the approval. The asset is revoked until reanalyzed.
func (s *Service) RequestReanalysis(ctx context.Context, assetID, reason string) {
	now := s.now()
	s.log.Warn("sync reported a rendition mismatch; reanalyzing", "asset", assetID, "reason", reason)
	_ = s.st.SetAssetStatus(ctx, assetID, state.StatusPendingAnalysis, []string{"rendition_changed"}, now)
	_ = s.st.Revoke(ctx, assetID, "rendition_changed", now)
	_ = s.st.EnqueueWork(ctx, assetID, state.WorkAnalyze, now, now)
}

// --- status ---------------------------------------------------------------------

// Status is the aggregate status read model.
type Status struct {
	Version       string
	State         string
	Reasons       []string
	Control       ControlState
	SyncPolicy    string
	ScopeNotice   string
	Policy        Policy
	PolicyHash    string
	Bootstrap     bool
	ScanRunning   bool
	LastFull      time.Time
	LastIncr      time.Time
	Queue         state.QueueStats
	ActiveJobs    int
	ByStatus      map[string]int
	Qualified     int
	Target        int
	Desired       int
	Observed      int
	Shortfall     int
	Schedule      state.Schedule
	ProjState     string
	Candidate     TagView
	Publish       TagView
	Inference     InferenceView
	Sync          managed.SyncReport
	SyncAvailable bool
	UnknownOps    int
}

// InferenceView describes the configured analyzers.
type InferenceView struct {
	Enabled     bool
	Provider    string
	Model       string
	Revision    string
	Arch        string
	CircuitOpen bool
	Stages      []StageView
}

// StageView is one pipeline stage.
type StageView struct{ Name, Role, Analyzer, Revision string }

// Status builds the status read model. Reads never trigger inference or
// tag writes.
func (s *Service) Status(ctx context.Context) (Status, error) {
	now := s.now()
	st := Status{Version: s.version, SyncPolicy: string(s.rc.SyncPolicy), Policy: s.policy, PolicyHash: s.policy.Hash(), Target: s.rc.TargetCount}
	st.Control = s.controlState(ctx)
	st.ScopeNotice = "exclusive: the publish tag is the only sync selector; the target and AI guarantees cover every photo sync delivers"
	if s.rc.SyncPolicy == "additive" {
		st.ScopeNotice = "additive: other selectors remain active; the target and AI guarantees cover only the recommender's publish-tag collection, not every photo on the frames"
	}
	var err error
	if st.ByStatus, st.Qualified, err = s.st.AssetCounts(ctx); err != nil {
		return st, err
	}
	if st.Queue, err = s.st.WorkQueueStats(ctx); err != nil {
		return st, err
	}
	if st.ActiveJobs, err = s.st.CountActiveOperations(ctx); err != nil {
		return st, err
	}
	if f, ok, _ := s.st.LatestScan(ctx, "full", "complete"); ok {
		st.LastFull = f.FinishedAt
	}
	if f, ok, _ := s.st.LatestScan(ctx, "incremental", "complete"); ok {
		st.LastIncr = f.FinishedAt
	}
	running, _ := s.st.RunningScans(ctx)
	st.ScanRunning = len(running) > 0
	st.Bootstrap, _ = s.Bootstrapped(ctx)
	if st.Schedule, err = s.st.GetSchedule(ctx, s.rc.RotationInterval, now); err != nil {
		return st, err
	}
	sel, _ := s.st.Selection(ctx)
	st.Desired = len(sel)
	if st.Candidate, err = s.tagView(ctx, state.RoleCandidate); err != nil {
		return st, err
	}
	if st.Publish, err = s.tagView(ctx, state.RolePublish); err != nil {
		return st, err
	}
	st.Observed = st.Publish.Observed
	eligible := st.ByStatus[state.StatusEligible]
	st.Shortfall = max(0, s.rc.TargetCount-min(eligible, max(st.Desired, eligible)))
	if st.Desired >= s.rc.TargetCount {
		st.Shortfall = 0
	}
	switch {
	case st.Publish.State != state.TagOK && st.Publish.State != "":
		st.ProjState = "blocked"
	case st.Schedule.ActivePlanID != "" || st.Publish.Pending > 0 || st.Publish.Unknown > 0:
		st.ProjState = "projecting"
	case st.Schedule.ProjectionGeneration > 0:
		st.ProjState = "complete"
	default:
		st.ProjState = "idle"
	}
	st.Inference = s.inferenceView(ctx)
	if o := s.syncObserver(); o != nil {
		st.Sync, st.SyncAvailable = o.Report(), true
	}
	unknown, _ := s.st.UnknownSyncOps(ctx)
	st.UnknownOps = len(unknown)
	st.Reasons = s.DegradedReasons()
	switch {
	case !s.Ready():
		st.State = "initializing"
	case len(st.Reasons) > 0:
		st.State = "degraded"
	default:
		st.State = "ok"
	}
	return st, nil
}

func (s *Service) inferenceView(ctx context.Context) InferenceView {
	v := InferenceView{Enabled: s.rc.Inference.Enabled(), Provider: s.rc.Inference.Provider, Arch: s.rc.Inference.Architecture}
	if s.vlm != nil {
		v.Model, v.Revision = s.vlm.Model(), s.vlm.Revision()
	}
	v.CircuitOpen, _, _ = s.openAnalyzer(s.now())
	if s.manifest != nil {
		for _, st := range s.manifest.Stages {
			a, r := st.AnalyzerID, st.Revision
			if st.Kind == "vlm" && s.vlm != nil {
				a, r = s.vlm.AnalyzerID(), s.vlm.Model()+"@"+s.vlm.Revision()
			}
			v.Stages = append(v.Stages, StageView{Name: st.Name, Role: st.Role, Analyzer: a, Revision: r})
		}
	}
	return v
}

// TagView is a managed tag's binding and drift.
type TagView struct {
	Role       string
	Path       string
	TagID      string
	Mode       string
	State      string
	Detail     string
	Desired    int
	Observed   int
	Missing    int
	Unexpected int
	Pending    int
	Unknown    int
	ObservedAt time.Time
}

func (s *Service) tagView(ctx context.Context, role string) (TagView, error) {
	v := TagView{Role: role, Path: s.rolePath(role), Mode: string(s.rc.TagMode), State: "unbound"}
	bindings, err := s.st.TagBindings(ctx)
	if err != nil {
		return v, err
	}
	if b, ok := bindings[role]; ok {
		v.TagID, v.State, v.Detail, v.Path = b.TagID, b.State, b.Detail, b.Path
	}
	observed, err := s.st.ObservedMembers(ctx, role)
	if err != nil {
		return v, err
	}
	var desired map[string]bool
	if role == state.RoleCandidate {
		desired, err = s.st.QualifiedIDs(ctx)
	} else {
		var sel map[string]state.SelectionItem
		sel, err = s.st.Selection(ctx)
		desired = map[string]bool{}
		for id := range sel {
			desired[id] = true
		}
	}
	if err != nil {
		return v, err
	}
	v.Desired, v.Observed = len(desired), len(observed)
	for id := range desired {
		if !observed[id] {
			v.Missing++
		}
	}
	for id := range observed {
		if !desired[id] {
			v.Unexpected++
		}
	}
	v.Pending, v.Unknown, _ = s.st.TagOpCounts(ctx, role)
	v.ObservedAt, _ = s.st.ObservedAt(ctx, role)
	return v, nil
}

// TagsView is the tags read model.
type TagsView struct {
	Candidate, Publish TagView
	ImmichTags         []string
	Favorites          bool
	FrameTags          bool
	SyncPolicy         string
	Adoptions          []AdoptionPreview
}

// Tags returns managed tag state and pending adoption previews.
func (s *Service) Tags(ctx context.Context) (TagsView, error) {
	v := TagsView{ImmichTags: s.cfg.Tags, Favorites: s.cfg.Favorites, FrameTags: s.cfg.FrameTagTemplate != "", SyncPolicy: string(s.rc.SyncPolicy)}
	var err error
	if v.Candidate, err = s.tagView(ctx, state.RoleCandidate); err != nil {
		return v, err
	}
	if v.Publish, err = s.tagView(ctx, state.RolePublish); err != nil {
		return v, err
	}
	for _, role := range []string{state.RoleCandidate, state.RolePublish} {
		if p, err := s.adoptionPreview(ctx, role); err == nil {
			v.Adoptions = append(v.Adoptions, p)
		}
	}
	return v, nil
}

// --- candidates -------------------------------------------------------------------

// CandidateView is one candidate's read model.
type CandidateView struct {
	Asset        state.Asset
	Selected     bool
	CandidateTag [2]bool // desired, observed
	PublishTag   [2]bool
	ImmichURL    string
	Explanation  string
	Evidence     []state.StageEvidence
	History      []state.HistoryEvent
}

// Candidates lists candidates (keyset pagination by asset ID).
func (s *Service) Candidates(ctx context.Context, f state.AssetFilter) ([]CandidateView, error) {
	assets, err := s.st.ListAssets(ctx, f)
	if err != nil {
		return nil, err
	}
	sel, err := s.st.Selection(ctx)
	if err != nil {
		return nil, err
	}
	cand, _ := s.st.ObservedMembers(ctx, state.RoleCandidate)
	pub, _ := s.st.ObservedMembers(ctx, state.RolePublish)
	out := make([]CandidateView, 0, len(assets))
	for _, a := range assets {
		_, selected := sel[a.ID]
		out = append(out, CandidateView{
			Asset: a, Selected: selected, CandidateTag: [2]bool{a.Qualified, cand[a.ID]}, PublishTag: [2]bool{selected, pub[a.ID]},
			ImmichURL: s.immichURL + "/photos/" + a.ID,
		})
	}
	return out, nil
}

// Candidate returns one candidate with evidence, explanation and history.
func (s *Service) Candidate(ctx context.Context, id string) (CandidateView, error) {
	views, err := s.Candidates(ctx, state.AssetFilter{IDs: []string{strings.ToLower(id)}, Limit: 1})
	if err != nil {
		return CandidateView{}, err
	}
	if len(views) == 0 {
		return CandidateView{}, state.ErrNotFound
	}
	v := views[0]
	v.Explanation = Explain(v.Asset)
	if v.Evidence, err = s.st.AssetEvidence(ctx, v.Asset.ID, ""); err != nil {
		return v, err
	}
	v.History, err = s.st.AssetHistory(ctx, v.Asset.ID)
	return v, err
}

// --- people -------------------------------------------------------------------------

// PersonView is one Immich person.
type PersonView struct {
	ID, Name   string
	Hidden     bool
	Configured bool
}

// People lists Immich people (1-based page) for configuring person IDs.
func (s *Service) People(ctx context.Context, page, size int, withHidden bool) ([]PersonView, bool, error) {
	p, err := s.im.People(ctx, page, size, withHidden)
	if err != nil {
		return nil, false, err
	}
	var out []PersonView
	for _, x := range p.People {
		out = append(out, PersonView{ID: x.ID, Name: x.Name, Hidden: x.IsHidden, Configured: contains(s.rc.PersonIDs, strings.ToLower(x.ID))})
	}
	return out, p.HasNextPage, nil
}

// --- plans / jobs / sync -------------------------------------------------------------

// Plan returns one plan.
func (s *Service) Plan(ctx context.Context, id string) (state.Plan, error) {
	return s.st.GetPlan(ctx, id)
}

// Plans lists plans newest first.
func (s *Service) Plans(ctx context.Context, before time.Time, beforeID string, limit int) ([]state.Plan, error) {
	return s.st.ListPlans(ctx, before, beforeID, limit)
}

// Job returns one job.
func (s *Service) Job(ctx context.Context, id string) (state.Operation, error) {
	return s.st.GetOperation(ctx, id)
}

// Jobs lists jobs newest first.
func (s *Service) Jobs(ctx context.Context, f state.OperationFilter) ([]state.Operation, error) {
	return s.st.ListOperations(ctx, f)
}

// SyncView is the read-only sync status.
type SyncView struct {
	Report    managed.SyncReport
	Available bool
	Unknown   []state.SyncOp
}

// SyncStatus returns existing-sync delivery status (read-only).
func (s *Service) SyncStatus(ctx context.Context) (SyncView, error) {
	var v SyncView
	if o := s.syncObserver(); o != nil {
		v.Report, v.Available = o.Report(), true
	}
	var err error
	v.Unknown, err = s.st.UnknownSyncOps(ctx)
	sort.Slice(v.Unknown, func(i, j int) bool { return v.Unknown[i].ID < v.Unknown[j].ID })
	return v, err
}

// IsNotFound reports a missing record.
func IsNotFound(err error) bool { return errors.Is(err, state.ErrNotFound) }

// recordMetrics exports low-cardinality gauges.
func (s *Service) recordMetrics(ctx context.Context) {
	if s.metrics == nil {
		return
	}
	byStatus, qualified, err := s.st.AssetCounts(ctx)
	if err == nil {
		s.metrics.RecommendCandidates(byStatus, qualified)
	}
	if st, err := s.Status(ctx); err == nil {
		s.metrics.RecommendSelection(st.Target, st.Desired, st.Observed, st.Shortfall)
		age := time.Duration(0)
		if !st.Queue.OldestPending.IsZero() {
			age = s.now().Sub(st.Queue.OldestPending)
		}
		s.metrics.RecommendQueue(st.Queue.PendingIngest, st.Queue.PendingAnalysis, age)
	}
}
