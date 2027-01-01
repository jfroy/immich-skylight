package recommend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/state"
)

// Job kinds.
const (
	JobScan           = "scan"
	JobAnalysis       = "analysis"
	JobPlan           = "plan"
	JobPlanApply      = "plan_apply"
	JobTagAdoption    = "tag_adoption"
	JobReconciliation = "reconciliation"
	JobControl        = "control"
	JobCancel         = "cancel"
	JobSyncResolution = "sync_resolution"
)

// APIError is an admission error mapped to an HTTP problem.
type APIError struct {
	Status int
	Code   string
	Detail string
}

func (e *APIError) Error() string { return e.Code + ": " + e.Detail }

func apiErr(status int, code, format string, args ...any) *APIError {
	return &APIError{Status: status, Code: code, Detail: fmt.Sprintf(format, args...)}
}

// Request bodies (validated by the generated API layer, then here).
type (
	ScanRequest struct {
		Kind string `json:"kind"`
	}
	AnalysisRequest struct {
		Purpose   string   `json:"purpose"`
		AssetIDs  []string `json:"asset_ids,omitempty"`
		Statuses  []string `json:"statuses,omitempty"`
		MaxAssets int      `json:"max_assets"`
	}
	PlanRequest struct {
		Kind string `json:"kind"`
	}
	ApplyRequest struct {
		PlanID  string `json:"plan_id"`
		IfMatch string `json:"if_match"`
	}
	AdoptionRequest struct {
		Role                  string `json:"role"`
		TagID                 string `json:"tag_id"`
		SelectorTransitionAck bool   `json:"selector_transition_ack"`
		Note                  string `json:"note,omitempty"`
		IfMatch               string `json:"if_match"`
	}
	ReconcileRequest struct {
		Tags      bool `json:"tags"`
		SyncNudge bool `json:"sync_nudge"`
	}
	ControlRequest struct {
		Scopes []string `json:"scopes"`
		Reason string   `json:"reason,omitempty"`
		Resume bool     `json:"resume"`
	}
	CancelRequest struct {
		JobID string `json:"job_id"`
	}
	ResolveRequest struct {
		ID         int64  `json:"id"`
		Resolution string `json:"resolution"`
		MessageIDs []int  `json:"message_ids,omitempty"`
		Note       string `json:"note"`
	}
)

// Submission is one mutating API call.
type Submission struct {
	Kind           string
	Principal      string
	Route          string
	IdempotencyKey string
	Body           any
}

// Submit admits a mutation: it validates preconditions, then durably
// commits the job (or returns the original job for a replayed key) before
// returning, so callers acknowledge only committed work.
func (s *Service) Submit(ctx context.Context, sub Submission) (state.Operation, bool, error) {
	body, err := json.Marshal(sub.Body)
	if err != nil {
		return state.Operation{}, false, err
	}
	if len(body) > 64<<10 {
		return state.Operation{}, false, apiErr(http.StatusRequestEntityTooLarge, "too_large", "request too large")
	}
	sum := sha256.Sum256(append([]byte(sub.Kind+"\x00"+sub.Route+"\x00"), body...))
	n := state.NewOperation{
		Kind: sub.Kind, Principal: sub.Principal, Route: sub.Route, IdempotencyKey: sub.IdempotencyKey,
		RequestHash: hex.EncodeToString(sum[:]), Request: body, MaxActive: s.rc.Control.MaxQueuedJobs,
	}
	// A replay must return the original job even if preconditions have
	// since changed, so look it up before validating.
	if op, replay, err := s.lookupReplay(ctx, n); err != nil || replay {
		return op, replay, err
	}
	if err := s.admit(ctx, sub, &n); err != nil {
		return state.Operation{}, false, err
	}
	op, replay, err := s.st.AdmitOperation(ctx, n, s.now())
	switch {
	case errors.Is(err, state.ErrIdempotencyConflict):
		return op, false, apiErr(http.StatusConflict, "idempotency_conflict", "Idempotency-Key was already used with a different request")
	case errors.Is(err, state.ErrOverloaded):
		return op, false, apiErr(http.StatusTooManyRequests, "overloaded", "too many queued jobs; retry later")
	case errors.Is(err, state.ErrBusy):
		return op, false, apiErr(http.StatusConflict, "busy", "a %s job is already active", sub.Kind)
	case err != nil:
		return op, false, apiErr(http.StatusServiceUnavailable, "storage_unavailable", "%v", err)
	}
	if s.metrics != nil && !replay {
		s.metrics.RecommendJob(op.Kind, op.Status)
	}
	return op, replay, nil
}

