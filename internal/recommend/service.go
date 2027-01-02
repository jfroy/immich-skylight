package recommend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/inference"
	"github.com/jfroy/immich-skylight/internal/managed"
	"github.com/jfroy/immich-skylight/internal/media"
	"github.com/jfroy/immich-skylight/internal/state"
)

// Immich is the subset of the Immich client the recommender uses
// (consumer-owned so tests can substitute a fake).
type Immich interface {
	Version(ctx context.Context) (immich.ServerVersion, error)
	People(ctx context.Context, page, size int, withHidden bool) (immich.PeoplePage, error)
	Person(ctx context.Context, id string) (immich.Person, error)
	SearchPage(ctx context.Context, q immich.Query, cursor string) (immich.Page, error)
	AssetInfo(ctx context.Context, id string) (immich.Asset, error)
	Download(ctx context.Context, id string, r immich.Rendition, limit int64) (*immich.Blob, error)
	Tags(ctx context.Context) ([]immich.Tag, error)
	UpsertTags(ctx context.Context, paths []string) ([]immich.Tag, error)
	TagAssets(ctx context.Context, tagID string, ids []string, add bool) ([]immich.BulkResult, error)
	TagMembers(ctx context.Context, tagID string) (map[string]bool, error)
}

// GuardClient runs one policy-classifier stage.
type GuardClient interface {
	Spec() inference.StageSpec
	Classify(ctx context.Context, views []media.View, cov media.Coverage) (inference.GuardOutcome, error)
}

// Metrics is the recommender's telemetry sink (low-cardinality only).
type Metrics interface {
	RecommendCandidates(byStatus map[string]int, qualified int)
	RecommendSelection(target, desired, observed, shortfall int)
	RecommendTagDrift(role string, missing, unexpected int)
	RecommendInference(stage, result string, d time.Duration)
	RecommendBatch(phase string, items int, d, swapWait time.Duration, deferred int)
	RecommendQueue(pendingIngest, pendingAnalysis int, oldestAge time.Duration)
	RecommendJob(kind, status string)
	RecommendScan(kind, result string)
}

// Options configures New.
type Options struct {
	Config   *config.Config
	State    *state.State
	Immich   Immich
	VLM      inference.VLM
	Guards   []GuardClient
	Manifest *inference.Manifest
	Logger   *slog.Logger
	Metrics  Metrics
	Now      func() time.Time
	Version  string
	// Sleep waits out model swaps and throttling (tests substitute a fake clock).
	Sleep func(ctx context.Context, d time.Duration) error
	// ImmichURL builds candidate links for operators.
	ImmichURL string
}

// Service is the recommender daemon component.
type Service struct {
	cfg       *config.Config
	rc        *config.Recommend
	st        *state.State
	im        Immich
	vlm       inference.VLM
	guards    map[string]GuardClient
	manifest  *inference.Manifest
	policy    Policy
	log       *slog.Logger
	metrics   Metrics
	now       func() time.Time
	sleep     func(ctx context.Context, d time.Duration) error
	version   string
	immichURL string
	owner     string

	sync atomic.Pointer[syncHolder]

	projMu sync.Mutex // serializes plan apply, projection and automatic publication
	scanMu sync.Mutex // one scan at a time
	// batchMu serializes analysis batches (background and jobs) so the
	// shared model pool runs one phase sequence at a time.
	batchMu sync.Mutex

	// Each analyzer kind has its own breaker: one that works must not hide an
	// outage of the other.
	circuit, guardCircuit circuit

	mu       sync.Mutex
	degraded map[string]string // component -> reason
	ready    atomic.Bool

	wake     chan struct{} // projection/reflection nudge
	webhooks *tokenBucket
}

type syncHolder struct{ o managed.SyncObserver }

