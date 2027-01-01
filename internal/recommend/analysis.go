package recommend

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/inference"
	"github.com/jfroy/immich-skylight/internal/media"
	"github.com/jfroy/immich-skylight/internal/state"
)

// Errors that stop analysis without a content decision.
var (
	ErrCircuitOpen = errors.New("inference circuit open")
	ErrNoInference = errors.New("inference is not configured")
)

// Reasons for returning an asset or job to its queue.
const (
	deferSwap     = "deferred_swap"     // model pool loading, throttling or batch deadline
	deferCapacity = "deferred_capacity" // batch memory limit reached
	deferCircuit  = "deferred_circuit"  // analyzer outage: its breaker is open
	deferWindow   = "deferred_window"   // outside the analysis window
	deferPaused   = "deferred_paused"   // analysis is paused
)

// mediaOptions returns the shared preparation parameters.
func (s *Service) mediaOptions() media.Options {
	return media.Options{MaxEdge: s.rc.UploadMaxEdge, MaxPixels: s.rc.MaxDecodedPixels, MaxBytes: s.cfg.MaxUploadBytes, MinEdge: s.rc.MinEdge}
}

func (s *Service) renditionName() immich.Rendition {
	if s.rc.Rendition == "fullsize" {
		return immich.RenditionFullsize
	}
	return immich.RenditionPreview
}

// analysisLoop starts batches of queued analysis.
func (s *Service) analysisLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.analysisTick(ctx)
	}
}

// analysisTick starts one batch when enough work is ready (or the oldest
// item has waited long enough) inside the analysis window.
func (s *Service) analysisTick(ctx context.Context) int {
	inf := s.rc.Inference
	now := s.now()
	if s.paused(ctx, state.PauseAnalysis) || !config.InWindows(inf.AnalysisWindow, now) {
		return 0
	}
	if open, _, _ := s.openAnalyzer(now); open {
		return 0
	}
	size := max(1, inf.BatchSize)
	n, oldest, err := s.st.ReadyWorkStats(ctx, state.WorkAnalyze, now)
	if err != nil || n == 0 || (n < size && now.Sub(oldest) < inf.BatchDelay) {
		return 0
	}
	if !s.batchMu.TryLock() {
		return 0 // an analysis job's batch holds the model pool; retry next tick
	}
	defer s.batchMu.Unlock()
	lease := max(inf.BatchTimeout, 15*time.Minute)
	items, err := s.st.ClaimWork(ctx, state.WorkAnalyze, s.owner, size, lease, now)
	if err != nil || len(items) == 0 {
		return 0
	}
	bctx, cancel := context.WithTimeout(ctx, lease)
	defer cancel()
	ids := make([]string, len(items))
	for i, w := range items {
		ids[i] = w.AssetID
	}
	for i, out := range s.analyzeBatch(bctx, ids, analyzeOpts{}) {
		s.finishWork(ctx, items[i], out)
	}
	return len(items)
}

// analyzeOpts parameterizes one analysis.
type analyzeOpts struct {
	// force bypasses cached stage evidence (explicit reanalysis).
	force bool
	// parallel runs every stage regardless of earlier results (evaluation).
	parallel bool
	// record, when false, leaves asset decisions untouched (evaluation).
	noDecision bool
}

// analyzeOutcome is one analysis attempt's result.
type analyzeOutcome struct {
	Status  string // decision status, "" when no decision
	Reasons []string
	Stages  []inference.StageOutcome
	Retry   bool // retriable error
	// SwapDeferred: the model pool did not load in time, gateway throttling
	// outlasted the wait allowance, an analyzer's breaker is open, or the batch
	// deadline or memory limit was reached. Nothing was learned about the
	// asset; it returns to the queue.
	SwapDeferred bool
	DeferCode    string // one of the defer* codes
	Err          error
	Latency      time.Duration
	Digest       string
	Stale        bool
	Cached       bool
}

