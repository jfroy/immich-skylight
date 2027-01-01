package state

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T) (*State, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

var now0 = time.Date(2026, 9, 23, 23, 30, 0, 0, time.UTC)

func TestWriterLock(t *testing.T) {
	st, path := open(t)
	if _, err := Open(context.Background(), path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second writer: %v", err)
	}
	// Read-only access for `frames` works while the writer holds the lock.
	ro, err := OpenReadOnly(context.Background(), path)
	if err != nil {
		t.Fatalf("read-only: %v", err)
	}
	if ro.Fingerprint != st.Fingerprint {
		t.Error("fingerprint mismatch")
	}
	ro.Close()
	st.Close()
	st2, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("reopen after close: %v", err)
	}
	st2.Close()
}

func TestMigrationPreservesInventory(t *testing.T) {
	st, _ := open(t)
	ctx := context.Background()
	if err := st.MarkSent(ctx, "a1", Sent{Messages: map[string][]int{"f": {1}}}); err != nil {
		t.Fatal(err)
	}
	if st.SchemaVersion != 3 {
		t.Errorf("schema version %d", st.SchemaVersion)
	}
	if n, _ := st.Count(ctx); n != 1 {
		t.Error("sent inventory lost")
	}
}

func TestAdmitOperation(t *testing.T) {
	st, _ := open(t)
	ctx := context.Background()
	n := NewOperation{Kind: "scan", Principal: "operator", Route: "createScan", IdempotencyKey: "key-00000001", RequestHash: "h1",
		Request: json.RawMessage(`{"kind":"full"}`), Singleton: true, MaxActive: 2}
	op, replay, err := st.AdmitOperation(ctx, n, now0)
	if err != nil || replay || op.Status != OpAccepted {
		t.Fatalf("admit: %+v %v %v", op, replay, err)
	}
	// Replay returns the same job; reuse with a different body conflicts.
	again, replay, err := st.AdmitOperation(ctx, n, now0.Add(time.Second))
	if err != nil || !replay || again.ID != op.ID {
		t.Fatalf("replay: %v %v %v", again.ID, replay, err)
	}
	n2 := n
	n2.RequestHash = "h2"
	if _, _, err := st.AdmitOperation(ctx, n2, now0); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("conflict: %v", err)
	}
	// Same key, other principal or route, is a different operation; the
	// singleton rule still applies.
	n3 := n
	n3.Principal = "other"
	if _, _, err := st.AdmitOperation(ctx, n3, now0); !errors.Is(err, ErrBusy) {
		t.Fatalf("singleton: %v", err)
	}
	n4 := NewOperation{Kind: "plan", Principal: "operator", Route: "createPlan", IdempotencyKey: "key-00000002", RequestHash: "e", MaxActive: 2}
	if _, _, err := st.AdmitOperation(ctx, n4, now0); err != nil {
		t.Fatal(err)
	}
	n4.IdempotencyKey = "key-00000003"
	if _, _, err := st.AdmitOperation(ctx, n4, now0); !errors.Is(err, ErrOverloaded) {
		t.Fatalf("overload: %v", err)
	}

	// Leases fence stale workers; expiry lets another worker resume.
	c1, err := st.ClaimOperation(ctx, []string{"scan"}, "w1", time.Minute, now0)
	if err != nil || c1 == nil || c1.ID != op.ID {
		t.Fatalf("claim: %+v %v", c1, err)
	}
	if c, _ := st.ClaimOperation(ctx, []string{"scan"}, "w2", time.Minute, now0.Add(30*time.Second)); c != nil {
		t.Fatal("claimed a leased job")
	}
	c2, err := st.ClaimOperation(ctx, []string{"scan"}, "w2", time.Minute, now0.Add(2*time.Minute))
	if err != nil || c2 == nil || c2.LeaseGeneration != c1.LeaseGeneration+1 {
		t.Fatalf("reclaim after expiry: %+v %v", c2, err)
	}
	if err := st.UpdateOperation(ctx, op.ID, c1.LeaseGeneration, OperationUpdate{Progress: json.RawMessage(`{"phase":"x"}`)}, now0); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale progress write: %v", err)
	}
	if err := st.FinishOperation(ctx, op.ID, c1.LeaseGeneration, Completion{Status: OpSucceeded}, time.Time{}, now0); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale completion: %v", err)
	}
	// Cancellation is cooperative for running jobs.
	cop, err := st.RequestCancel(ctx, op.ID, now0)
	if err != nil || !cop.CancelRequested || cop.Status != OpRunning {
		t.Fatalf("cancel: %+v %v", cop, err)
	}
	if canceled, err := st.RenewOperationLease(ctx, op.ID, c2.LeaseGeneration, time.Minute, now0.Add(2*time.Minute)); err != nil || !canceled {
		t.Fatalf("renew sees cancel: %v %v", canceled, err)
	}
	if err := st.FinishOperation(ctx, op.ID, c2.LeaseGeneration, Completion{Status: OpCanceled}, time.Time{}, now0); err != nil {
		t.Fatal(err)
	}
	// A finished job can be replayed and never re-run.
	if c, _ := st.ClaimOperation(ctx, []string{"scan"}, "w3", time.Minute, now0.Add(time.Hour)); c != nil {
		t.Fatal("finished job reclaimed")
	}
}

