package recommend

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/inference"
	"github.com/jfroy/immich-skylight/internal/state"
)

func (h *harness) seed(t *testing.T, marks ...int) []string {
	t.Helper()
	var ids []string
	for _, m := range marks {
		ids = append(ids, h.im.addAsset(h.clock.Now(), uint8(m), personA))
	}
	h.svc.checkImmich(h.ctx)
	h.svc.bindTags(h.ctx)
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	slices.Sort(ids)
	return ids
}

func TestBatchPhasesOrder(t *testing.T) {
	h, _, log := newCascadeHarness(t, nil)
	ids := h.seed(t, markGood, markGood+5, markNude, markGood-5)
	outs := h.svc.analyzeBatch(h.ctx, ids, analyzeOpts{})
	calls := log.snapshot()
	first := slices.Index(calls, "vlm")
	if first < 0 || slices.Contains(calls[first:], "guard") {
		t.Fatalf("guard calls must all precede VLM calls: %v", calls)
	}
	if n := len(calls) - first; n != 3 {
		t.Errorf("vlm calls = %d, want 3 (the rejected photo skips the VLM)", n)
	}
	var rejected int
	for _, o := range outs {
		if o.Status == state.StatusRejectedSafety {
			rejected++
		}
	}
	if rejected != 1 {
		t.Errorf("outcomes %+v", outs)
	}
}

func TestBatchMemoryLimitDefersRemainder(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		// A single rendition may exceed the budget, but no second one
		// should be retained in the same batch.
		c.Recommend.Inference.BatchMemoryBytes = 1
	})
	ids := h.seed(t, markGood, markGood+5, markGood-5)
	outs := h.svc.analyzeBatch(h.ctx, ids, analyzeOpts{})
	if outs[0].Status != state.StatusEligible || h.vlm.calls != 1 {
		t.Fatalf("first item should make progress: %+v, calls %d", outs[0], h.vlm.calls)
	}
	for _, out := range outs[1:] {
		if !out.SwapDeferred || out.DeferCode != "deferred_capacity" || out.Status != "" {
			t.Fatalf("remaining item must defer without decision: %+v", out)
		}
	}
}

func TestBatchParallelEvaluationRunsAllStages(t *testing.T) {
	h, _, log := newCascadeHarness(t, nil)
	ids := h.seed(t, markNude)
	outs := h.svc.analyzeBatch(h.ctx, ids, analyzeOpts{parallel: true, noDecision: true, force: true})
	if got := log.snapshot(); !slices.Equal(got, []string{"guard", "vlm"}) || len(outs[0].Stages) != 2 {
		t.Fatalf("parallel: calls %v stages %+v", got, outs[0].Stages)
	}
}

func TestBatchSwapWait(t *testing.T) {
	h, g, _ := newCascadeHarness(t, func(c *config.Config) { c.Recommend.Inference.SwapWait = 12 * time.Second })
	var slept []time.Duration
	h.svc.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); h.clock.Add(d); return nil }
	ids := h.seed(t, markGood, markGood+5)
	g.swaps = 2 // 5s + 5s within the 12s allowance
	outs := h.svc.analyzeBatch(h.ctx, ids, analyzeOpts{})
	if len(slept) != 2 || outs[0].SwapDeferred || outs[1].SwapDeferred || outs[0].Status != state.StatusEligible {
		t.Fatalf("slept %v outs %+v", slept, outs)
	}
	// Wait allowance exceeded: every remaining item defers without an attempt counted.
	h2, g2, _ := newCascadeHarness(t, func(c *config.Config) { c.Recommend.Inference.SwapWait = 7 * time.Second })
	h2.svc.sleep = func(_ context.Context, d time.Duration) error { h2.clock.Add(d); return nil }
	ids2 := h2.seed(t, markGood, markGood+5)
	g2.swaps = 100
	for _, o := range h2.svc.analyzeBatch(h2.ctx, ids2, analyzeOpts{}) {
		if !o.SwapDeferred || o.Status != "" {
			t.Fatalf("expected deferral: %+v", o)
		}
	}
}