func (s *Service) finishWork(ctx context.Context, w state.Work, out analyzeOutcome) {
	now := s.now()
	switch {
	case out.SwapDeferred:
		next := now.Add(time.Minute)
		if out.DeferCode == deferCapacity {
			// The batch was full, nothing else: due now, batch delay included.
			next = now.Add(-s.rc.Inference.BatchDelay)
		}
		_ = s.st.DeferWork(ctx, w, cmp.Or(out.DeferCode, deferSwap), next, now)
	case out.Retry && w.Attempts <= s.rc.Inference.MaxRetries:
		_ = s.st.RetryWork(ctx, w, "pending", "analysis_error", now.Add(backoff(w.Attempts)), now)
	case out.Retry:
		// Persistent errors hold the asset for review; never a pass.
		_ = s.st.SetAssetStatus(ctx, w.AssetID, state.StatusHeldReview, []string{"analysis_failed"}, now)
		_ = s.st.RetryWork(ctx, w, "failed", "analysis_failed", now, now)
	default:
		_ = s.st.CompleteWork(ctx, w, now)
	}
}

// analyzeOne analyzes one asset as a batch of one.
func (s *Service) analyzeOne(ctx context.Context, assetID string, o analyzeOpts) analyzeOutcome {
	return s.analyzeBatch(ctx, []string{assetID}, o)[0]
}

// prepareItem downloads and prepares the sanitized rendition. Terminal
// decisions (too small, undecodable, cache hit) finish the item here.
func (s *Service) prepareItem(ctx context.Context, assetID string, o analyzeOpts) *batchItem {
	it := &batchItem{start: s.now()}
	finish := func(out analyzeOutcome) *batchItem {
		it.out, it.done = out, true
		return it
	}
	if !s.rc.Inference.Enabled() {
		return finish(analyzeOutcome{Err: ErrNoInference})
	}
	a, err := s.st.GetAsset(ctx, assetID)
	if err != nil {
		return finish(analyzeOutcome{Err: err})
	}
	it.asset = a
	if !a.Qualified {
		return finish(analyzeOutcome{}) // out of scope: nothing to decide
	}
	var out analyzeOutcome
	blob, err := s.im.Download(ctx, assetID, s.renditionName(), s.cfg.MaxUploadBytes)
	switch {
	case err != nil && ctx.Err() != nil:
		it.deferred = true // cut short by the batch deadline: retry later, no attempt burned
		return it
	case errors.Is(err, immich.ErrNotFound):
		// Deleted, or the preview is not generated yet (retry).
		if qualified, rerr := s.refreshAsset(ctx, assetID, s.currentGeneration(ctx)); rerr == nil && !qualified {
			return finish(analyzeOutcome{})
		}
		return finish(analyzeOutcome{Retry: true, Err: err})
	case errors.Is(err, immich.ErrTooLarge):
		return finish(s.decide(ctx, a, state.Decision{Status: state.StatusHeldReview, ReasonCodes: []string{"rendition_too_large"}}, o, out))
	case err != nil:
		return finish(analyzeOutcome{Retry: true, Err: err})
	}
	r, err := media.Prepare(blob.Data, s.mediaOptions())
	switch {
	case errors.Is(err, media.ErrTooSmall):
		return finish(s.decide(ctx, a, state.Decision{Status: state.StatusRejectedQuality, ReasonCodes: []string{"too_small"}}, o, out))
	case errors.Is(err, media.ErrTooLarge), errors.Is(err, media.ErrUnsupported):
		return finish(s.decide(ctx, a, state.Decision{Status: state.StatusHeldReview, ReasonCodes: []string{"undecodable"}}, o, out))
	case err != nil:
		return finish(analyzeOutcome{Retry: true, Err: err})
	}
	it.r = r
	it.out.Digest = r.Digest
	it.aggKey = hashJSON([]any{r.Digest, s.policy.DecisionHash()})
	if !o.force && !o.noDecision {
		if an, ok, _ := s.st.GetAnalysis(ctx, it.aggKey); ok {
			it.out.Cached = true
			return finish(s.decideFromAnalysis(ctx, a, an, r, o, it.out))
		}
	}
	return it
}