func (s *Service) lookupReplay(ctx context.Context, n state.NewOperation) (state.Operation, bool, error) {
	op, err := s.st.FindOperation(ctx, n.Principal, n.Route, n.IdempotencyKey)
	switch {
	case errors.Is(err, state.ErrNotFound):
		return state.Operation{}, false, nil
	case err != nil:
		return state.Operation{}, false, apiErr(http.StatusServiceUnavailable, "storage_unavailable", "%v", err)
	case op.RequestHash != n.RequestHash:
		return state.Operation{}, false, apiErr(http.StatusConflict, "idempotency_conflict", "Idempotency-Key was already used with a different request")
	}
	return op, true, nil
}

// admit validates a submission and fills effective settings; synchronous
// kinds are executed here and recorded as completed.
func (s *Service) admit(ctx context.Context, sub Submission, n *state.NewOperation) error {
	now := s.now()
	switch b := sub.Body.(type) {
	case ScanRequest:
		n.Singleton = true
		if b.Kind == "incremental" {
			if _, ok, _ := s.st.LatestScan(ctx, "full", "complete"); !ok {
				return apiErr(http.StatusConflict, "full_scan_required", "an incremental scan requires a completed full scan")
			}
		}
		n.Effective = s.effective(ctx)
	case AnalysisRequest:
		n.Singleton = true
		if !s.rc.Inference.Enabled() {
			return apiErr(http.StatusConflict, "inference_not_configured", "no analyzer is configured (INFERENCE_PROVIDER)")
		}
		if len(b.AssetIDs) == 0 && len(b.Statuses) == 0 {
			return apiErr(http.StatusBadRequest, "scope_required", "asset_ids or statuses is required; no silent full-library invalidation")
		}
		if b.Purpose == "evaluation" && s.rc.EvaluationLabelsFile == "" {
			return apiErr(http.StatusConflict, "labels_not_configured", "evaluation needs RECOMMEND_EVALUATION_LABELS_FILE (private, outside git)")
		}
		n.Effective = s.effective(ctx)
	case PlanRequest:
	case ApplyRequest:
		n.Singleton = true
		if s.cfg.DryRun {
			return apiErr(http.StatusConflict, "dry_run", "DRY_RUN is enabled: plans are previews only")
		}
		p, err := s.st.GetPlan(ctx, b.PlanID)
		if errors.Is(err, state.ErrNotFound) {
			return apiErr(http.StatusNotFound, "not_found", "plan not found")
		}
		if err != nil {
			return err
		}
		rev, ok := ParsePlanETag(p.ID, b.IfMatch)
		if !ok || rev != p.BaseRevision {
			return apiErr(http.StatusPreconditionFailed, "stale", "If-Match does not match the plan's ETag")
		}
		sched, err := s.st.GetSchedule(ctx, s.rc.RotationInterval, now)
		if err != nil {
			return err
		}
		if p.Status != state.PlanPreview || sched.SelectionRevision != p.BaseRevision {
			return apiErr(http.StatusPreconditionFailed, "stale", "the preview is stale (selection revision %d, plan based on %d, status %s); create a new preview", sched.SelectionRevision, p.BaseRevision, p.Status)
		}
		if sched.ActivePlanID != "" {
			return apiErr(http.StatusConflict, "projection_active", "plan %s is still projecting", sched.ActivePlanID)
		}
	case AdoptionRequest:
		n.Singleton = true
		if s.cfg.DryRun {
			return apiErr(http.StatusConflict, "dry_run", "DRY_RUN is enabled: no tag adoption")
		}
		prev, err := s.adoptionPreview(ctx, b.Role)
		if err != nil {
			return apiErr(http.StatusConflict, "no_adoption_pending", "%v", err)
		}
		if prev.TagID != b.TagID || prev.ETag != b.IfMatch {
			return apiErr(http.StatusPreconditionFailed, "stale", "adoption preview changed; re-read GET /api/v1/tags")
		}
		if prev.SelectorTransitionRemovals > 0 && !b.SelectorTransitionAck {
			return apiErr(http.StatusConflict, "transition_ack_required", "%d tracked frame photos would be removed by the selector transition; set selector_transition_ack", prev.SelectorTransitionRemovals)
		}
	case ReconcileRequest:
	case ControlRequest:
		for _, sc := range b.Scopes {
			if !slices.Contains([]string{state.PauseAnalysis, state.PauseProjection, state.PauseAutomaticPublication, state.PauseAllWrites}, sc) {
				return apiErr(http.StatusBadRequest, "invalid_scope", "unknown scope %q", sc)
			}
		}
		if err := s.st.SetPaused(ctx, b.Scopes, !b.Resume, b.Reason, sub.Principal, now); err != nil {
			return err
		}
		res, _ := json.Marshal(s.controlState(ctx))
		n.Completed = &state.Completion{Status: state.OpSucceeded, Result: res}
		s.nudge()
	case CancelRequest:
		op, err := s.st.RequestCancel(ctx, b.JobID, now)
		if errors.Is(err, state.ErrNotFound) {
			return apiErr(http.StatusNotFound, "not_found", "job not found")
		}
		if err != nil {
			return err
		}
		res, _ := json.Marshal(map[string]any{"job_id": op.ID, "status": op.Status, "cancel_requested": op.CancelRequested})
		n.Completed = &state.Completion{Status: state.OpSucceeded, Result: res}
	case ResolveRequest:
		if b.Resolution == "verified_present" && len(b.MessageIDs) == 0 {
			return apiErr(http.StatusBadRequest, "message_ids_required", "verified_present requires the message_ids observed on the frame")
		}
		err := s.st.ResolveSyncOp(ctx, b.ID, b.Resolution == "verified_present", b.MessageIDs, now)
		if errors.Is(err, state.ErrNotFound) {
			return apiErr(http.StatusNotFound, "not_found", "unknown outcome not found")
		}
		if err != nil {
			return apiErr(http.StatusConflict, "not_unknown", "%v", err)
		}
		_ = s.st.Audit(ctx, state.AuditEntry{At: now, Principal: sub.Principal, Method: "POST", Route: sub.Route, Status: 200,
			Detail: fmt.Sprintf("sync outcome %d resolved as %s", b.ID, b.Resolution)})
		n.Completed = &state.Completion{Status: state.OpSucceeded, Result: json.RawMessage(`{}`)}
		s.nudgeSync()
	default:
		return apiErr(http.StatusBadRequest, "unsupported", "unsupported request")
	}
	return nil
}

