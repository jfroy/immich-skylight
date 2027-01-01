package recommend

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jfroy/immich-skylight/internal/inference"
	"github.com/jfroy/immich-skylight/internal/media"
	"github.com/jfroy/immich-skylight/internal/state"
)

// batchItem is one asset moving through the phases of a batch. Stage
// outcomes stay in memory, so a later phase never re-runs an earlier one.
type batchItem struct {
	asset     state.Asset
	r         *media.Rendition
	aggKey    string
	out       analyzeOutcome
	outcomes  []inference.StageOutcome
	keys      []string
	start     time.Time
	blocked   bool // a required stage did not pass
	done      bool // decided without (further) stages
	deferred  bool // wait allowance or batch deadline exhausted
	deferCode string
}

func (it *batchItem) active() bool { return !it.done && !it.deferred }

// waitAllowance bounds how long one phase may go without progress while the
// model pool loads its model or gateway throttling clears. It measures wall
// time from the start of the first call that was told to wait, so time the
// router held a request before answering 503 counts, and concurrent workers
// share one clock instead of each draining a budget. Any completed call
// (progress) ends the streak.
type waitAllowance struct {
	mu     sync.Mutex
	limit  time.Duration
	since  time.Time     // start of the current no-progress streak; zero when none
	waited time.Duration // total no-progress wall time (metrics)
	out    bool
	moved  bool // at least one call completed in this phase
}

// wait reports whether a worker whose call started at callStart and was
// told to wait at now may keep waiting.
func (b *waitAllowance) wait(callStart, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.out {
		return false
	}
	if b.since.IsZero() || callStart.Before(b.since) {
		b.since = callStart
	}
	if now.Sub(b.since) >= b.limit {
		b.out = true
		b.waited += now.Sub(b.since)
		return false
	}
	return true
}

// progress ends the current no-progress streak.
func (b *waitAllowance) progress(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.moved = true
	if !b.since.IsZero() && !b.out {
		b.waited += now.Sub(b.since)
		b.since = time.Time{}
	}
}

func (b *waitAllowance) exhausted() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.out }

func (b *waitAllowance) total() time.Duration { b.mu.Lock(); defer b.mu.Unlock(); return b.waited }

func (b *waitAllowance) stalled() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.out && !b.moved }

func (b *waitAllowance) progressed() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.moved }

// analyzeBatch prepares every asset, runs the manifest's phases (one
// backend model per phase) across all of them, then finalizes each.
func (s *Service) analyzeBatch(ctx context.Context, ids []string, o analyzeOpts) []analyzeOutcome {
	items := make([]*batchItem, len(ids))
	budget := s.rc.Inference.BatchMemoryBytes
	if budget <= 0 {
		budget = 128 << 20
	}
	var retained int64
	full, start := false, s.now()
	for i, id := range ids {
		if full {
			items[i] = &batchItem{deferred: true, deferCode: deferCapacity, start: s.now()}
			continue
		}
		if ctx.Err() != nil {
			items[i] = &batchItem{deferred: true, start: s.now()}
			continue
		}
		items[i] = s.prepareItem(ctx, id, o)
		it := items[i]
		if it.done {
			it.r = nil // cache hits/terminal decisions do not need pixel storage
			continue
		}
		if it.r != nil {
			// Permit one oversized item to make progress: one rendition is
			// independently bounded by upload dimensions and decoded pixels.
			// The budget otherwise bounds all retained batch pixels/bytes.
			if retained > 0 && it.r.MemoryBytes() > budget-retained {
				it.r = nil
				it.deferred, it.deferCode, full = true, deferCapacity, true
				continue
			}
			retained += it.r.MemoryBytes()
			full = retained >= budget
		}
	}
	if s.metrics != nil {
		s.metrics.RecommendBatch("prepare", len(items), s.now().Sub(start), 0, countDeferred(items))
	}
	for _, phase := range s.manifest.Phases() {
		s.runPhase(ctx, phase, items, o)
	}
	outs := make([]analyzeOutcome, len(items))
	for i, it := range items {
		switch {
		case it.deferred:
			outs[i] = analyzeOutcome{SwapDeferred: true, DeferCode: it.deferCode, Latency: s.now().Sub(it.start)}
		case it.done:
			outs[i] = it.out
			outs[i].Latency = s.now().Sub(it.start)
		default:
			outs[i] = s.finalizeItem(ctx, it, o)
		}
		it.r = nil
	}
	return outs
}