// New validates wiring. It performs no network calls and no writes, so the
// control plane can start while dependencies are unavailable.
func New(o Options) (*Service, error) {
	if o.Config == nil || o.Config.Recommend == nil {
		return nil, errors.New("recommend: RECOMMEND_ENABLED is not set")
	}
	rc := o.Config.Recommend
	if rc.Inference.Enabled() {
		if o.VLM == nil || o.Manifest == nil {
			return nil, errors.New("recommend: inference is enabled but the VLM or manifest is missing")
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Sleep == nil {
		o.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	s := &Service{
		cfg: o.Config, rc: rc, st: o.State, im: o.Immich, vlm: o.VLM, manifest: o.Manifest,
		policy: NewPolicy(rc, o.Manifest), log: o.Logger.With("component", "recommend"), metrics: o.Metrics,
		now: o.Now, sleep: o.Sleep, version: o.Version, immichURL: strings.TrimRight(o.ImmichURL, "/"),
		owner:    "recommend-" + state.NewID()[:8],
		degraded: map[string]string{}, wake: make(chan struct{}, 1),
		guards:   map[string]GuardClient{},
		webhooks: newTokenBucket(rc.WebhookRatePerMinute, o.Now),
	}
	for _, g := range o.Guards {
		s.guards[g.Spec().Name] = g
	}
	if o.Manifest != nil {
		for _, c := range o.Manifest.Classifiers() {
			if _, ok := s.guards[c.Name]; !ok {
				return nil, fmt.Errorf("recommend: no client for policy_classifier stage %s", c.Name)
			}
		}
	}
	return s, nil
}

// SetSync connects the existing sync engine's read-only status and nudge.
func (s *Service) SetSync(o managed.SyncObserver) { s.sync.Store(&syncHolder{o}) }

func (s *Service) syncObserver() managed.SyncObserver {
	if h := s.sync.Load(); h != nil {
		return h.o
	}
	return nil
}

// Policy returns the active policy.
func (s *Service) Policy() Policy { return s.policy }

// Ready reports whether startup recovery finished (liveness is separate).
func (s *Service) Ready() bool { return s.ready.Load() }

func (s *Service) setDegraded(component, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reason == "" {
		delete(s.degraded, component)
		return
	}
	if s.degraded[component] != reason {
		s.log.Warn("recommender degraded", "part", component, "reason", reason)
	}
	s.degraded[component] = reason
}

func (s *Service) isDegraded(component string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.degraded[component]
	return ok
}

// DegradedReasons returns sorted degraded reasons.
func (s *Service) DegradedReasons() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k, v := range s.degraded {
		out = append(out, k+": "+v)
	}
	sort.Strings(out)
	return out
}

func (s *Service) nudge() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) nudgeSync() {
	if o := s.syncObserver(); o != nil {
		o.Trigger()
	}
}

// Run starts workers and the scheduling loop until ctx ends. Startup never
// blocks on an analyzer or on Immich: health and control stay available
// while dependencies fail, and failures surface as degraded status.
func (s *Service) Run(ctx context.Context) error {
	if err := s.recover(ctx); err != nil {
		return fmt.Errorf("recommend: recovering state: %w", err)
	}
	s.ready.Store(true)
	var wg sync.WaitGroup
	start := func(f func(context.Context)) {
		wg.Add(1)
		go func() { defer wg.Done(); f(ctx) }()
	}
	start(s.runJobLanes)
	start(s.ingestLoop)
	if s.rc.Inference.Enabled() {
		for range s.rc.Inference.Concurrency {
			start(s.analysisLoop)
		}
	}
	s.mainLoop(ctx)
	wg.Wait()
	return ctx.Err()
}

// recover prepares persisted state after a restart: interrupted scans restart, and policy changes
// invalidate approvals that depended on the old analysis identity.
func (s *Service) recover(ctx context.Context) error {
	now := s.now()
	running, err := s.st.RunningScans(ctx)
	if err != nil {
		return err
	}
	for _, sc := range running {
		if err := s.st.FinishScan(ctx, sc.Generation, "failed", "interrupted by restart", now); err != nil {
			return err
		}
	}
	if err := s.st.PutPolicy(ctx, s.policy.Hash(), mustJSON(s.policy), now); err != nil {
		return err
	}
	prevSafety, err := s.st.Meta(ctx, "recommend_safety_hash")
	if err != nil {
		return err
	}
	prevDecision, err := s.st.Meta(ctx, "recommend_decision_hash")
	if err != nil {
		return err
	}
	prevPeople, err := s.st.Meta(ctx, "recommend_people_hash")
	if err != nil {
		return err
	}
	switch {
	case prevSafety != "" && prevSafety != s.policy.SafetyHash():
		n, err := s.st.InvalidateDecisions(ctx, s.policy.DecisionHash(), false, now)
		if err != nil {
			return err
		}
		s.log.Warn("analysis identity changed: approvals withdrawn until reanalysis", "assets", n)
	case prevDecision != "" && prevDecision != s.policy.DecisionHash():
		n, err := s.st.InvalidateDecisions(ctx, s.policy.DecisionHash(), true, now)
		if err != nil {
			return err
		}
		s.log.Info("scoring policy changed: rescoring from cached observations", "assets", n)
	}
	if n, err := s.st.EnqueueUndecided(ctx, s.policy.DecisionHash(), now); err != nil {
		return err
	} else if n > 0 {
		s.log.Info("analysis queued for photos without a current decision", "assets", n)
	}
	peopleHash := hashJSON([]any{s.policy.PersonIDs, s.policy.PersonMatch})
	if prevPeople != "" && prevPeople != peopleHash {
		// People changes need a complete re-evaluation of metadata scope.
		if err := s.st.SetMeta(ctx, "recommend_force_full_scan", "people policy changed"); err != nil {
			return err
		}
	}
	for k, v := range map[string]string{
		"recommend_safety_hash": s.policy.SafetyHash(), "recommend_decision_hash": s.policy.DecisionHash(), "recommend_people_hash": peopleHash,
	} {
		if err := s.st.SetMeta(ctx, k, v); err != nil {
			return err
		}
	}
	// Legacy frame inventory: removals of tracked non-managed photos wait
	// for an approved selector transition unless there was none.
	if t, err := s.st.Meta(ctx, "recommend_transition"); err != nil {
		return err
	} else if t == "" {
		n, err := s.st.Count(ctx)
		if err != nil {
			return err
		}
		v := "approved:no-legacy-inventory"
		if n > 0 {
			v = "pending"
		}
		if err := s.st.SetMeta(ctx, "recommend_transition", v); err != nil {
			return err
		}
	}
	if _, err := s.st.GetSchedule(ctx, s.rc.RotationInterval, now); err != nil {
		return err
	}
	if !s.rc.Inference.Enabled() {
		s.setDegraded("inference", "no analyzer configured: candidates are discovered and reflected, but nothing can be approved for publication")
	}
	return nil
}

func (s *Service) mainLoop(ctx context.Context) {
	fast := time.NewTicker(30 * time.Second)
	defer fast.Stop()
	var lastSlow time.Time
	var slowRunning atomic.Bool
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		now := s.now()
		// Discovery can take long on large libraries: run it beside the
		// fast loop so revocations and projection stay prompt.
		if (now.Sub(lastSlow) >= s.cfg.Interval || lastSlow.IsZero()) && slowRunning.CompareAndSwap(false, true) {
			lastSlow = now
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer slowRunning.Store(false)
				s.slowTick(ctx)
			}()
		}
		s.fastTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-fast.C:
		case <-s.wake:
		}
	}
}