func TestBatchGatewayThrottleWaits(t *testing.T) {
	h, g, _ := newCascadeHarness(t, func(c *config.Config) { c.Recommend.Inference.SwapWait = time.Minute })
	var slept []time.Duration
	h.svc.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); h.clock.Add(d); return nil }
	ids := h.seed(t, markGood)
	g.rateLimited = 1 // one 429 with Retry-After 3s
	outs := h.svc.analyzeBatch(h.ctx, ids, analyzeOpts{})
	if len(slept) != 1 || slept[0] != 3*time.Second || outs[0].Status != state.StatusEligible || outs[0].Retry {
		t.Fatalf("slept %v outs %+v", slept, outs)
	}
	if open, _ := h.svc.circuit.open(h.clock.Now()); open {
		t.Error("throttling tripped the circuit breaker")
	}
}

func TestBatchDeadlineDefers(t *testing.T) {
	h, _, _ := newCascadeHarness(t, nil)
	ids := h.seed(t, markGood, markGood+5)
	ctx, cancel := context.WithCancel(h.ctx)
	cancel() // deadline already passed
	for _, o := range h.svc.analyzeBatch(ctx, ids, analyzeOpts{}) {
		if !o.SwapDeferred || o.Retry || o.Status != "" {
			t.Fatalf("deadline must defer, not fail: %+v", o)
		}
	}
	// finishWork returns deferred items to pending without burning attempts.
	items, _ := h.st.ClaimWork(h.ctx, state.WorkAnalyze, "t", 10, time.Minute, h.clock.Now())
	for _, w := range items {
		h.svc.finishWork(h.ctx, w, analyzeOutcome{SwapDeferred: true})
	}
	again, _ := h.st.ClaimWork(h.ctx, state.WorkAnalyze, "t", 10, time.Minute, h.clock.Now().Add(2*time.Minute))
	for _, w := range again {
		if w.Attempts != 1 {
			t.Fatalf("attempt burned: %+v", w)
		}
	}
}

func TestAnalysisTickGating(t *testing.T) {
	h, _, _ := newCascadeHarness(t, func(c *config.Config) {
		c.Recommend.Inference.BatchSize = 3
		c.Recommend.Inference.BatchDelay = time.Hour
		c.Recommend.Inference.BatchTimeout = time.Hour
		c.Recommend.Inference.SwapWait = time.Minute
		ws, _ := config.ParseWindows("12:00-13:00Z") // harness clock starts 12:00Z
		c.Recommend.Inference.AnalysisWindow = ws
	})
	h.seed(t, markGood, markGood+5)
	h.clock.Add(5 * time.Minute) // past arrival debounce
	if n := h.svc.analysisTick(h.ctx); n != 0 {
		t.Fatalf("2 < batch size and younger than delay: processed %d", n)
	}
	h.clock.Add(50 * time.Minute) // 12:55Z: oldest waited ≥ 1h? no: 55m
	if n := h.svc.analysisTick(h.ctx); n != 0 {
		t.Fatalf("delay not reached: processed %d", n)
	}
	h.clock.Add(10 * time.Minute) // 13:05Z: delay reached but outside window
	if n := h.svc.analysisTick(h.ctx); n != 0 {
		t.Fatalf("outside window: processed %d", n)
	}
	h.clock.Add(23 * time.Hour) // 12:05Z next day
	if n := h.svc.analysisTick(h.ctx); n != 2 {
		t.Fatalf("in window, delay reached: processed %d", n)
	}
}

