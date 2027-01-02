package recommend

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/state"
)

func TestEndToEndReviewFlow(t *testing.T) {
	h := newHarness(t, nil)
	now := h.clock.Now()
	good1 := h.im.addAsset(now, markGood, personA)
	good2 := h.im.addAsset(now, markGood+5, personB)
	good3 := h.im.addAsset(now, markGood-5, personA, personB)
	good4 := h.im.addAsset(now, markGood+10, personA)
	plate := h.im.addAsset(now, markPlate, personA)
	shot := h.im.addAsset(now, markScreenshot, personB)
	blurry := h.im.addAsset(now, markBlurry, personA)
	held := h.im.addAsset(now, markUncertain, personA)
	stranger := h.im.addAsset(now, markGood, "eeeeeeee-0000-4000-8000-000000000000")
	archived := h.im.addAsset(now, markGood, personA)
	a := h.im.assets[archived]
	a.Visibility = "archive"
	h.im.assets[archived] = a

	if !h.svc.checkImmich(h.ctx) {
		t.Fatalf("immich check: %v", h.svc.DegradedReasons())
	}
	h.svc.bindTags(h.ctx)
	if h.im.upserts != 2 {
		t.Fatalf("expected both tags created, upserts=%d", h.im.upserts)
	}
	res, err := h.svc.scan(h.ctx, "full", "", nil)
	if err != nil || res.Status != "complete" {
		t.Fatalf("scan: %+v %v", res, err)
	}
	if _, err := h.st.GetAsset(h.ctx, stranger); err == nil {
		t.Error("asset without configured people was discovered by person search")
	}
	if _, err := h.st.GetAsset(h.ctx, archived); err == nil {
		t.Error("archived asset discovered (server-side visibility filter)")
	}

	// Candidate reflection includes pending assets, before any analysis.
	refl, err := h.svc.reflectCandidates(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if refl.Added != 8 || h.im.memberCount("Skylight/Candidates") != 8 {
		t.Fatalf("candidate reflection: %+v members=%d", refl, h.im.memberCount("Skylight/Candidates"))
	}
	if h.im.memberCount("Skylight/Publish") != 0 {
		t.Fatal("scan changed the publish tag")
	}

	h.analyzeAll(t)
	for id, want := range map[string]string{
		good1: state.StatusEligible, good2: state.StatusEligible, good3: state.StatusEligible, good4: state.StatusEligible,
		plate: state.StatusRejectedSafety, shot: state.StatusRejectedContent, blurry: state.StatusRejectedQuality, held: state.StatusHeldReview,
	} {
		if got := h.status(t, id); got != want {
			t.Errorf("%s: status %s, want %s", id, got, want)
		}
	}
	// Rejected and held assets remain candidates (consideration, not approval).
	refl, _ = h.svc.reflectCandidates(h.ctx)
	if refl.Removed != 0 || h.im.memberCount("Skylight/Candidates") != 8 {
		t.Fatalf("rejected assets untagged from candidates: %+v", refl)
	}
	// Exact cache hit costs no extra call.
	calls := h.vlm.calls
	if err := h.st.SetAssetStatus(h.ctx, good1, state.StatusPendingAnalysis, nil, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	out := h.svc.analyzeOne(h.ctx, good1, analyzeOpts{})
	if !out.Cached || h.vlm.calls != calls || out.Status != state.StatusEligible {
		t.Fatalf("cache hit: %+v calls %d->%d", out, calls, h.vlm.calls)
	}

	// Review mode: nothing reaches the publish tag without an applied plan.
	h.svc.autoPublish(h.ctx)
	if h.im.memberCount("Skylight/Publish") != 0 {
		t.Fatal("review mode published automatically")
	}
	p, err := h.svc.buildPlan(h.ctx, "auto", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != KindInitial || len(p.Adds) != 3 || p.ConsumesEpoch {
		t.Fatalf("plan: %+v", p)
	}
	for _, add := range p.Adds {
		if s := h.status(t, add.AssetID); s != state.StatusEligible {
			t.Fatalf("ineligible asset planned: %s %s", add.AssetID, s)
		}
	}
	// A stale revision is refused; the correct one applies.
	if _, err := h.svc.applyPlan(h.ctx, p.ID, p.BaseRevision+1, "operator"); !errors.Is(err, state.ErrStale) {
		t.Fatalf("stale apply: %v", err)
	}
	if _, err := h.svc.applyPlan(h.ctx, p.ID, p.BaseRevision, "operator"); err != nil {
		t.Fatal(err)
	}
	if n := h.im.memberCount("Skylight/Publish"); n != 3 {
		t.Fatalf("publish members = %d", n)
	}
	// Publish is a subset of candidates.
	pub, cand := h.im.tagByPath("Skylight/Publish"), h.im.tagByPath("Skylight/Candidates")
	for id := range h.im.members[pub] {
		if !h.im.members[cand][id] {
			t.Fatalf("publish member %s not a candidate", id)
		}
	}
	snap, ok, _ := h.st.LatestSnapshot(h.ctx)
	if !ok || len(snap.Members) != 3 {
		t.Fatalf("snapshot: %+v", snap)
	}
	sel, err := h.svc.Selection(h.ctx)
	if err != nil || !sel.Ready || len(sel.Approved) != 3 || sel.TagID != pub {
		t.Fatalf("gate selection: %+v %v", sel, err)
	}
	// History records confirmed additions.
	hist, _ := h.st.HistorySummaries(h.ctx)
	if len(hist) != 3 {
		t.Fatalf("history: %v", hist)
	}

	// A newly excluded member is revoked urgently, without waiting for a
	// replacement, and the deny set applies at once.
	var victim string
	for id := range snap.Members {
		victim = id
		break
	}
	h.im.images[victim] = solidJPEG(markScreenshot, 64, 48)
	h.im.mu.Lock()
	va := h.im.assets[victim]
	va.Checksum += "-edited"
	h.im.assets[victim] = va
	h.im.mu.Unlock()
	if _, err := h.svc.refreshAsset(h.ctx, victim, 1); err != nil {
		t.Fatal(err)
	}
	h.svc.applyRevocations(h.ctx)
	sel, _ = h.svc.Selection(h.ctx)
	if _, denied := sel.Denied[victim]; !denied {
		t.Fatal("pixel change did not revoke")
	}
	if _, approved := sel.Approved[victim]; approved {
		t.Fatal("revoked asset still approved for sync")
	}
	if _, err := h.svc.projectPublish(h.ctx); err != nil {
		t.Fatal(err)
	}
	if h.im.members[pub][victim] {
		t.Fatal("urgent removal not projected")
	}
	h.analyzeAll(t)
	if s := h.status(t, victim); s != state.StatusRejectedContent {
		t.Fatalf("reanalysis of edited pixels: %s", s)
	}
	// The vacancy is filled by a refill plan.
	p2, err := h.svc.buildPlan(h.ctx, "auto", "")
	if err != nil {
		t.Fatal(err)
	}
	if p2.Kind != KindTargetChange && p2.Kind != KindRefill || len(p2.Adds) != 1 {
		t.Fatalf("refill: %+v", p2)
	}
}

func TestAutomaticPublicationAndRotation(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.Recommend.Publication = config.PublicationAutomatic
		c.Recommend.TargetCount = 2
		c.Recommend.RotationFraction = 0.5
	})
	now := h.clock.Now()
	for i := range 6 {
		h.im.addAsset(now, uint8(markGood-10+i*4), personA)
	}
	h.svc.checkImmich(h.ctx)
	h.svc.bindTags(h.ctx)
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	// Not bootstrapped until analysis completes: nothing published.
	h.svc.autoPublish(h.ctx)
	if h.im.memberCount("Skylight/Publish") != 0 {
		t.Fatal("published before bootstrap completed")
	}
	h.analyzeAll(t)
	h.svc.autoPublish(h.ctx)
	if n := h.im.memberCount("Skylight/Publish"); n != 2 {
		t.Fatalf("initial automatic publication: %d", n)
	}
	first, _ := h.st.Selection(h.ctx)
	// Midweek: no churn.
	h.clock.Add(72 * time.Hour)
	h.svc.autoPublish(h.ctx)
	mid, _ := h.st.Selection(h.ctx)
	if !sameKeys(first, mid) {
		t.Fatal("midweek churn")
	}
	// Weekly rotation replaces one of two (50%) with paired add-before-remove.
	h.clock.Add(100 * time.Hour)
	h.svc.autoPublish(h.ctx)
	after, _ := h.st.Selection(h.ctx)
	changed := 0
	for id := range after {
		if _, ok := first[id]; !ok {
			changed++
		}
	}
	if changed != 1 || len(after) != 2 {
		t.Fatalf("rotation changed %d of %d", changed, len(after))
	}
	snap, _, _ := h.st.LatestSnapshot(h.ctx)
	if len(snap.Pairs) != 1 {
		t.Fatalf("rotation pair not exposed to sync: %+v", snap.Pairs)
	}
	sched, _ := h.st.GetSchedule(h.ctx, 168*time.Hour, h.clock.Now())
	if sched.LastEpoch != 1 || !sched.NextRotationAt.After(h.clock.Now()) {
		t.Fatalf("epoch not consumed once: %+v", sched)
	}
	// Restart after several missed epochs: one catch-up only.
	h.clock.Add(3 * 168 * time.Hour)
	h.svc.autoPublish(h.ctx)
	h.svc.autoPublish(h.ctx)
	sched, _ = h.st.GetSchedule(h.ctx, 168*time.Hour, h.clock.Now())
	if sched.LastEpoch != 2 {
		t.Fatalf("catch-up consumed %d epochs", sched.LastEpoch-1)
	}
}

func TestDryRunMakesNoImmichWrites(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.DryRun = true })
	h.im.addAsset(h.clock.Now(), markGood, personA)
	h.svc.checkImmich(h.ctx)
	h.svc.bindTags(h.ctx)
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	_, _ = h.svc.reflectCandidates(h.ctx)
	h.analyzeAll(t)
	if _, err := h.svc.applyPlan(h.ctx, "x", 0, "op"); !errors.Is(err, ErrDryRun) {
		t.Fatalf("apply in dry-run: %v", err)
	}
	if h.im.upserts != 0 || h.im.tagWrites != 0 {
		t.Fatalf("dry-run wrote to Immich: upserts=%d tagWrites=%d", h.im.upserts, h.im.tagWrites)
	}
	sched, _ := h.st.GetSchedule(h.ctx, 168*time.Hour, h.clock.Now())
	if sched.LastEpoch != 0 {
		t.Fatal("dry-run consumed an epoch")
	}
}