// slowTick runs every SYNC_INTERVAL: dependency checks, discovery,
// revalidation and automatic publication.
func (s *Service) slowTick(ctx context.Context) {
	if !s.checkImmich(ctx) {
		return
	}
	s.bindTags(ctx)
	s.autoScan(ctx)
	s.revalidateSelection(ctx)
	s.autoReflect(ctx)
	s.autoPublish(ctx)
	s.prune(ctx)
	s.recordMetrics(ctx)
}

// autoReflect is the periodic candidate reflection. Nobody waits for its
// result, so a failure is reported as degraded status.
func (s *Service) autoReflect(ctx context.Context) {
	_, err := s.reflectCandidates(ctx)
	switch {
	case err == nil, errors.Is(err, errCandidateUnbound): // bindTags reports an unusable tag
		s.setDegraded("candidates", "")
	case ctx.Err() == nil:
		s.setDegraded("candidates", "candidate tag not updated: "+err.Error())
	}
}

// fastTick drains the tag outbox and applies revocations promptly.
func (s *Service) fastTick(ctx context.Context) {
	s.applyRevocations(ctx)
	s.projectPublish(ctx)
}

func (s *Service) prune(ctx context.Context) {
	cutoff := s.now().Add(-90 * 24 * time.Hour)
	for _, f := range []func(context.Context, time.Time) error{s.st.PruneRecords, s.st.PruneWork, s.st.PruneTagOperations} {
		if err := f(ctx, cutoff); err != nil {
			s.log.Warn("pruning records", "err", err)
		}
	}
}