func (s *Service) effective(ctx context.Context) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"policy_hash": s.policy.Hash(), "decision_hash": s.policy.DecisionHash(),
		"publication": s.rc.Publication, "dry_run": s.cfg.DryRun,
	})
	return b
}

// ControlState is the pause/publication state.
type ControlState struct {
	Paused      []string
	Reason      string
	Publication string
	DryRun      bool
}

func (s *Service) controlState(ctx context.Context) ControlState {
	p, _ := s.st.Pauses(ctx)
	return ControlState{Paused: p.List(), Reason: p.Reason, Publication: string(s.rc.Publication), DryRun: s.cfg.DryRun}
}

// Control returns the current control state.
func (s *Service) Control(ctx context.Context) ControlState { return s.controlState(ctx) }

// jobLanes groups job kinds that run one at a time. Analysis and scans can
// take hours on a large library, so neither may hold up the short jobs.
var jobLanes = [][]string{
	{JobAnalysis},
	{JobScan},
	{JobPlan, JobPlanApply, JobTagAdoption, JobReconciliation},
}

func (s *Service) runJobLanes(ctx context.Context) {
	var wg sync.WaitGroup
	for _, kinds := range jobLanes {
		wg.Go(func() { s.opsLoop(ctx, kinds) })
	}
	wg.Wait()
}

// opsLoop claims and executes durable jobs of the given kinds. Handlers never run on the HTTP
// request path, and never while holding a database transaction.
func (s *Service) opsLoop(ctx context.Context, kinds []string) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		op, err := s.st.ClaimOperation(ctx, kinds, s.owner, 2*time.Minute, s.now())
		if err != nil || op == nil {
			continue
		}
		s.execute(ctx, *op)
	}
}

// jobCtx carries a job's lease for fenced progress writes.
type jobCtx struct {
	s  *Service
	op state.Operation
}