// A batch deadline that passes mid-phase must still record decisions for
// items whose stages all finished (including guard rejections), and defer
// the rest without burning attempts.
func TestBatchDeadlineMidPhaseKeepsFinishedDecisions(t *testing.T) {
	h, _, _ := newCascadeHarness(t, nil)
	ids := h.seed(t, markNude, markGood, markGood+5)
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	h.vlm.after = cancel // the deadline passes right after the first VLM call
	outs := h.svc.analyzeBatch(ctx, ids, analyzeOpts{})
	var decided, deferred int
	for i, o := range outs {
		switch {
		case o.SwapDeferred:
			deferred++
		case o.Status != "" && !o.Retry && o.Err == nil:
			decided++
			if got := h.status(t, ids[i]); got != o.Status {
				t.Errorf("%s: outcome %s but recorded %s", ids[i], o.Status, got)
			}
		default:
			t.Errorf("%s: finished work must be recorded, unfinished deferred: %+v", ids[i], o)
		}
	}
	if decided != 2 || deferred != 1 {
		t.Fatalf("decided %d deferred %d, want 2 (guard reject + first VLM) and 1", decided, deferred)
	}
}

// Once the breaker opens mid-batch, the remaining items learned nothing:
// they defer instead of burning attempts.
func TestBatchOpenCircuitDefers(t *testing.T) {
	h, _, _ := newCascadeHarness(t, nil)
	ids := h.seed(t, markGood, markGood+5)
	h.svc.circuit.record(false, h.clock.Now(), "test outage", true)
	for _, o := range h.svc.analyzeBatch(h.ctx, ids, analyzeOpts{}) {
		if !o.SwapDeferred || o.Retry {
			t.Fatalf("open circuit must defer, not fail: %+v", o)
		}
	}
}

// The router holds each request (up to its swap budget) before answering
// 503: that time counts against INFERENCE_SWAP_WAIT, not just our sleeps.
func TestBatchSwapWaitCountsRouterHolds(t *testing.T) {
	h, g, _ := newCascadeHarness(t, func(c *config.Config) { c.Recommend.Inference.SwapWait = time.Minute })
	h.svc.sleep = func(_ context.Context, d time.Duration) error { h.clock.Add(d); return nil }
	ids := h.seed(t, markGood)
	g.swaps = 100
	g.hold = func() { h.clock.Add(5 * time.Minute) } // a model that never loads
	outs := h.svc.analyzeBatch(h.ctx, ids, analyzeOpts{})
	if !outs[0].SwapDeferred {
		t.Fatalf("expected deferral: %+v", outs[0])
	}
	if g.calls > 2 {
		t.Fatalf("%d held calls: the 1m allowance ignored %v of router holds", g.calls, time.Duration(g.calls)*5*time.Minute)
	}
}

// A phase in which nothing makes progress (the pool never loads) and a
// router that refuses the model are both visible as degraded status.
func TestStalledOrMisroutedPhaseDegrades(t *testing.T) {
	h, g, _ := newCascadeHarness(t, func(c *config.Config) { c.Recommend.Inference.SwapWait = time.Minute })
	h.svc.sleep = func(_ context.Context, d time.Duration) error { h.clock.Add(d); return nil }
	ids := h.seed(t, markGood)
	g.swaps = 100
	g.hold = func() { h.clock.Add(5 * time.Minute) }
	h.svc.analyzeBatch(h.ctx, ids, analyzeOpts{})
	h.svc.mu.Lock()
	reason := h.svc.degraded["inference_wait"]
	h.svc.mu.Unlock()
	if reason == "" {
		t.Fatal("a fully deferred phase must mark inference_wait degraded")
	}
	// Progress clears it.
	g.swaps, g.hold = 0, nil
	h.svc.analyzeBatch(h.ctx, ids, analyzeOpts{force: true})
	h.svc.mu.Lock()
	reason = h.svc.degraded["inference_wait"]
	h.svc.mu.Unlock()
	if reason != "" {
		t.Fatalf("progress must clear inference_wait: %q", reason)
	}
	// A router refusal (configuration) degrades inference.
	g.err = &inference.CallError{Code: "config", Err: errors.New("router: no rule matched")}
	h.svc.analyzeBatch(h.ctx, ids, analyzeOpts{force: true})
	h.svc.mu.Lock()
	reason = h.svc.degraded["inference"]
	h.svc.mu.Unlock()
	if reason == "" {
		t.Fatal("a guard configuration error must mark inference degraded")
	}
}
