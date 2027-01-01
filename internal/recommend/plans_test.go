package recommend

import (
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
)

func publishedSelection(t *testing.T, count int) *harness {
	t.Helper()
	h := newHarness(t, func(c *config.Config) {
		c.Recommend.TargetCount = 2
		c.Recommend.RotationFraction = .5
	})
	for i := range count {
		h.im.addAsset(h.clock.Now(), uint8(markGood-10+i*4), personA)
	}
	h.svc.bindTags(h.ctx)
	if _, err := h.svc.scan(h.ctx, "full", "", nil); err != nil {
		t.Fatal(err)
	}
	h.analyzeAll(t)
	p, err := h.svc.buildPlan(h.ctx, KindInitial, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.applyPlan(h.ctx, p.ID, p.BaseRevision, "test"); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestNoReplacementRotationCompletes(t *testing.T) {
	h := publishedSelection(t, 2)
	h.clock.Add(169 * time.Hour)
	p, err := h.svc.buildPlan(h.ctx, KindRotation, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Adds)+len(p.Removes) != 0 {
		t.Fatal("expected no-op rotation")
	}
	if _, err := h.svc.applyPlan(h.ctx, p.ID, p.BaseRevision, "test"); err != nil {
		t.Fatal(err)
	}
	sc, err := h.st.GetSchedule(h.ctx, h.cfg.Recommend.RotationInterval, h.clock.Now())
	if err != nil || sc.ActivePlanID != "" {
		t.Fatalf("no-op rotation stuck active: %+v %v", sc, err)
	}
}

func TestReplacementPairSurvivesLaterProjection(t *testing.T) {
	h := publishedSelection(t, 4)
	h.clock.Add(169 * time.Hour)
	p, err := h.svc.buildPlan(h.ctx, KindRotation, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.applyPlan(h.ctx, p.ID, p.BaseRevision, "test"); err != nil {
		t.Fatal(err)
	}
	before, _, err := h.st.LatestSnapshot(h.ctx)
	if err != nil || len(before.Pairs) != 1 {
		t.Fatalf("expected replacement pair: %+v %v", before, err)
	}
	var outgoing, incoming string
	for out, in := range before.Pairs {
		outgoing, incoming = out, in
	}
	for id := range before.Members {
		if id != incoming {
			if err := h.st.Revoke(h.ctx, id, "unavailable", h.clock.Now()); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if _, err := h.svc.projectPublish(h.ctx); err != nil {
		t.Fatal(err)
	}
	after, _, err := h.st.LatestSnapshot(h.ctx)
	if err != nil || after.Pairs[outgoing] != incoming {
		t.Fatalf("unrelated projection erased outstanding replacement: %+v %v", after.Pairs, err)
	}
}