func (j jobCtx) progress(ctx context.Context, phase string, done int64, total *int64, counts map[string]int64, checkpoint any, partial any) error {
	p, _ := json.Marshal(map[string]any{"phase": phase, "done": done, "total": total, "counts": counts})
	u := state.OperationUpdate{Progress: p}
	if checkpoint != nil {
		u.Checkpoint, _ = json.Marshal(checkpoint)
	}
	if partial != nil {
		u.Result, _ = json.Marshal(partial)
	}
	return j.s.st.UpdateOperation(ctx, j.op.ID, j.op.LeaseGeneration, u, j.s.now())
}

// errDeferred reports a job that resumes automatically at until.
type errDeferred struct {
	until        time.Time
	code, detail string
	result       any
}

func (e *errDeferred) Error() string {
	return e.code + ": deferred until " + e.until.Format(time.RFC3339)
}

func (s *Service) execute(parent context.Context, op state.Operation) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// Lease renewal and cooperative cancellation.
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				canceled, err := s.st.RenewOperationLease(ctx, op.ID, op.LeaseGeneration, 2*time.Minute, s.now())
				if err != nil || canceled {
					cancel()
					return
				}
			}
		}
	}()
	j := jobCtx{s: s, op: op}
	result, err := s.dispatch(ctx, j)
	now := s.now()
	fctx := context.WithoutCancel(parent)
	c := state.Completion{Status: state.OpSucceeded}
	if result != nil {
		c.Result, _ = json.Marshal(result)
	}
	var ae *APIError
	var def *errDeferred
	var retryAt time.Time
	switch {
	case err == nil:
	case errors.As(err, &def):
		c.Status, retryAt, c.ErrorCode, c.ErrorDetail = state.OpDeferred, def.until, def.code, def.detail
		c.Result, _ = json.Marshal(def.result)
	case errors.Is(err, context.Canceled) && parent.Err() == nil:
		c.Status, c.ErrorCode, c.ErrorDetail = state.OpCanceled, "canceled", "stopped cooperatively; tag changes already made are reported, not rolled back"
	case parent.Err() != nil:
		return // shutting down: the lease expires and the job resumes after restart
	case errors.As(err, &ae):
		c.Status, c.ErrorCode, c.ErrorDetail = state.OpFailed, ae.Code, ae.Detail
	case errors.Is(err, state.ErrStale):
		c.Status, c.ErrorCode, c.ErrorDetail = state.OpFailed, "stale", err.Error()
	default:
		c.Status, c.ErrorCode, c.ErrorDetail = state.OpFailed, "error", err.Error()
	}
	if ferr := s.st.FinishOperation(fctx, op.ID, op.LeaseGeneration, c, retryAt, now); ferr != nil {
		s.log.Warn("finishing job", "job", op.ID, "err", ferr)
	}
	if s.metrics != nil {
		s.metrics.RecommendJob(op.Kind, c.Status)
	}
	s.log.Info("job finished", "job", op.ID, "kind", op.Kind, "status", c.Status, "code", c.ErrorCode)
}

func (s *Service) dispatch(ctx context.Context, j jobCtx) (any, error) {
	op := j.op
	switch op.Kind {
	case JobScan:
		var r ScanRequest
		_ = json.Unmarshal(op.Request, &r)
		res, err := s.scan(ctx, r.Kind, op.ID, func(c scanCursor) error {
			return j.progress(ctx, "discovery", int64(c.Seen), nil, map[string]int64{"qualified": int64(c.Qualified)}, c, nil)
		})
		if errors.Is(err, state.ErrBusy) {
			return nil, apiErr(http.StatusConflict, "busy", "a background scan is running; retry the job later")
		}
		if err != nil {
			return res, err
		}
		_ = j.progress(ctx, "candidate_reflection", int64(res.Seen), nil, nil, nil, res)
		refl, rerr := s.reflectCandidates(ctx)
		out := map[string]any{"scan": res, "candidate_reflection": refl}
		if rerr != nil {
			out["candidate_reflection_error"] = rerr.Error()
		}
		return out, nil
	case JobAnalysis:
		var r AnalysisRequest
		_ = json.Unmarshal(op.Request, &r)
		return s.runAnalysisJob(ctx, j, r)
	case JobPlan:
		var r PlanRequest
		_ = json.Unmarshal(op.Request, &r)
		p, err := s.buildPlan(ctx, r.Kind, op.ID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"plan_id": p.ID, "kind": p.Kind, "adds": len(p.Adds), "removes": len(p.Removes), "shortfall": p.Shortfall, "etag": PlanETag(p)}, nil
	case JobPlanApply:
		var r ApplyRequest
		_ = json.Unmarshal(op.Request, &r)
		rev, _ := ParsePlanETag(r.PlanID, r.IfMatch)
		p, err := s.applyPlan(ctx, r.PlanID, rev, "operator:"+op.Principal)
		if err != nil {
			return nil, err
		}
		return map[string]any{"plan_id": p.ID, "status": p.Status, "note": "tag projection in progress; sync delivery is reported separately"}, nil
	case JobTagAdoption:
		var r AdoptionRequest
		_ = json.Unmarshal(op.Request, &r)
		return s.adopt(ctx, r, op.Principal)
	case JobReconciliation:
		var r ReconcileRequest
		_ = json.Unmarshal(op.Request, &r)
		out := map[string]any{}
		if r.Tags {
			s.bindTags(ctx)
			refl, err := s.reflectCandidates(ctx)
			out["candidate_reflection"] = refl
			if err != nil {
				out["candidate_reflection_error"] = err.Error()
			}
			proj, err := s.projectPublish(ctx)
			out["publish_projection"] = proj
			if err != nil {
				out["publish_projection_error"] = err.Error()
			}
		}
		if r.SyncNudge {
			s.nudgeSync()
			out["sync_nudged"] = true
		}
		return out, nil
	}
	return nil, fmt.Errorf("unknown job kind %q", op.Kind)
}