// finalizeItem fuses an item's stage outcomes and records the decision. The
// safety and content gates always apply before quality/engagement scoring.
func (s *Service) finalizeItem(ctx context.Context, it *batchItem, o analyzeOpts) analyzeOutcome {
	// The stages already finished: record the decision even if the batch
	// deadline has passed since.
	ctx = context.WithoutCancel(ctx)
	out := it.out
	out.Stages = it.outcomes
	fused := inference.Fuse(it.outcomes, s.manifest.Required())
	d, ok := s.policy.Decide(fused)
	if !ok {
		out.Retry, out.Err = true, fmt.Errorf("analysis error: %v", fused.Reasons)
		return out
	}
	obs, _ := json.Marshal(map[string]any{"fused": fused, "diagnostics": it.r.Diagnose()})
	if d.Status == state.StatusEligible || d.Status == state.StatusRejectedQuality || d.Status == state.StatusRejectedSafety || d.Status == state.StatusRejectedContent {
		// Holds are not cached as aggregate decisions: a later attempt may
		// resolve them (e.g. after an outage), per-stage evidence remains.
		_ = s.st.PutAnalysis(ctx, state.Analysis{Key: it.aggKey, AssetID: it.asset.ID, InputDigest: it.r.Digest, PolicyHash: s.policy.DecisionHash(),
			Decision: d.Status, ReasonCodes: d.ReasonCodes, Observation: string(obs), StageKeys: it.keys, CreatedAt: s.now()})
	}
	d.AnalysisKey, d.PerceptualHash = it.aggKey, it.r.PerceptualHash()
	return s.decide(ctx, it.asset, d, o, withRendition(out, it.r))
}

func withRendition(out analyzeOutcome, r *media.Rendition) analyzeOutcome {
	out.Digest = r.Digest
	return out
}

func (s *Service) decideFromAnalysis(ctx context.Context, a state.Asset, an state.Analysis, r *media.Rendition, o analyzeOpts, out analyzeOutcome) analyzeOutcome {
	var obs struct {
		Fused inference.Fused `json:"fused"`
	}
	if err := json.Unmarshal([]byte(an.Observation), &obs); err != nil {
		out.Retry, out.Err = true, err
		return out
	}
	d, ok := s.policy.Decide(obs.Fused)
	if !ok {
		out.Retry = true
		return out
	}
	d.AnalysisKey, d.PerceptualHash = an.Key, r.PerceptualHash()
	return s.decide(ctx, a, d, o, withRendition(out, r))
}

// decide records a decision fenced by the image revision observed before
// analysis. Only eligible decisions carry the approved digest.
func (s *Service) decide(ctx context.Context, a state.Asset, d state.Decision, o analyzeOpts, out analyzeOutcome) analyzeOutcome {
	out.Status, out.Reasons = d.Status, d.ReasonCodes
	if o.noDecision {
		return out
	}
	d.Policy = s.policy.DecisionHash()
	if d.Status == state.StatusEligible {
		d.RenditionDigest = out.Digest
	}
	ok, err := s.st.SetDecision(ctx, a.ID, a.ImageRevision, d, s.now())
	if err != nil {
		out.Retry, out.Err = true, err
		return out
	}
	if !ok {
		out.Stale = true // pixels or scope changed during analysis; newer work is queued
		return out
	}
	if d.Status == state.StatusEligible {
		_ = s.st.ClearRevocation(ctx, a.ID)
	}
	s.nudge()
	return out
}

