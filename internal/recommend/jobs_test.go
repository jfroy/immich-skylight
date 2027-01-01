package recommend

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/state"
)

var asyncKinds = slices.Concat(jobLanes...)

func (h *harness) runJobs(t *testing.T) {
	t.Helper()
	for range 10 {
		op, err := h.st.ClaimOperation(h.ctx, asyncKinds, "test", time.Minute, h.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		if op == nil {
			return
		}
		h.svc.execute(h.ctx, *op)
	}
}

func (h *harness) submit(t *testing.T, kind, key string, body any) state.Operation {
	t.Helper()
	op, _, err := h.svc.Submit(h.ctx, Submission{Kind: kind, Principal: "operator", Route: kind, IdempotencyKey: key, Body: body})
	if err != nil {
		t.Fatalf("submit %s: %v", kind, err)
	}
	return op
}

func TestJobRunnerFlow(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Recommend.TargetCount = 2 })
	for i := range 4 {
		h.im.addAsset(h.clock.Now(), uint8(markGood-10+i*5), personA)
	}
	h.svc.checkImmich(h.ctx)
	h.svc.bindTags(h.ctx)

	scan := h.submit(t, JobScan, "scan-1", ScanRequest{Kind: "full"})
	h.runJobs(t)
	op, _ := h.st.GetOperation(h.ctx, scan.ID)
	if op.Status != state.OpSucceeded || op.Attempts != 1 {
		t.Fatalf("scan job: %+v", op)
	}
	var sres struct {
		Scan ScanResult `json:"scan"`
	}
	_ = json.Unmarshal(op.Result, &sres)
	if sres.Scan.Seen != 4 || h.im.memberCount("Skylight/Candidates") != 4 {
		t.Fatalf("scan result %+v", sres)
	}

	// Analysis job: bounded and checkpointed.
	an := h.submit(t, JobAnalysis, "an-1", AnalysisRequest{Purpose: "analysis", Statuses: []string{state.StatusPendingAnalysis}, MaxAssets: 10})
	h.runJobs(t)
	op, _ = h.st.GetOperation(h.ctx, an.ID)
	var ares AnalysisJobResult
	_ = json.Unmarshal(op.Result, &ares)
	if op.Status != state.OpSucceeded || ares.Analyzed != 4 || ares.ByStatus[state.StatusEligible] != 4 {
		t.Fatalf("analysis job: %s %+v", op.Status, ares)
	}

	// Plan preview then apply through jobs; replay returns the same job.
	pj := h.submit(t, JobPlan, "plan-1", PlanRequest{Kind: "auto"})
	h.runJobs(t)
	op, _ = h.st.GetOperation(h.ctx, pj.ID)
	var pres struct {
		PlanID string `json:"plan_id"`
		ETag   string `json:"etag"`
	}
	_ = json.Unmarshal(op.Result, &pres)
	if pres.PlanID == "" {
		t.Fatalf("plan job: %+v", op)
	}
	if _, _, err := h.svc.Submit(h.ctx, Submission{Kind: JobPlanApply, Principal: "operator", Route: "apply", IdempotencyKey: "ap-1",
		Body: ApplyRequest{PlanID: pres.PlanID, IfMatch: `"stale.0"`}}); err == nil {
		t.Fatal("stale If-Match admitted")
	}
	ap := h.submit(t, JobPlanApply, "ap-2", ApplyRequest{PlanID: pres.PlanID, IfMatch: pres.ETag})
	again := h.submit(t, JobPlanApply, "ap-2", ApplyRequest{PlanID: pres.PlanID, IfMatch: pres.ETag})
	if again.ID != ap.ID {
		t.Fatal("replay created a second apply job")
	}
	h.runJobs(t)
	op, _ = h.st.GetOperation(h.ctx, ap.ID)
	if op.Status != state.OpSucceeded || h.im.memberCount("Skylight/Publish") != 2 {
		t.Fatalf("apply job: %+v members=%d", op, h.im.memberCount("Skylight/Publish"))
	}

	// Cancellation of a queued job; a restart-interrupted job resumes.
	queued := h.submit(t, JobScan, "scan-c", ScanRequest{Kind: "full"})
	c, _, err := h.svc.Submit(h.ctx, Submission{Kind: JobCancel, Principal: "operator", Route: "cancel", IdempotencyKey: "c-1", Body: CancelRequest{JobID: queued.ID}})
	if err != nil || c.Status != state.OpSucceeded {
		t.Fatalf("cancel: %+v %v", c, err)
	}
	if op, _ := h.st.GetOperation(h.ctx, queued.ID); op.Status != state.OpCanceled {
		t.Fatalf("canceled job status %s", op.Status)
	}
	resumed := h.submit(t, JobScan, "scan-r", ScanRequest{Kind: "full"})
	claimed, _ := h.st.ClaimOperation(h.ctx, asyncKinds, "crashed-worker", time.Minute, h.clock.Now())
	if claimed == nil || claimed.ID != resumed.ID {
		t.Fatal("claim")
	}
	h.clock.Add(5 * time.Minute) // lease expires: the job resumes elsewhere
	h.runJobs(t)
	op, _ = h.st.GetOperation(h.ctx, resumed.ID)
	if op.Status != state.OpSucceeded || op.Attempts != 2 {
		t.Fatalf("resumed scan: %+v", op)
	}
}