// analysisCheckpoint resumes a job without re-analyzing finished assets.
type analysisCheckpoint struct {
	Done []string `json:"done"`
}

// AnalysisJobResult summarizes an analysis job.
type AnalysisJobResult struct {
	Purpose    string         `json:"purpose"`
	Selected   int            `json:"selected"`
	Analyzed   int            `json:"analyzed"`
	CacheHits  int            `json:"cache_hits"`
	ByStatus   map[string]int `json:"by_status"`
	Errors     int            `json:"errors"`
	Skipped    int            `json:"skipped"`
	LatencyP50 string         `json:"latency_p50,omitempty"`
	LatencyP95 string         `json:"latency_p95,omitempty"`
	Evaluation *EvalReport    `json:"evaluation,omitempty"`
}

func (s *Service) runAnalysisJob(ctx context.Context, j jobCtx, r AnalysisRequest) (any, error) {
	op := j.op
	var cp analysisCheckpoint
	_ = json.Unmarshal(op.Checkpoint, &cp)
	done := map[string]bool{}
	for _, id := range cp.Done {
		done[id] = true
	}
	ids, err := s.selectAnalysisAssets(ctx, r)
	if err != nil {
		return nil, err
	}
	var labels map[string]EvalLabel
	if r.Purpose == "evaluation" {
		if labels, err = loadEvalLabels(s.rc.EvaluationLabelsFile); err != nil {
			return nil, apiErr(http.StatusConflict, "labels_invalid", "%v", err)
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { _, ok := labels[id]; return !ok })
	}
	res := AnalysisJobResult{Purpose: r.Purpose, Selected: len(ids), ByStatus: map[string]int{}}
	var latencies []time.Duration
	var evalRows []evalRow
	total := int64(len(ids))
	opts := analyzeOpts{force: r.Purpose != "analysis", parallel: r.Purpose == "evaluation", noDecision: r.Purpose == "evaluation"}
	finish := func() {
		if len(latencies) > 0 {
			slices.Sort(latencies)
			res.LatencyP50 = latencies[len(latencies)/2].String()
			res.LatencyP95 = latencies[min(len(latencies)-1, len(latencies)*95/100)].String()
		}
		if r.Purpose == "evaluation" {
			rep := buildEvalReport(evalRows, s.manifest.Required(), s.manifest.VLMStage().Name)
			res.Evaluation = &rep
		}
	}
	size := max(1, s.rc.Inference.BatchSize)
	lease := max(s.rc.Inference.BatchTimeout, 15*time.Minute)
	var pending []string
	for _, id := range ids {
		if !done[id] {
			pending = append(pending, id)
		}
	}
	processed := int64(len(ids) - len(pending))
	swapDeferred := false
	deferCode := deferSwap
	for start := 0; start < len(pending); start += size {
		if err := ctx.Err(); err != nil {
			finish()
			return res, err
		}
		if s.paused(ctx, state.PauseAnalysis) {
			finish()
			return nil, &errDeferred{until: s.now().Add(time.Minute), code: deferPaused,
				detail: "analysis is paused; resumes automatically after the pause is cleared", result: res}
		}
		if open, until, reason := s.openAnalyzer(s.now()); open {
			finish()
			return nil, &errDeferred{until: until, code: deferCircuit, detail: circuitDetail(reason), result: res}
		}
		if now := s.now(); !config.InWindows(s.rc.Inference.AnalysisWindow, now) {
			finish()
			return nil, &errDeferred{until: config.NextWindowStart(s.rc.Inference.AnalysisWindow, now), code: deferWindow,
				detail: "outside INFERENCE_ANALYSIS_WINDOW; resumes automatically at the next window", result: res}
		}
		chunk := pending[start:min(start+size, len(pending))]
		s.batchMu.Lock() // one batch at a time: background batches yield
		var leased []state.Work
		var chunkIDs []string
		for _, id := range chunk {
			w, ok, err := s.st.LeaseAsset(ctx, id, state.WorkAnalyze, s.owner, lease, s.now())
			if err != nil {
				s.batchMu.Unlock()
				return res, err
			}
			if !ok {
				res.Skipped++ // a background worker is analyzing it right now
				continue
			}
			leased, chunkIDs = append(leased, w), append(chunkIDs, id)
		}
		bctx, cancel := context.WithTimeout(ctx, lease)
		outs := s.analyzeBatch(bctx, chunkIDs, opts)
		cancel()
		s.batchMu.Unlock()
		for i, out := range outs {
			id, w := chunkIDs[i], leased[i]
			s.finishWork(ctx, w, out)
			if out.SwapDeferred {
				swapDeferred = true
				if out.DeferCode != "" {
					deferCode = out.DeferCode
				}
				continue // not done: a resumed job retries it
			}
			res.Analyzed++
			if out.Cached {
				res.CacheHits++
			}
			latencies = append(latencies, out.Latency)
			switch {
			case out.Status != "":
				res.ByStatus[out.Status]++
			case out.Err != nil || out.Retry:
				res.Errors++
			}
			if r.Purpose == "evaluation" {
				evalRows = append(evalRows, evalRow{Label: labels[id], Stages: out.Stages})
			}
			cp.Done = append(cp.Done, id)
		}
		processed += int64(len(chunk))
		counts := map[string]int64{}
		for k, v := range res.ByStatus {
			counts[k] = int64(v)
		}
		if err := j.progress(ctx, "analysis", processed, &total, counts, cp, nil); err != nil {
			return res, err
		}
		if swapDeferred {
			break // the pool is not loading: resume later rather than spend another allowance
		}
	}
	if swapDeferred {
		finish()
		detail := "the model pool did not load in time; resumes automatically"
		switch deferCode {
		case deferCapacity:
			detail = "prepared rendition memory limit reached; remaining assets resume automatically"
		case deferCircuit:
			_, _, reason := s.openAnalyzer(s.now())
			detail = circuitDetail(reason)
		}
		return nil, &errDeferred{until: s.now().Add(time.Minute), code: deferCode,
			detail: detail, result: res}
	}
	finish()
	return res, nil
}

