package recommend

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/media"
	"github.com/jfroy/immich-skylight/internal/state"
)

// restart builds a second service on the same state, as a new process with a
// changed configuration would.
func (h *harness) restart(t *testing.T, mut func(*config.Recommend)) {
	t.Helper()
	mut(h.cfg.Recommend)
	svc, err := New(Options{Config: h.cfg, State: h.st, Immich: h.im, VLM: h.vlm, Manifest: h.svc.manifest, Now: h.clock.Now, Logger: h.svc.log})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.recover(h.ctx); err != nil {
		t.Fatal(err)
	}
	svc.ready.Store(true)
	h.svc = svc
}

// Raising the quality bar applies to photos that are already eligible, from
// cached observations and without waiting for a scan.
func TestScoringPolicyChangeRescoresEligible(t *testing.T) {
	h := newHarness(t, nil)
	ids := h.seed(t, markGood, markGood+5)
	h.analyzeAll(t)
	calls := h.vlm.calls
	h.restart(t, func(r *config.Recommend) { r.MinQuality = 0.99 })
	if got := h.status(t, ids[0]); got != state.StatusEligible {
		t.Fatalf("a scoring change withdrew the approval before rescoring: %s", got)
	}
	h.analyzeAll(t)
	for _, id := range ids {
		if got := h.status(t, id); got != state.StatusRejectedQuality {
			t.Errorf("%s after raising RECOMMEND_MIN_QUALITY: %s", id, got)
		}
	}
	if h.vlm.calls != calls {
		t.Errorf("rescoring made %d model calls, want 0", h.vlm.calls-calls)
	}
}

// A new analysis identity withdraws approvals and queues every photo again,
// including those held because the old analyzer kept failing.
func TestAnalyzerChangeRequeuesDecisions(t *testing.T) {
	h := newHarness(t, nil)
	ids := h.seed(t, markGood, markGood+5)
	good, failed := ids[0], ids[1]
	h.svc.finishWork(h.ctx, h.claim(t, good), h.svc.analyzeOne(h.ctx, good, analyzeOpts{}))
	w := h.claim(t, failed)
	w.Attempts = 99
	h.svc.finishWork(h.ctx, w, analyzeOutcome{Retry: true})
	if got := h.status(t, failed); got != state.StatusHeldReview {
		t.Fatalf("setup: %s", got)
	}
	h.restart(t, func(r *config.Recommend) { r.Inference.VLMMaxEdge = 200 })
	for _, id := range ids {
		if got := h.status(t, id); got != state.StatusPendingAnalysis {
			t.Errorf("%s: %s", id, got)
		}
	}
	h.analyzeAll(t)
	for _, id := range ids {
		if got := h.status(t, id); got != state.StatusEligible {
			t.Errorf("%s was not reanalyzed: %s", id, got)
		}
	}
}

// claim leases one asset's analysis.
func (h *harness) claim(t *testing.T, id string) state.Work {
	t.Helper()
	w, ok, err := h.st.LeaseAsset(h.ctx, id, state.WorkAnalyze, "test", time.Minute, h.clock.Now())
	if err != nil || !ok {
		t.Fatalf("lease: %v %v", ok, err)
	}
	return w
}