func TestPartialScanNeverUntags(t *testing.T) {
	h := newHarness(t, nil)
	now := h.clock.Now()
	var ids []string
	for range 6 {
		ids = append(ids, h.im.addAsset(now, markGood, personA))
	}
	h.svc.checkImmich(h.ctx)
	h.svc.bindTags(h.ctx)
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	_, _ = h.svc.reflectCandidates(h.ctx)
	if h.im.memberCount("Skylight/Candidates") != 6 {
		t.Fatal("setup")
	}
	// The next full scan fails after one page (search outage).
	h.im.mu.Lock()
	h.im.failAfter = h.im.searches + 1
	h.im.mu.Unlock()
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err == nil {
		t.Fatal("partial scan reported success")
	}
	refl, _ := h.svc.reflectCandidates(h.ctx)
	if refl.Removed != 0 || h.im.memberCount("Skylight/Candidates") != 6 {
		t.Fatalf("partial scan untagged candidates: %+v", refl)
	}
	// An asset deleted in Immich is removed only after an authoritative read.
	h.im.mu.Lock()
	h.im.failAfter = 0
	delete(h.im.assets, ids[0])
	h.im.mu.Unlock()
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	if s := h.status(t, ids[0]); s != state.StatusUnavailable {
		t.Fatalf("deleted asset status %s", s)
	}
	refl, _ = h.svc.reflectCandidates(h.ctx)
	if refl.Removed != 1 || h.im.memberCount("Skylight/Candidates") != 5 {
		t.Fatalf("authoritative removal: %+v", refl)
	}
}