func circuitDetail(reason string) string {
	return "analyzer unavailable (" + reason + "); resumes automatically once its circuit breaker closes"
}

func (s *Service) selectAnalysisAssets(ctx context.Context, r AnalysisRequest) ([]string, error) {
	yes := true
	f := state.AssetFilter{Qualified: &yes, Limit: r.MaxAssets}
	if len(r.AssetIDs) > 0 {
		f.IDs = r.AssetIDs
	}
	if len(r.Statuses) > 0 {
		f.Statuses = r.Statuses
	}
	assets, err := s.st.ListAssets(ctx, f)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, a := range assets {
		ids = append(ids, a.ID)
	}
	sort.Strings(ids)
	return ids, nil
}

// adopt approves management of an existing nonempty tag (and, for the
// publish tag, the selector transition). It never deletes tags or assets.
func (s *Service) adopt(ctx context.Context, r AdoptionRequest, principal string) (any, error) {
	now := s.now()
	prev, err := s.adoptionPreview(ctx, r.Role)
	if err != nil {
		return nil, apiErr(http.StatusConflict, "no_adoption_pending", "%v", err)
	}
	if prev.TagID != r.TagID || prev.ETag != r.IfMatch {
		return nil, apiErr(http.StatusPreconditionFailed, "stale", "adoption preview changed")
	}
	bindings, err := s.st.TagBindings(ctx)
	if err != nil {
		return nil, err
	}
	b, ok := bindings[r.Role]
	if !ok || b.TagID != r.TagID {
		// Explicit rebinding to the configured path's tag.
		b = state.TagBinding{Role: r.Role, TagID: r.TagID, Path: prev.Path, Mode: string(s.rc.TagMode), BoundAt: now}
	}
	b.Path, b.Adoption, b.State, b.Detail, b.CheckedAt = prev.Path, "adopted", state.TagOK, "", now
	if err := s.st.SetTagBinding(ctx, b); err != nil {
		return nil, err
	}
	if r.Role == state.RolePublish && r.SelectorTransitionAck {
		if err := s.st.SetMeta(ctx, "recommend_transition", "approved:"+principal+":"+now.UTC().Format(time.RFC3339)); err != nil {
			return nil, err
		}
	}
	if err := s.st.BumpSelectionRevision(ctx, now); err != nil {
		return nil, err
	}
	_ = s.st.Audit(ctx, state.AuditEntry{At: now, Principal: principal, Method: "POST", Route: "/api/v1/tag-adoptions", Status: 200,
		Detail: fmt.Sprintf("adopted %s tag %s (%d existing members); transition_ack=%v", r.Role, r.TagID, prev.ExistingMembers, r.SelectorTransitionAck)})
	s.nudge()
	return map[string]any{"role": r.Role, "tag_id": r.TagID, "adopted": true, "existing_members": prev.ExistingMembers,
		"note": "membership now converges to policy on the next projection; manual changes to managed tags are drift"}, nil
}