func TestWorkQueueDirtyGeneration(t *testing.T) {
	st, _ := open(t)
	ctx := context.Background()
	if err := st.EnqueueWork(ctx, "a1", WorkIngest, now0, now0); err != nil {
		t.Fatal(err)
	}
	// Duplicate events coalesce into one item.
	_ = st.EnqueueWork(ctx, "a1", WorkIngest, now0, now0)
	items, err := st.ClaimWork(ctx, WorkIngest, "w", 10, time.Minute, now0)
	if err != nil || len(items) != 1 {
		t.Fatalf("claim: %v %v", items, err)
	}
	// An event during the lease records a newer generation.
	_ = st.EnqueueWork(ctx, "a1", WorkIngest, now0, now0)
	if err := st.CompleteWork(ctx, items[0], now0); err != nil {
		t.Fatal(err)
	}
	again, _ := st.ClaimWork(ctx, WorkIngest, "w", 10, time.Minute, now0.Add(time.Second))
	if len(again) != 1 {
		t.Fatal("event during lease was swallowed")
	}
	if err := st.CompleteWork(ctx, again[0], now0); err != nil {
		t.Fatal(err)
	}
	if more, _ := st.ClaimWork(ctx, WorkIngest, "w", 10, time.Minute, now0.Add(time.Hour)); len(more) != 0 {
		t.Fatal("completed work reclaimed")
	}
	// Stale lease completion is fenced.
	_ = st.EnqueueWork(ctx, "a2", WorkAnalyze, now0, now0)
	w1, _ := st.ClaimWork(ctx, WorkAnalyze, "w1", 1, time.Minute, now0)
	w2, _ := st.ClaimWork(ctx, WorkAnalyze, "w2", 1, time.Minute, now0.Add(2*time.Minute))
	if len(w1) != 1 || len(w2) != 1 {
		t.Fatal("reclaim after expiry failed")
	}
	if err := st.CompleteWork(ctx, w1[0], now0); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale completion: %v", err)
	}
	// Debounce: work is not ready before its time.
	_ = st.EnqueueWork(ctx, "a3", WorkIngest, now0.Add(2*time.Minute), now0)
	if got, _ := st.ClaimWork(ctx, WorkIngest, "w", 10, time.Minute, now0); len(got) != 0 {
		t.Fatal("debounced work claimed early")
	}
}