// checkImmich verifies the server version and configured people. Missing
// or merged person IDs fail the policy closed: discovery stops rather than
// silently matching "any person".
func (s *Service) checkImmich(ctx context.Context) bool {
	v, err := s.im.Version(ctx)
	if err != nil {
		s.setDegraded("immich", "unreachable: "+err.Error())
		return false
	}
	if minV := immich.MinServerVersion; !v.AtLeast(minV.Major, minV.Minor) {
		s.setDegraded("immich", fmt.Sprintf("unsupported Immich %s (need >= %d.%d)", v, minV.Major, minV.Minor))
		return false
	}
	s.setDegraded("immich", "")
	var missing []string
	for _, id := range s.rc.PersonIDs {
		if _, err := s.im.Person(ctx, id); err != nil {
			if errors.Is(err, immich.ErrNotFound) {
				missing = append(missing, id)
				continue
			}
			s.setDegraded("people", "cannot verify people: "+err.Error())
			return false
		}
	}
	if len(missing) > 0 {
		s.setDegraded("people", fmt.Sprintf("configured person IDs not found (deleted or merged?): %s; update RECOMMEND_PERSON_IDS (see GET /api/v1/people)", strings.Join(missing, ", ")))
		return false
	}
	s.setDegraded("people", "")
	return true
}

func (s *Service) paused(ctx context.Context, scope string) bool {
	p, err := s.st.Pauses(ctx)
	if err != nil {
		return true // fail closed
	}
	return p.Paused(scope)
}

// circuit is a simple consecutive-failure breaker for analyzers.
type circuit struct {
	mu        sync.Mutex
	failures  int
	openUntil time.Time
	reason    string
}

func (c *circuit) open(now time.Time) (bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return now.Before(c.openUntil), c.reason
}

// openAnalyzer reports whether either analyzer's breaker is open, until when
// and why.
func (s *Service) openAnalyzer(now time.Time) (open bool, until time.Time, reason string) {
	for _, c := range []*circuit{&s.circuit, &s.guardCircuit} {
		if o, why := c.open(now); o && c.until().After(until) {
			open, until, reason = true, c.until(), why
		}
	}
	return open, until, reason
}

// recordFailure counts an analyzer failure. Once the breaker is open the
// failure is attributed to the analyzer: the returned error defers the asset,
// which then neither burns an attempt nor ends up held for review.
func (c *circuit) recordFailure(now time.Time, err error, hard bool) error {
	c.record(false, now, err.Error(), hard)
	if open, _ := c.open(now); open {
		return fmt.Errorf("%w: %w", ErrCircuitOpen, err)
	}
	return nil
}

func (c *circuit) until() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.openUntil }

func (c *circuit) record(ok bool, now time.Time, reason string, hard bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		c.failures, c.reason = 0, ""
		return
	}
	c.failures++
	switch {
	case hard:
		c.openUntil, c.reason = now.Add(30*time.Minute), reason
	case c.failures >= 5:
		c.openUntil, c.reason = now.Add(5*time.Minute), reason
	}
}

// tokenBucket rate-limits webhook admission.
type tokenBucket struct {
	mu     sync.Mutex
	perMin int
	tokens float64
	last   time.Time
	now    func() time.Time
}

func newTokenBucket(perMin int, now func() time.Time) *tokenBucket {
	return &tokenBucket{perMin: perMin, tokens: float64(perMin), now: now}
}

func (b *tokenBucket) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if !b.last.IsZero() {
		b.tokens = min(float64(b.perMin), b.tokens+now.Sub(b.last).Minutes()*float64(b.perMin))
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func mustJSON(v any) string {
	b, _ := jsonMarshal(v)
	return string(b)
}

func contains(xs []string, x string) bool { return slices.Contains(xs, x) }