func TestExistingNonemptyTagNeedsAdoption(t *testing.T) {
	h := newHarness(t, nil)
	now := h.clock.Now()
	manual := h.im.addAsset(now, markGood, personA)
	tags, _ := h.im.UpsertTags(h.ctx, []string{"Skylight/Publish"})
	h.im.members[tags[0].ID] = map[string]bool{manual: true}
	h.svc.checkImmich(h.ctx)
	h.svc.bindTags(h.ctx)
	b, _ := h.st.TagBindings(h.ctx)
	if b[state.RolePublish].State != state.TagPendingAdoption {
		t.Fatalf("binding: %+v", b[state.RolePublish])
	}
	if _, ok := h.svc.binding(h.ctx, state.RolePublish); ok {
		t.Fatal("pending adoption usable for projection")
	}
	prev, err := h.svc.adoptionPreview(h.ctx, state.RolePublish)
	if err != nil || prev.ExistingMembers != 1 || prev.WouldRemove != 1 {
		t.Fatalf("preview: %+v %v", prev, err)
	}
	// Stale If-Match is refused; the right one adopts.
	if _, err := h.svc.adopt(h.ctx, AdoptionRequest{Role: state.RolePublish, TagID: prev.TagID, IfMatch: `"x"`}, "op"); err == nil {
		t.Fatal("stale adoption accepted")
	}
	if _, err := h.svc.adopt(h.ctx, AdoptionRequest{Role: state.RolePublish, TagID: prev.TagID, IfMatch: prev.ETag}, "op"); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.svc.binding(h.ctx, state.RolePublish); !ok {
		t.Fatal("adopted tag unusable")
	}
	// Manual membership never authorizes delivery.
	sel, _ := h.svc.Selection(h.ctx)
	if _, ok := sel.Approved[manual]; ok {
		t.Fatal("manually tagged photo approved")
	}
	// A renamed bound tag pauses projection instead of creating a second tag.
	h.im.mu.Lock()
	t2 := h.im.tags[tags[0].ID]
	t2.Value = "Skylight/Renamed"
	h.im.tags[tags[0].ID] = t2
	h.im.mu.Unlock()
	upserts := h.im.upserts
	h.svc.bindTags(h.ctx)
	b, _ = h.st.TagBindings(h.ctx)
	if b[state.RolePublish].State != state.TagRenamed || h.im.upserts != upserts {
		t.Fatalf("rename: %+v upserts %d->%d", b[state.RolePublish], upserts, h.im.upserts)
	}
}