// AdoptionPreview describes a pending adoption.
type AdoptionPreview struct {
	Role                       string
	TagID                      string
	Path                       string
	ETag                       string
	ExistingMembers            int
	WouldRemove                int
	SampleRemove               []string
	SelectorTransitionRemovals int
}

// adoptionPreview reports what adopting role's pending tag would change.
func (s *Service) adoptionPreview(ctx context.Context, role string) (AdoptionPreview, error) {
	bindings, err := s.st.TagBindings(ctx)
	if err != nil {
		return AdoptionPreview{}, err
	}
	b, ok := bindings[role]
	transition, _ := s.st.Meta(ctx, "recommend_transition")
	needTransition := role == state.RolePublish && transition == "pending"
	if !ok || (b.State != state.TagPendingAdoption && b.State != state.TagRenamed && !needTransition) {
		return AdoptionPreview{}, fmt.Errorf("no adoption pending for the %s tag", role)
	}
	p := AdoptionPreview{Role: role, TagID: b.TagID, Path: b.Path}
	if b.State == state.TagRenamed {
		// Rebind to the tag at the configured path, if it exists.
		tags, err := s.im.Tags(ctx)
		if err != nil {
			return p, err
		}
		for _, t := range tags {
			if strings.EqualFold(t.Value, s.rolePath(role)) {
				p.TagID, p.Path = t.ID, t.Value
			}
		}
		if p.Path != s.rolePath(role) && !strings.EqualFold(p.Path, s.rolePath(role)) {
			return p, fmt.Errorf("configured %s tag %q does not exist yet", role, s.rolePath(role))
		}
	}
	members, _ := s.st.ObservedMembers(ctx, role)
	p.ExistingMembers = len(members)
	var desired map[string]bool
	if role == state.RoleCandidate {
		desired, _ = s.st.QualifiedIDs(ctx)
	} else {
		sel, _ := s.st.Selection(ctx)
		desired = map[string]bool{}
		for id := range sel {
			desired[id] = true
		}
	}
	var rm []string
	for id := range members {
		if !desired[id] {
			rm = append(rm, id)
		}
	}
	sort.Strings(rm)
	p.WouldRemove, p.SampleRemove = len(rm), rm[:min(len(rm), 20)]
	if needTransition {
		snap, err := s.st.Snapshot(ctx)
		if err == nil {
			known, _ := s.st.EverPublished(ctx)
			for id := range snap {
				if !known[id] {
					p.SelectorTransitionRemovals++
				}
			}
		}
	}
	sched, _ := s.st.GetSchedule(ctx, s.rc.RotationInterval, s.now())
	p.ETag = `"` + hashJSON([]any{p.Role, p.TagID, p.ExistingMembers, p.WouldRemove, p.SelectorTransitionRemovals, sched.SelectionRevision})[:16] + `"`
	return p, nil
}