// stage keys: identical input, preprocessing and analyzer versions only.
func (s *Service) guardKey(spec inference.StageSpec, digest string) string {
	return hashJSON([]any{"guard", digest, media.PreprocessVersion, spec.Model, spec.Instruct, spec.Signals, spec.TileEdge, spec.MaxViews})
}

func (s *Service) vlmKey(digest string) string {
	return hashJSON([]any{"vlm", digest, media.PreprocessVersion, s.vlm.AnalyzerID(), s.vlm.Model(), s.vlm.Revision(), inference.PromptVersion,
		inference.SchemaVersion, s.rc.Inference.VLMMaxEdge, s.rc.Inference.MaxViews})
}

func (s *Service) runGuard(ctx context.Context, spec inference.StageSpec, a state.Asset, r *media.Rendition, o analyzeOpts) (inference.StageOutcome, string, error) {
	so := inference.StageOutcome{Stage: spec.Name, Role: spec.Role, Kind: inference.KindPolicyClassifier, Category: inference.CategorySafety}
	key := s.guardKey(spec, r.Digest)
	if !o.force {
		if ev, ok, _ := s.st.GetStageEvidence(ctx, key); ok && ev.Result != string(inference.Errored) {
			so.Result, so.Reasons = inference.Result(ev.Result), ev.ReasonCodes
			return so, key, nil
		}
	}
	views, cov, err := r.Views(spec.TileEdge, spec.MaxViews)
	if err != nil {
		so.Result, so.Reasons = inference.Hold, []string{"incomplete_coverage"}
		s.storeEvidence(ctx, key, spec.Name, spec.Role, spec.AnalyzerID, spec.Revision, a.ID, r.Digest, so, map[string]any{"coverage": cov})
		return so, key, nil
	}
	if open, reason := s.guardCircuit.open(s.now()); open {
		return so, "", fmt.Errorf("%w: %s", ErrCircuitOpen, reason)
	}
	cctx, cancel := context.WithTimeout(ctx, spec.CallTimeout())
	defer cancel()
	start := s.now()
	res, err := s.guards[spec.Name].Classify(cctx, views, cov)
	so.Latency = s.now().Sub(start)
	if err != nil {
		if _, wait := inference.WaitFor(err); wait {
			return so, "", err // the batch runner waits and retries
		}
		if ctx.Err() != nil {
			return so, "", err // cut short by the batch deadline
		}
		hard := misconfigured(err)
		if hard {
			s.setDegraded("inference", "stage "+spec.Name+": "+err.Error())
		}
		so.Result, so.Reasons = inference.Errored, []string{"guard_error"}
		return so, "", s.guardCircuit.recordFailure(s.now(), err, hard)
	}
	s.guardCircuit.record(true, s.now(), "", false)
	so.Result, so.Reasons = res.Result, res.Reasons
	s.storeEvidence(ctx, key, spec.Name, spec.Role, spec.AnalyzerID, spec.Revision, a.ID, r.Digest, so,
		map[string]any{"signals": res.Signals, "coverage": cov, "requests": res.Requests})
	if so.Result == inference.Errored {
		return so, "", nil
	}
	return so, key, nil
}