// The planner groups near-duplicates by perceptual hash, so decisions must
// carry one, whether fresh or from a cached analysis.
func TestDecisionRecordsPerceptualHash(t *testing.T) {
	h := newHarness(t, nil)
	id := h.seed(t, markGood)[0]
	r, err := media.Prepare(h.im.images[id], h.svc.mediaOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, cached := range []bool{false, true} {
		if out := h.svc.analyzeOne(h.ctx, id, analyzeOpts{}); out.Cached != cached {
			t.Fatalf("cached = %v, want %v", out.Cached, cached)
		}
		if a, _ := h.st.GetAsset(h.ctx, id); a.PerceptualHash != r.PerceptualHash() {
			t.Errorf("cached=%v: perceptual hash %q, want %q", cached, a.PerceptualHash, r.PerceptualHash())
		}
	}
}

// A sustained outage of either analyzer opens its breaker. Photos that meet
// an open breaker go back to the queue and are never parked for review.
func TestAnalyzerOutageDoesNotParkPhotos(t *testing.T) {
	for _, stage := range []string{"guard", "vlm"} {
		t.Run(stage, func(t *testing.T) {
			h, g, _ := newCascadeHarness(t, func(c *config.Config) { c.Recommend.Inference.BatchSize = 20 })
			ids := h.seed(t, 190, 192, 194, 196, 198, 200, 202, 204)
			outage := errors.New("connection refused")
			if stage == "guard" {
				g.err = outage
			} else {
				h.vlm.err = outage
			}
			for range 12 { // an hour of outage
				h.svc.analysisTick(h.ctx)
				h.clock.Add(6 * time.Minute)
			}
			g.err, h.vlm.err = nil, nil
			for range 12 {
				h.clock.Add(6 * time.Minute)
				h.svc.analysisTick(h.ctx)
			}
			for _, id := range ids {
				if got := h.status(t, id); got != state.StatusEligible {
					t.Errorf("%s after the outage: %s", id, got)
				}
			}
		})
	}
}

func TestInferenceMetricsCountEachStageOnce(t *testing.T) {
	h, _, _ := newCascadeHarness(t, nil)
	m := &fakeMetrics{}
	h.svc.metrics = m
	id := h.seed(t, markGood)[0]
	now := h.svc.now
	h.svc.now = func() time.Time { h.clock.Add(time.Millisecond); return now() }
	h.svc.analyzeOne(h.ctx, id, analyzeOpts{})
	if want := []string{"guard/pass", "vlm/pass"}; !slices.Equal(m.inference, want) || m.timed != 2 {
		t.Errorf("observations %v (%d timed), want %v timed", m.inference, m.timed, want)
	}
}

func TestBatchMetricsAttributeDeferralToItsPhase(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Recommend.Inference.BatchMemoryBytes = 1 })
	m := &fakeMetrics{}
	h.svc.metrics = m
	h.svc.analyzeBatch(h.ctx, h.seed(t, markGood, markGood+5, markGood-5), analyzeOpts{})
	if m.deferred["prepare"] != 2 || m.deferred["vlm"] != 0 {
		t.Errorf("deferred by phase = %v, want prepare:2 vlm:0", m.deferred)
	}
}

// Photos put back for lack of memory are due at once, not after another
// INFERENCE_BATCH_DELAY.
func TestCapacityDeferralContinuesImmediately(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.Recommend.Inference.BatchMemoryBytes = 1
		c.Recommend.Inference.BatchSize = 3
		c.Recommend.Inference.BatchDelay = time.Hour
	})
	h.seed(t, markGood, markGood+5, markGood-5)
	for range 3 {
		h.svc.analysisTick(h.ctx)
	}
	if h.vlm.calls != 3 {
		t.Errorf("analyzed %d of 3 photos in three consecutive ticks", h.vlm.calls)
	}
}

func TestAnalysisJobHonorsPause(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(t, markGood)
	if err := h.st.SetPaused(h.ctx, []string{state.PauseAnalysis}, true, "gpu busy", "op", h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	an := h.submit(t, JobAnalysis, "an-p", AnalysisRequest{Purpose: "analysis", Statuses: []string{state.StatusPendingAnalysis}, MaxAssets: 10})
	h.runJobs(t)
	op, _ := h.st.GetOperation(h.ctx, an.ID)
	if op.Status != state.OpDeferred || op.ErrorCode != "deferred_paused" || h.vlm.calls != 0 {
		t.Fatalf("paused: %s %s, %d model calls", op.Status, op.ErrorCode, h.vlm.calls)
	}
	if err := h.st.SetPaused(h.ctx, []string{state.PauseAnalysis}, false, "", "op", h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	h.clock.Add(5 * time.Minute)
	h.runJobs(t)
	if op, _ = h.st.GetOperation(h.ctx, an.ID); op.Status != state.OpSucceeded {
		t.Fatalf("resumed: %s %s", op.Status, op.ErrorCode)
	}
}

// A long analysis job must not hold up plans, adoptions or scans.
func TestAnalysisJobDoesNotBlockOtherJobs(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(t, markGood)
	started, release := make(chan struct{}), make(chan struct{})
	h.vlm.after = func() { close(started); <-release }
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	h.submit(t, JobAnalysis, "an-l", AnalysisRequest{Purpose: "analysis", Statuses: []string{state.StatusPendingAnalysis}, MaxAssets: 10})
	go func() { defer close(done); h.svc.runJobLanes(ctx) }()
	defer func() { cancel(); <-done }()
	defer close(release)
	<-started
	plan := h.submit(t, JobPlan, "plan-l", PlanRequest{Kind: "auto"})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if op, _ := h.st.GetOperation(h.ctx, plan.ID); op.Status != state.OpAccepted && op.Status != state.OpRunning {
			return
		}
	}
	t.Error("plan job waited for the analysis job")
}