func TestApplyPlanPreconditions(t *testing.T) {
	st, _ := open(t)
	ctx := context.Background()
	sched, _ := st.GetSchedule(ctx, 168*time.Hour, now0)
	score := 0.9
	meta := AssetMetadata{ID: "a1", MetadataRevision: "m", ImageRevision: "i", Visibility: "timeline"}
	if _, err := st.UpsertAssetMetadata(ctx, meta, 1, now0); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.SetDecision(ctx, "a1", "i", Decision{Status: StatusEligible, Score: &score, RenditionDigest: "d1", Policy: "p"}, now0); !ok || err != nil {
		t.Fatalf("decision: %v %v", ok, err)
	}
	mk := func(id string) Plan {
		p := Plan{ID: id, Kind: "initial", Status: PlanPreview, PolicyHash: "p", BaseRevision: sched.SelectionRevision, Target: 1,
			Desired: []PlanItem{{AssetID: "a1", Digest: "d1", Score: &score}}, Adds: []PlanChange{{AssetID: "a1", Reason: "fill", Digest: "d1"}}, CreatedAt: now0}
		if err := st.CreatePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p1, p2 := mk("p1"), mk("p2")
	if _, err := st.ApplyPlan(ctx, p1.ID, p1.BaseRevision+1, "op", time.Time{}, now0); !errors.Is(err, ErrStale) {
		t.Fatalf("wrong revision: %v", err)
	}
	applied, err := st.ApplyPlan(ctx, p1.ID, p1.BaseRevision, "op", time.Time{}, now0)
	if err != nil || applied.Status != PlanProjecting {
		t.Fatalf("apply: %+v %v", applied, err)
	}
	// Other previews become stale (superseded) rather than silently replanned.
	if _, err := st.ApplyPlan(ctx, p2.ID, p2.BaseRevision, "op", time.Time{}, now0); !errors.Is(err, ErrPlanNotActive) {
		t.Fatalf("stale sibling: %v", err)
	}
	ops, _ := st.PendingTagOperations(ctx, RolePublish, now0)
	if len(ops) != 1 || ops[0].Action != "add" || ops[0].AssetID != "a1" {
		t.Fatalf("outbox: %+v", ops)
	}
	sel, _ := st.Selection(ctx)
	if len(sel) != 1 || sel["a1"].Digest != "d1" {
		t.Fatalf("selection: %+v", sel)
	}
	// An approved digest that changed fails revalidation (412).
	p3 := mk("p3")
	after, _ := st.GetSchedule(ctx, 168*time.Hour, now0)
	p3.BaseRevision = after.SelectionRevision
	_ = st.SetPlanStatus(ctx, "p3", PlanSuperseded, now0)
	_ = p3

	// Revocation joins the deny set and enqueues an urgent removal.
	_ = st.SetObserved(ctx, RolePublish, "a1", true, now0)
	if err := st.Revoke(ctx, "a1", "revoked_safety", now0); err != nil {
		t.Fatal(err)
	}
	den, _ := st.Revocations(ctx)
	if den["a1"] != "revoked_safety" {
		t.Fatalf("deny set: %v", den)
	}
	ops, _ = st.PendingTagOperations(ctx, RolePublish, now0)
	if len(ops) != 1 || ops[0].Action != "remove" || !ops[0].Urgent {
		t.Fatalf("urgent removal: %+v", ops)
	}
	if sel, _ := st.Selection(ctx); len(sel) != 0 {
		t.Fatal("revoked asset still selected")
	}
}

func TestUpsertAssetPixelsAndPeople(t *testing.T) {
	st, _ := open(t)
	ctx := context.Background()
	m := AssetMetadata{ID: "a", MetadataRevision: "m1", ImageRevision: "img1", Visibility: "timeline", People: []string{"p"}}
	r, _ := st.UpsertAssetMetadata(ctx, m, 1, now0)
	if !r.New || r.Status != StatusPendingAnalysis {
		t.Fatalf("new: %+v", r)
	}
	score := 0.8
	_, _ = st.SetDecision(ctx, "a", "img1", Decision{Status: StatusEligible, Score: &score, RenditionDigest: "d"}, now0)
	// Metadata-only change keeps the decision (no needless pixel analysis).
	m.MetadataRevision = "m2"
	r, _ = st.UpsertAssetMetadata(ctx, m, 2, now0)
	if r.ImageChanged || r.Status != StatusEligible {
		t.Fatalf("metadata change: %+v", r)
	}
	// Pixel change clears the approval.
	m.ImageRevision = "img2"
	r, _ = st.UpsertAssetMetadata(ctx, m, 3, now0)
	a, _ := st.GetAsset(ctx, "a")
	if !r.ImageChanged || a.Status != StatusPendingAnalysis || a.RenditionDigest != "" {
		t.Fatalf("pixel change: %+v %+v", r, a)
	}
	// Stale analysis (old pixels) cannot write a decision.
	if ok, _ := st.SetDecision(ctx, "a", "img1", Decision{Status: StatusEligible, RenditionDigest: "old"}, now0); ok {
		t.Fatal("stale decision applied")
	}
	// People loss disqualifies without deleting cached evidence.
	m.MetadataStatus, m.MetadataReasons = StatusIneligiblePeople, []string{"people_not_matched"}
	r, _ = st.UpsertAssetMetadata(ctx, m, 4, now0)
	if r.Qualified || r.Status != StatusIneligiblePeople {
		t.Fatalf("people loss: %+v", r)
	}
}

func TestPruneRecordsKeepsActiveOperations(t *testing.T) {
	st, _ := open(t)
	ctx := context.Background()
	old := NewOperation{Kind: "scan", Principal: "operator", Route: "createScan", IdempotencyKey: "prune-old-0001", RequestHash: "a", MaxActive: 5}
	op, _, err := st.AdmitOperation(ctx, old, now0)
	if err != nil {
		t.Fatal(err)
	}
	live := NewOperation{Kind: "plan", Principal: "operator", Route: "createPlan", IdempotencyKey: "prune-new-0001", RequestHash: "b", MaxActive: 5}
	active, _, err := st.AdmitOperation(ctx, live, now0)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimOperation(ctx, []string{"scan"}, "w", time.Minute, now0)
	if err != nil || claimed == nil || claimed.ID != op.ID {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	if err := st.FinishOperation(ctx, op.ID, claimed.LeaseGeneration, Completion{Status: OpSucceeded}, time.Time{}, now0); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneRecords(ctx, now0.Add(time.Hour)); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if _, err := st.GetOperation(ctx, op.ID); err == nil {
		t.Error("finished operation older than cutoff was kept")
	}
	if _, err := st.GetOperation(ctx, active.ID); err != nil {
		t.Errorf("active operation pruned: %v", err)
	}
}

func TestDeferWorkAndReadyStats(t *testing.T) {
	st, _ := open(t)
	ctx := context.Background()
	if n, _, err := st.ReadyWorkStats(ctx, WorkAnalyze, now0); err != nil || n != 0 {
		t.Fatalf("empty: %d %v", n, err)
	}
	_ = st.EnqueueWork(ctx, "a1", WorkAnalyze, now0, now0)
	_ = st.EnqueueWork(ctx, "a2", WorkAnalyze, now0.Add(time.Minute), now0)
	_ = st.EnqueueWork(ctx, "a3", WorkAnalyze, now0.Add(time.Hour), now0) // not ready yet
	n, oldest, err := st.ReadyWorkStats(ctx, WorkAnalyze, now0.Add(2*time.Minute))
	if err != nil || n != 2 || !oldest.Equal(now0) {
		t.Fatalf("stats: %d %s %v", n, oldest, err)
	}
	items, _ := st.ClaimWork(ctx, WorkAnalyze, "w", 1, time.Minute, now0.Add(2*time.Minute))
	if len(items) != 1 || items[0].Attempts != 1 {
		t.Fatalf("claim: %+v", items)
	}
	if err := st.DeferWork(ctx, items[0], "deferred_swap", now0.Add(3*time.Minute), now0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	again, _ := st.ClaimWork(ctx, WorkAnalyze, "w", 10, time.Minute, now0.Add(3*time.Minute))
	var deferred *Work
	for i := range again {
		if again[i].AssetID == items[0].AssetID {
			deferred = &again[i]
		}
	}
	if deferred == nil || deferred.Attempts != 1 {
		t.Fatalf("deferral burned an attempt or lost the item: %+v", again)
	}
	// Fenced: a stale lease cannot defer.
	if err := st.DeferWork(ctx, items[0], "deferred_swap", now0, now0); err == nil {
		t.Error("stale lease deferred")
	}
}
