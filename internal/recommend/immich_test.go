package recommend

import (
	"slices"
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/state"
)

func TestDeletedSelectedPhotoIsRevoked(t *testing.T) {
	h := publishedSelection(t, 2)
	snap, _, _ := h.st.LatestSnapshot(h.ctx)
	var gone string
	for id := range snap.Members {
		gone = id
	}
	h.im.deleteAsset(gone)
	h.svc.revalidateSelection(h.ctx)
	h.svc.applyRevocations(h.ctx)
	if got := h.status(t, gone); got != state.StatusUnavailable {
		t.Errorf("deleted photo status = %s", got)
	}
	if denied, _ := h.st.Revocations(h.ctx); denied[gone] == "" {
		t.Error("deleted photo was not revoked")
	}
}

// A photo deleted between discovery and tagging is a problem with that
// photo, never with the managed tag.
func TestDeletedCandidateDoesNotFreezeTag(t *testing.T) {
	h := newHarness(t, nil)
	now := h.clock.Now()
	kept, gone := h.im.addAsset(now, markGood, personA), h.im.addAsset(now, markGood, personA)
	h.svc.checkImmich(h.ctx)
	h.svc.bindTags(h.ctx)
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	h.im.deleteAsset(gone)
	refl, err := h.svc.reflectCandidates(h.ctx)
	if err != nil || refl.Added != 1 || refl.Failed != 1 {
		t.Fatalf("reflection: %+v %v", refl, err)
	}
	if b, ok := h.svc.binding(h.ctx, state.RoleCandidate); !ok {
		t.Errorf("one deleted photo froze the candidate tag: %+v", b)
	}
	if got := h.status(t, gone); got != state.StatusUnavailable {
		t.Errorf("deleted photo status = %s", got)
	}
	if got := h.status(t, kept); got != state.StatusPendingAnalysis {
		t.Errorf("remaining photo status = %s", got)
	}
}

// Search results omit stacks, so discovery must find stack members itself.
func TestScanExcludesSecondaryStackMembers(t *testing.T) {
	h := newHarness(t, nil)
	now := h.clock.Now()
	single, primary, member := h.im.addAsset(now, markGood, personA), h.im.addAsset(now, markGood, personA), h.im.addAsset(now, markGood, personA, personB)
	for _, id := range []string{primary, member} {
		a := h.im.assets[id]
		a.Stack = &immich.AssetStack{ID: "stack-1", PrimaryAssetID: primary, AssetCount: 2}
		h.im.assets[id] = a
	}
	for _, kind := range []string{"full", "incremental"} {
		res, err := h.svc.scan(h.ctx, kind, "", nil)
		if err != nil || res.Seen != 3 || res.Qualified != 2 {
			t.Fatalf("%s scan: %+v %v", kind, res, err)
		}
		m, err := h.st.GetAsset(h.ctx, member)
		if err != nil || m.Status != state.StatusUnavailable || !slices.Contains(m.ReasonCodes, "stack_member") {
			t.Errorf("%s: stack member: %s %v %v", kind, m.Status, m.ReasonCodes, err)
		}
		p, err := h.st.GetAsset(h.ctx, primary)
		if err != nil || !p.Qualified || p.StackID != "stack-1" {
			t.Errorf("%s: stack primary: qualified=%v stack=%q %v", kind, p.Qualified, p.StackID, err)
		}
		if got := h.status(t, single); got != state.StatusPendingAnalysis {
			t.Errorf("%s: unstacked photo: %s", kind, got)
		}
	}
}

// 403 means the API key lost a permission. It says nothing about the photos,
// so it must not pull them off the frames.
func TestForbiddenReadKeepsSelection(t *testing.T) {
	h := publishedSelection(t, 2)
	snap, _, _ := h.st.LatestSnapshot(h.ctx)
	h.im.infoErr = &immich.Error{Method: "GET", Path: "/api/assets/x", StatusCode: 403, Message: "Missing required permission: asset.read"}
	h.svc.revalidateSelection(h.ctx)
	for id := range snap.Members {
		_ = h.st.EnqueueWork(h.ctx, id, state.WorkIngest, h.clock.Now(), h.clock.Now())
	}
	work, _ := h.st.ClaimWork(h.ctx, state.WorkIngest, "t", 10, time.Minute, h.clock.Now())
	for _, w := range work {
		h.svc.ingestOne(h.ctx, w)
	}
	h.svc.applyRevocations(h.ctx)
	if denied, _ := h.st.Revocations(h.ctx); len(denied) != 0 {
		t.Errorf("a key without asset.read revoked %v", denied)
	}
	for id := range snap.Members {
		if got := h.status(t, id); got != state.StatusEligible {
			t.Errorf("%s: %s", id, got)
		}
	}
	if n, _ := h.st.PendingWorkCount(h.ctx, state.WorkIngest); n != len(snap.Members) {
		t.Errorf("%d arrivals kept for retry, want %d", n, len(snap.Members))
	}
}