func TestAnalysisJobWindowDefers(t *testing.T) {
	h, _, _ := newCascadeHarness(t, func(c *config.Config) {
		ws, _ := config.ParseWindows("15:00-16:00Z")
		c.Recommend.Inference.AnalysisWindow = ws
		c.Recommend.Inference.BatchSize = 2
	})
	h.seed(t, markGood, markGood+5, markGood-5)
	an := h.submit(t, JobAnalysis, "an-w", AnalysisRequest{Purpose: "analysis", Statuses: []string{state.StatusPendingAnalysis}, MaxAssets: 10})
	h.runJobs(t)
	op, _ := h.st.GetOperation(h.ctx, an.ID)
	if op.Status != state.OpDeferred || op.ErrorCode != "deferred_window" {
		t.Fatalf("job outside window: %s %s", op.Status, op.ErrorCode)
	}
	h.clock.Add(3 * time.Hour) // 15:00Z
	h.runJobs(t)
	op, _ = h.st.GetOperation(h.ctx, an.ID)
	var res AnalysisJobResult
	_ = json.Unmarshal(op.Result, &res)
	if op.Status != state.OpSucceeded || res.Analyzed != 3 {
		t.Fatalf("job in window: %s %+v", op.Status, res)
	}
}

// A background batch must not start while an analysis job's batch holds the
// model pool (the pool would swap back and forth between phases).
func TestBackgroundBatchYieldsToAnalysisJob(t *testing.T) {
	h, _, _ := newCascadeHarness(t, func(c *config.Config) {
		c.Recommend.Inference.BatchSize = 10
		c.Recommend.Inference.BatchDelay = 0
	})
	h.seed(t, markGood, markGood+5, markGood-5)
	h.clock.Add(5 * time.Minute)
	ran, background := false, -1
	h.vlm.after = func() {
		if !ran {
			ran = true
			background = h.svc.analysisTick(h.ctx)
		}
	}
	h.submit(t, JobAnalysis, "an-x", AnalysisRequest{Purpose: "analysis", Statuses: []string{state.StatusPendingAnalysis}, MaxAssets: 1})
	h.runJobs(t)
	if !ran || background != 0 {
		t.Fatalf("background tick during a job batch processed %d items (ran=%v), want 0", background, ran)
	}
}

// When a chunk defers because the pool will not load, the job stops there
// (and resumes later) instead of spending an allowance on every chunk.
func TestAnalysisJobStopsAtFirstSwapDeferral(t *testing.T) {
	h, g, _ := newCascadeHarness(t, func(c *config.Config) {
		c.Recommend.Inference.BatchSize = 1
		c.Recommend.Inference.SwapWait = time.Minute
	})
	h.svc.sleep = func(_ context.Context, d time.Duration) error { h.clock.Add(d); return nil }
	h.seed(t, markGood, markGood+5, markGood-5)
	g.swaps = 1000
	g.hold = func() { h.clock.Add(5 * time.Minute) }
	an := h.submit(t, JobAnalysis, "an-s", AnalysisRequest{Purpose: "analysis", Statuses: []string{state.StatusPendingAnalysis}, MaxAssets: 10})
	claimed, _ := h.st.ClaimOperation(h.ctx, asyncKinds, "test", time.Minute, h.clock.Now())
	h.svc.execute(h.ctx, *claimed)
	op, _ := h.st.GetOperation(h.ctx, an.ID)
	if op.Status != state.OpDeferred || op.ErrorCode != "deferred_swap" {
		t.Fatalf("job: %s %s", op.Status, op.ErrorCode)
	}
	if g.calls > 1 {
		t.Fatalf("%d guard calls: the job kept trying further chunks after the first deferral", g.calls)
	}
}