func TestCheckUploadRefreshesMetadataAndPeople(t *testing.T) {
	h := publishedSelection(t, 2)
	snap, _, _ := h.st.LatestSnapshot(h.ctx)
	for id, digest := range snap.Members {
		if ok, err := h.svc.CheckUpload(h.ctx, id, digest); err != nil || !ok {
			t.Fatalf("approved asset refused: %v %v", ok, err)
		}
		a := h.im.assets[id]
		a.People = []immich.AssetPerson{{ID: "eeeeeeee-0000-4000-8000-000000000000"}}
		h.im.assets[id] = a
		if ok, err := h.svc.CheckUpload(h.ctx, id, digest); err != nil || ok {
			t.Fatalf("asset without configured people approved: %v %v", ok, err)
		}
		break
	}
}

func TestCheckUploadRejectsArchivedAsset(t *testing.T) {
	h := publishedSelection(t, 2)
	snap, _, _ := h.st.LatestSnapshot(h.ctx)
	for id, digest := range snap.Members {
		a := h.im.assets[id]
		a.Visibility = "archive"
		h.im.assets[id] = a
		if ok, err := h.svc.CheckUpload(h.ctx, id, digest); err != nil || ok {
			t.Fatalf("archived asset approved: %v %v", ok, err)
		}
		if denied, _ := h.st.Revocations(h.ctx); denied[id] == "" {
			t.Fatal("archived selected asset was not urgently revoked")
		}
		if got := h.status(t, id); got != state.StatusUnavailable {
			t.Fatalf("status = %s", got)
		}
		break
	}
}

func TestMissingPersonFailsClosed(t *testing.T) {
	h := newHarness(t, nil)
	delete(h.im.people, personB)
	if h.svc.checkImmich(h.ctx) {
		t.Fatal("missing person accepted")
	}
	if r := strings.Join(h.svc.DegradedReasons(), ";"); !strings.Contains(r, personB) {
		t.Fatalf("reason: %s", r)
	}
}