func (s *Service) runPhase(ctx context.Context, phase []inference.StageSpec, items []*batchItem, o analyzeOpts) {
	start := s.now()
	waits := &waitAllowance{limit: s.rc.Inference.SwapWait}
	work := make(chan *batchItem)
	var wg sync.WaitGroup
	for range max(1, s.rc.Inference.Concurrency) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range work {
				for _, spec := range phase {
					if !it.active() {
						break
					}
					s.runItemStage(ctx, spec, it, o, waits)
				}
			}
		}()
	}
	var n int
	before := countDeferred(items)
	for _, it := range items {
		if it.active() {
			n++
			work <- it
		}
	}
	close(work)
	wg.Wait()
	switch {
	case waits.stalled():
		s.setDegraded("inference_wait", "stage "+phase[0].Name+": no progress within INFERENCE_SWAP_WAIT (model pool not loading or gateway throttling); analysis deferred")
	case waits.progressed():
		s.setDegraded("inference_wait", "")
	}
	if s.metrics != nil && n > 0 {
		s.metrics.RecommendBatch(phase[0].Name, n, s.now().Sub(start), waits.total(), countDeferred(items)-before)
	}
}

func countDeferred(items []*batchItem) int {
	n := 0
	for _, it := range items {
		if it.deferred {
			n++
		}
	}
	return n
}

// runItemStage runs one stage for one item, waiting out model swaps within
// the phase's wait allowance. A deadline or an exhausted allowance defers the item.
func (s *Service) runItemStage(ctx context.Context, spec inference.StageSpec, it *batchItem, o analyzeOpts, waits *waitAllowance) {
	if spec.Kind == inference.KindVLM && it.blocked && !o.parallel {
		// Unknown/held/rejected local safety never goes to the VLM.
		it.outcomes = append(it.outcomes, inference.StageOutcome{Stage: spec.Name, Role: spec.Role, Kind: inference.KindVLM, Skipped: true, Result: inference.Hold})
		return
	}
	for {
		if ctx.Err() != nil || waits.exhausted() {
			it.deferred = true
			return
		}
		var so inference.StageOutcome
		var key string
		var err error
		callStart := s.now()
		if spec.Kind == inference.KindVLM {
			so, key, err = s.runVLM(ctx, spec, it.asset, it.r, o)
		} else {
			so, key, err = s.runGuard(ctx, spec, it.asset, it.r, o)
		}
		if wait, ok := inference.WaitFor(err); ok {
			wait = min(max(wait, time.Second), time.Minute)
			if !waits.wait(callStart, s.now()) || s.sleep(ctx, wait) != nil {
				it.deferred = true
				return
			}
			continue
		}
		if err != nil && (ctx.Err() != nil || errors.Is(err, ErrCircuitOpen)) {
			// Cut short by the batch deadline, or not attempted because the
			// breaker is open: nothing was learned about the asset. A call
			// that completed before the deadline keeps its outcome.
			it.deferred = true
			if ctx.Err() == nil {
				it.deferCode = deferCircuit
			}
			if s.metrics != nil && so.Result == inference.Errored {
				s.metrics.RecommendInference(spec.Name, string(so.Result), so.Latency)
			}
			return
		}
		waits.progress(s.now())
		it.outcomes = append(it.outcomes, so)
		if key != "" {
			it.keys = append(it.keys, key)
		}
		if so.Role == inference.RoleRequired && so.Result != inference.Pass {
			it.blocked = true
		}
		if s.metrics != nil {
			s.metrics.RecommendInference(so.Stage, string(so.Result), so.Latency)
		}
		return
	}
}