func (s *Service) runVLM(ctx context.Context, spec inference.StageSpec, a state.Asset, r *media.Rendition, o analyzeOpts) (inference.StageOutcome, string, error) {
	so := inference.StageOutcome{Stage: spec.Name, Role: spec.Role, Kind: inference.KindVLM}
	key := s.vlmKey(r.Digest)
	if !o.force {
		if ev, ok, _ := s.st.GetStageEvidence(ctx, key); ok && ev.Result != string(inference.Errored) {
			var stored struct {
				Assessment *inference.Assessment `json:"assessment"`
			}
			if json.Unmarshal([]byte(ev.Evidence), &stored) == nil && (stored.Assessment != nil || ev.Result != string(inference.Pass)) {
				so.Result, so.Reasons, so.Assessment = inference.Result(ev.Result), ev.ReasonCodes, stored.Assessment
				so.Category = categoryOf(so)
				return so, key, nil
			}
		}
	}
	if open, reason := s.circuit.open(s.now()); open {
		return so, "", fmt.Errorf("%w: %s", ErrCircuitOpen, reason)
	}
	views, cov, err := r.Views(s.rc.Inference.VLMMaxEdge, s.rc.Inference.MaxViews)
	if err != nil {
		// Insufficient detail for the configured service: hold rather than
		// silently approve a downsampled image.
		so.Result, so.Reasons, so.Category = inference.Hold, []string{"insufficient_detail"}, inference.CategorySafety
		s.storeEvidence(ctx, key, spec.Name, spec.Role, s.vlm.AnalyzerID(), s.vlm.Model()+"@"+s.vlm.Revision(), a.ID, r.Digest, so, map[string]any{"coverage": cov})
		return so, key, nil
	}
	start := s.now()
	res, err := s.vlm.Assess(ctx, views, s.rc.Inference.MaxOutputTokens)
	so.Latency = s.now().Sub(start)
	if err != nil {
		if _, wait := inference.WaitFor(err); wait {
			return so, "", err // not a failure: pool loading or gateway throttling
		}
		if ctx.Err() != nil {
			return so, "", err // cut short by the deadline/shutdown: not a provider failure
		}
		hard := misconfigured(err)
		if hard {
			s.setDegraded("inference", "analyzer configuration/auth error: "+err.Error())
		}
		so.Result, so.Reasons = inference.Errored, []string{"vlm_error"}
		return so, "", s.circuit.recordFailure(s.now(), err, hard)
	}
	s.circuit.record(true, s.now(), "", false)
	s.setDegraded("inference", "")
	ev := map[string]any{"coverage": cov, "model": res.Model, "request_id": res.RequestID}
	switch {
	case res.Refused:
		so.Result, so.Reasons, so.Category = inference.Hold, []string{"model_refusal"}, inference.CategorySafety
	case res.Invalid != nil:
		so.Result, so.Reasons = inference.Errored, []string{"invalid_output"}
		s.storeEvidence(ctx, key, spec.Name, spec.Role, s.vlm.AnalyzerID(), s.vlm.Model()+"@"+s.vlm.Revision(), a.ID, r.Digest, so, ev)
		return so, "", nil
	default:
		so.Assessment = res.Assessment
		so.Result, so.Category, so.Reasons = inference.EvaluateVLM(res.Assessment)
		ev["assessment"] = res.Assessment
	}
	s.storeEvidence(ctx, key, spec.Name, spec.Role, s.vlm.AnalyzerID(), s.vlm.Model()+"@"+s.vlm.Revision(), a.ID, r.Digest, so, ev)
	return so, key, nil
}

// misconfigured reports an analyzer error that retrying cannot fix.
func misconfigured(err error) bool {
	var ce *inference.CallError
	return errors.As(err, &ce) && (ce.Code == "auth" || ce.Code == "config" || ce.Code == "http_4xx" || ce.Code == "model_mismatch")
}

func categoryOf(so inference.StageOutcome) string {
	if so.Assessment != nil {
		_, c, _ := inference.EvaluateVLM(so.Assessment)
		return c
	}
	return inference.CategorySafety
}

func (s *Service) storeEvidence(ctx context.Context, key, stage, role, analyzer, revision, assetID, digest string, so inference.StageOutcome, ev map[string]any) {
	ctx = context.WithoutCancel(ctx) // the observation is complete; keep it
	b, _ := json.Marshal(ev)
	_ = s.st.PutStageEvidence(ctx, state.StageEvidence{Key: key, AssetID: assetID, InputDigest: digest, Stage: stage, Role: role,
		AnalyzerID: analyzer, Revision: revision, Result: string(so.Result), ReasonCodes: so.Reasons, Evidence: string(b), CreatedAt: s.now()})
}