func TestAllPeopleMatch(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Recommend.PersonMatch = config.MatchAll })
	now := h.clock.Now()
	both := h.im.addAsset(now, markGood, personA, personB)
	onlyA := h.im.addAsset(now, markGood, personA)
	h.svc.checkImmich(h.ctx)
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	if s := h.status(t, both); s != state.StatusPendingAnalysis {
		t.Errorf("both people: %s", s)
	}
	if s := h.status(t, onlyA); s != state.StatusIneligiblePeople {
		t.Errorf("one person under all: %s", s)
	}
}

func TestVLMFailuresHold(t *testing.T) {
	h := newHarness(t, nil)
	id := h.im.addAsset(h.clock.Now(), markGood, personA)
	h.svc.checkImmich(h.ctx)
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	h.vlm.err = errors.New("connection reset")
	for range 4 {
		h.analyzeAll(t)
		h.clock.Add(time.Hour)
	}
	if s := h.status(t, id); s != state.StatusHeldReview {
		t.Fatalf("persistent errors: %s", s)
	}
}

func TestIngestCoalescesAndIgnoresTagOnlyChanges(t *testing.T) {
	h := newHarness(t, nil)
	id := h.im.addAsset(h.clock.Now(), markGood, personA)
	for range 3 {
		if err := h.svc.EnqueueArrival(h.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	// Debounced.
	if items, _ := h.st.ClaimWork(h.ctx, state.WorkIngest, "t", 10, time.Minute, h.clock.Now()); len(items) != 0 {
		t.Fatal("arrival not debounced")
	}
	h.clock.Add(3 * time.Minute)
	items, _ := h.st.ClaimWork(h.ctx, state.WorkIngest, "t", 10, time.Minute, h.clock.Now())
	if len(items) != 1 {
		t.Fatalf("coalesced items: %d", len(items))
	}
	h.svc.ingestOne(h.ctx, items[0])
	h.analyzeAll(t)
	calls := h.vlm.calls
	// A tag-only change (e.g. our own projection) causes no new inference.
	_ = h.svc.EnqueueArrival(h.ctx, id)
	h.clock.Add(3 * time.Minute)
	items, _ = h.st.ClaimWork(h.ctx, state.WorkIngest, "t", 10, time.Minute, h.clock.Now())
	for _, w := range items {
		h.svc.ingestOne(h.ctx, w)
	}
	h.analyzeAll(t)
	if h.vlm.calls != calls {
		t.Fatalf("tag-only event caused %d inference calls", h.vlm.calls-calls)
	}
}

func TestLateFacesRetryThenProvisional(t *testing.T) {
	h := newHarness(t, nil)
	id := h.im.addAsset(h.clock.Now(), markGood) // no faces yet
	_ = h.svc.EnqueueArrival(h.ctx, id)
	for range readinessDelays {
		h.clock.Add(25 * time.Hour)
		items, _ := h.st.ClaimWork(h.ctx, state.WorkIngest, "t", 10, time.Minute, h.clock.Now())
		for _, w := range items {
			h.svc.ingestOne(h.ctx, w)
		}
		if _, err := h.st.GetAsset(h.ctx, id); err == nil {
			break
		}
	}
	h.clock.Add(25 * time.Hour)
	items, _ := h.st.ClaimWork(h.ctx, state.WorkIngest, "t", 10, time.Minute, h.clock.Now())
	for _, w := range items {
		h.svc.ingestOne(h.ctx, w)
	}
	if s := h.status(t, id); s != state.StatusIneligiblePeople {
		t.Fatalf("after readiness window: %s", s)
	}
	// Late face recognition is recovered by the next full sweep.
	h.im.mu.Lock()
	a := h.im.assets[id]
	a.People = []immich.AssetPerson{{ID: personA}}
	h.im.assets[id] = a
	h.im.mu.Unlock()
	h.svc.checkImmich(h.ctx)
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	if s := h.status(t, id); s != state.StatusPendingAnalysis {
		t.Fatalf("late faces not recovered: %s", s)
	}
}

func TestProjectionAmbiguousOutcomeReadsBack(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Recommend.TargetCount = 1 })
	id := h.im.addAsset(h.clock.Now(), markGood, personA)
	h.svc.checkImmich(h.ctx)
	h.svc.bindTags(h.ctx)
	_, _ = h.svc.scan(h.ctx, "full", "", nil)
	_, _ = h.svc.reflectCandidates(h.ctx)
	h.analyzeAll(t)
	p, _ := h.svc.buildPlan(h.ctx, "auto", "")
	h.im.ambiguous = true // applied remotely, but the response is lost
	if _, err := h.svc.applyPlan(h.ctx, p.ID, p.BaseRevision, "op"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.st.LatestSnapshot(h.ctx); ok {
		t.Fatal("snapshot completed with an unknown outcome")
	}
	res, err := h.svc.projectPublish(h.ctx)
	if err != nil || !res.Completed {
		t.Fatalf("readback convergence: %+v %v", res, err)
	}
	hist, _ := h.st.AssetHistory(h.ctx, id)
	if len(hist) != 1 || hist[0].Event != "added" {
		t.Fatalf("history after readback: %+v", hist)
	}
}

func TestStatusReadModel(t *testing.T) {
	h := newHarness(t, nil)
	st, err := h.svc.Status(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != "ok" || st.Target != 3 || st.Publish.State != "unbound" || !strings.Contains(st.ScopeNotice, "exclusive") {
		t.Fatalf("status: %+v", st)
	}
}

func TestNoSkylightDependency(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	out, err := exec.Command("go", "list", "-deps", "github.com/jfroy/immich-skylight/internal/recommend").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for _, dep := range strings.Fields(string(out)) {
		if strings.Contains(dep, "go-skylight") || dep == "github.com/jfroy/immich-skylight/internal/skylight" || dep == "github.com/jfroy/immich-skylight/internal/sync" {
			t.Fatalf("recommender depends on %s: it must never reach Skylight", dep)
		}
	}
}

func TestCascadeGuard(t *testing.T) {
	h, g, _ := newCascadeHarness(t, nil)
	good := h.im.addAsset(h.clock.Now(), markGood, personA)
	nude := h.im.addAsset(h.clock.Now(), markNude, personA)
	h.svc.checkImmich(h.ctx)
	h.svc.bindTags(h.ctx)
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	h.analyzeAll(t)
	if got := h.status(t, good); got != state.StatusEligible {
		t.Errorf("good: %s", got)
	}
	if got := h.status(t, nude); got != state.StatusRejectedSafety {
		t.Errorf("nude: %s", got)
	}
	if g.calls != 2 || h.vlm.calls != 1 {
		t.Errorf("guard calls %d, vlm calls %d (rejected photo must not reach the VLM)", g.calls, h.vlm.calls)
	}
}

func TestUnsupportedImmichDegrades(t *testing.T) {
	h := newHarness(t, nil)
	h.im.mu.Lock()
	h.im.version = immich.ServerVersion{Major: 3, Minor: 4, Patch: 3}
	h.im.mu.Unlock()
	if h.svc.checkImmich(h.ctx) {
		t.Fatal("Immich 3.4.3 accepted")
	}
	if r := strings.Join(h.svc.DegradedReasons(), ";"); !strings.Contains(r, "unsupported Immich 3.4.3 (need >= 4.0)") {
		t.Errorf("degraded reasons = %q", r)
	}
	h.im.mu.Lock()
	h.im.version = immich.ServerVersion{Major: 4}
	h.im.mu.Unlock()
	if !h.svc.checkImmich(h.ctx) {
		t.Errorf("after upgrade: %v", h.svc.DegradedReasons())
	}
}

// A periodic candidate readback that fails must show in the status and the
// log: otherwise the tag goes stale with nothing to say so.
func TestFailedCandidateReflectionDegrades(t *testing.T) {
	h := newHarness(t, nil)
	h.im.addAsset(h.clock.Now(), markGood, personA)
	h.svc.slowTick(h.ctx)
	if h.svc.isDegraded("candidates") {
		t.Fatalf("degraded after a good pass: %v", h.svc.DegradedReasons())
	}
	h.im.membersErr = errors.New("disk I/O error")
	h.svc.slowTick(h.ctx)
	if got := strings.Join(h.svc.DegradedReasons(), "; "); !strings.Contains(got, "disk I/O error") {
		t.Fatalf("failed readback not reported: %q", got)
	}
	h.im.membersErr = nil
	h.svc.slowTick(h.ctx)
	if h.svc.isDegraded("candidates") {
		t.Fatalf("still degraded after recovery: %v", h.svc.DegradedReasons())
	}
}
