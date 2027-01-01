package recommend

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

func pool(n int, seed uint64) []PlanCandidate {
	r := rand.New(rand.NewPCG(seed, 1))
	var out []PlanCandidate
	for i := range n {
		day := t0.AddDate(0, 0, -(i / 3)) // three photos per day
		out = append(out, PlanCandidate{
			ID: fmt.Sprintf("a%05d", i), Score: 0.5 + r.Float64()/2, Digest: fmt.Sprintf("d%05d", i),
			Day: day.Format("2006-01-02"), CapturedAt: day.Add(time.Duration(i%3) * time.Hour),
			People: []string{[]string{"p1", "p2"}[i%2]},
		})
	}
	return out
}

func ids(cs []PlanCandidate) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.ID)
	}
	return out
}

func activeFrom(out PlanOutput, since time.Time) []PlanActive {
	var a []PlanActive
	for _, c := range out.Desired {
		a = append(a, PlanActive{ID: c.ID, Since: since})
	}
	return a
}

func baseInput(kind string, eligible []PlanCandidate) PlanInput {
	return PlanInput{Kind: kind, Now: t0, Target: 200, RotationFraction: 0.25, MinResidence: 168 * time.Hour,
		Cooldown: 672 * time.Hour, DayCap: 5, Seed: "install/policy/1", Eligible: eligible}
}

func TestPlanInitialFill(t *testing.T) {
	for _, n := range []int{150, 200, 212, 450} {
		out := Plan(baseInput(KindInitial, pool(n, 1)))
		want := min(n, 200)
		if len(out.Desired) != want || len(out.Adds) != want || len(out.Removes) != 0 {
			t.Errorf("n=%d: desired %d adds %d removes %d", n, len(out.Desired), len(out.Adds), len(out.Removes))
		}
		if n < 200 && out.Shortfall != 200-n {
			t.Errorf("n=%d: shortfall %d", n, out.Shortfall)
		}
		if n >= 200 && out.Shortfall != 0 {
			t.Errorf("n=%d: unexpected shortfall", n)
		}
		seen := map[string]bool{}
		for _, c := range out.Desired {
			if seen[c.ID] {
				t.Fatalf("duplicate %s", c.ID)
			}
			seen[c.ID] = true
		}
	}
}

func TestPlanDeterministic(t *testing.T) {
	in := baseInput(KindInitial, pool(450, 7))
	a := Plan(in)
	shuffled := slices.Clone(in.Eligible)
	rand.New(rand.NewPCG(9, 9)).Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
	in.Eligible = shuffled
	b := Plan(in)
	if !slices.Equal(ids(a.Desired), ids(b.Desired)) {
		t.Fatal("plan depends on input order")
	}
	in.Seed = "other-install/policy/1"
	c := Plan(in)
	if len(c.Desired) != len(a.Desired) {
		t.Fatal("seed changed size")
	}
}

func TestPlanNoMidweekChurnWhenFull(t *testing.T) {
	eligible := pool(450, 2)
	first := Plan(baseInput(KindInitial, eligible))
	in := baseInput(KindRefill, eligible)
	in.Active = activeFrom(first, t0)
	in.Now = t0.Add(72 * time.Hour)
	out := Plan(in)
	if len(out.Adds) != 0 || len(out.Removes) != 0 {
		t.Fatalf("refill of a full set churned: +%d -%d", len(out.Adds), len(out.Removes))
	}
}

func TestPlanWeeklyRotation(t *testing.T) {
	eligible := pool(450, 3)
	first := Plan(baseInput(KindInitial, eligible))
	in := baseInput(KindRotation, eligible)
	in.Active = activeFrom(first, t0)
	in.Now = t0.Add(168 * time.Hour)
	out := Plan(in)
	if len(out.Adds) != 50 || len(out.Removes) != 50 {
		t.Fatalf("25%% rotation: +%d -%d", len(out.Adds), len(out.Removes))
	}
	if len(out.Desired) != 200 {
		t.Fatalf("desired %d", len(out.Desired))
	}
	// Every routine removal is paired with an addition, and vice versa.
	pairs := map[string]string{}
	for _, r := range out.Removes {
		if r.Urgent || r.Pair == "" {
			t.Fatalf("routine removal without pair: %+v", r)
		}
		pairs[r.ID] = r.Pair
	}
	for _, a := range out.Adds {
		if pairs[a.Pair] != a.ID {
			t.Fatalf("unpaired addition %+v", a)
		}
	}
	// 100% rotation replaces everything when inventory allows.
	in.RotationFraction = 1
	out = Plan(in)
	if len(out.Adds) != 200 || len(out.Removes) != 200 {
		t.Fatalf("100%% rotation: +%d -%d", len(out.Adds), len(out.Removes))
	}
	// Minimum residence protects recently confirmed members.
	in.RotationFraction = 0.25
	in.Now = t0.Add(24 * time.Hour)
	if out := Plan(in); len(out.Removes) != 0 {
		t.Fatalf("rotation before minimum residence removed %d", len(out.Removes))
	}
}

func TestPlanRotationScarceInventoryAndCooldown(t *testing.T) {
	// Exactly 200 eligible: no meaningful turnover.
	eligible := pool(200, 4)
	first := Plan(baseInput(KindInitial, eligible))
	in := baseInput(KindRotation, eligible)
	in.Active = activeFrom(first, t0)
	in.Now = t0.Add(168 * time.Hour)
	if out := Plan(in); len(out.Adds) != 0 || len(out.Removes) != 0 || len(out.Warnings) == 0 {
		t.Fatalf("no replacements available but changed: +%d -%d %v", len(out.Adds), len(out.Removes), out.Warnings)
	}
	// 212 eligible: only 12 replacements exist.
	eligible = pool(212, 4)
	first = Plan(baseInput(KindInitial, eligible))
	in = baseInput(KindRotation, eligible)
	in.Active = activeFrom(first, t0)
	in.Now = t0.Add(168 * time.Hour)
	if out := Plan(in); len(out.Adds) != 12 || len(out.Removes) != 12 {
		t.Fatalf("212 pool: +%d -%d", len(out.Adds), len(out.Removes))
	}
	// Recently removed photos respect the 28-day cooldown.
	for i := range eligible {
		if !slices.Contains(ids(first.Desired), eligible[i].ID) {
			eligible[i].LastRemoved = in.Now.Add(-24 * time.Hour)
		}
	}
	in.Eligible = eligible
	if out := Plan(in); len(out.Adds) != 0 {
		t.Fatalf("cooldown ignored: %d adds", len(out.Adds))
	}
	for i := range eligible {
		eligible[i].LastRemoved = in.Now.Add(-700 * time.Hour)
	}
	if out := Plan(in); len(out.Adds) != 12 {
		t.Fatalf("cooldown elapsed: %d adds", len(out.Adds))
	}
}

func TestPlanRevocationAndShrink(t *testing.T) {
	eligible := pool(300, 5)
	first := Plan(baseInput(KindInitial, eligible))
	active := activeFrom(first, t0)
	// Revoke 10 active members: they are urgent removals and vacancies fill.
	revoked := map[string]bool{}
	for _, a := range active[:10] {
		revoked[a.ID] = true
	}
	var remaining []PlanCandidate
	for _, c := range eligible {
		if !revoked[c.ID] {
			remaining = append(remaining, c)
		}
	}
	in := baseInput(KindRefill, remaining)
	in.Active = active
	out := Plan(in)
	urgent := 0
	for _, r := range out.Removes {
		if r.Urgent && r.Reason == "revoked" {
			urgent++
			if !revoked[r.ID] {
				t.Fatalf("non-revoked removal %s", r.ID)
			}
		}
	}
	if urgent != 10 || len(out.Adds) != 10 || len(out.Desired) != 200 {
		t.Fatalf("revocation refill: urgent %d adds %d desired %d", urgent, len(out.Adds), len(out.Desired))
	}
	// Target decrease evicts the lowest-priority members without waiting.
	in = baseInput(KindTargetChange, eligible)
	in.Active = active
	in.Target = 150
	out = Plan(in)
	if len(out.Removes) != 50 || len(out.Adds) != 0 || len(out.Desired) != 150 {
		t.Fatalf("shrink: -%d +%d desired %d", len(out.Removes), len(out.Adds), len(out.Desired))
	}
	for _, r := range out.Removes {
		if !r.Urgent || r.Reason != "shrink" {
			t.Fatalf("shrink removal %+v", r)
		}
	}
	// Target increase fills immediately.
	in.Target = 250
	out = Plan(in)
	if len(out.Adds) != 50 || len(out.Removes) != 0 {
		t.Fatalf("grow: +%d -%d", len(out.Adds), len(out.Removes))
	}
}

func TestPlanDuplicatesAndDiversity(t *testing.T) {
	var eligible []PlanCandidate
	// One burst of 20 near-identical photos on one day, plus 30 distinct days.
	for i := range 20 {
		eligible = append(eligible, PlanCandidate{ID: fmt.Sprintf("burst%02d", i), Score: 0.99 - float64(i)/1000, Digest: fmt.Sprintf("b%d", i),
			Day: "2026-08-01", CapturedAt: t0.Add(time.Duration(i) * time.Second), PHash: "ffffffffffffffff"})
	}
	for i := range 30 {
		eligible = append(eligible, PlanCandidate{ID: fmt.Sprintf("day%02d", i), Score: 0.7, Digest: fmt.Sprintf("x%d", i),
			Day: t0.AddDate(0, 0, -i).Format("2006-01-02"), CapturedAt: t0.AddDate(0, 0, -i), PHash: fmt.Sprintf("%016x", uint64(i)*0x0101010101010101)})
	}
	in := baseInput(KindInitial, eligible)
	in.Target = 10
	out := Plan(in)
	burst := 0
	for _, c := range out.Desired {
		if c.Day == "2026-08-01" {
			burst++
		}
	}
	if burst != 1 {
		t.Fatalf("near-duplicate burst contributed %d photos", burst)
	}
	if out.Desired[0].ID == "" || len(out.Desired) != 10 {
		t.Fatalf("desired %v", ids(out.Desired))
	}
	// Immich duplicate groups collapse too, keeping the higher score.
	eligible = []PlanCandidate{
		{ID: "x1", Score: 0.9, Day: "d1", DuplicateID: "dup"},
		{ID: "x2", Score: 0.95, Day: "d2", DuplicateID: "dup"},
		{ID: "x3", Score: 0.5, Day: "d3"},
	}
	in = baseInput(KindInitial, eligible)
	in.Target = 3
	out = Plan(in)
	if got := ids(out.Desired); !slices.Equal(got, []string{"x2", "x3"}) || out.Shortfall != 1 {
		t.Fatalf("exact duplicates: %v shortfall %d", got, out.Shortfall)
	}
}

func TestPlanSoftDayCapRelaxesOnlyWhenScarce(t *testing.T) {
	var eligible []PlanCandidate
	for i := range 12 {
		eligible = append(eligible, PlanCandidate{ID: fmt.Sprintf("s%02d", i), Score: 0.9, Day: "2026-01-01",
			CapturedAt: t0.Add(time.Duration(i) * time.Hour)})
	}
	for i := range 5 {
		eligible = append(eligible, PlanCandidate{ID: fmt.Sprintf("o%02d", i), Score: 0.6, Day: fmt.Sprintf("2026-02-%02d", i+1),
			CapturedAt: t0.AddDate(0, 0, i)})
	}
	in := baseInput(KindInitial, eligible)
	in.Target = 10
	out := Plan(in)
	same := 0
	for _, c := range out.Desired {
		if c.Day == "2026-01-01" {
			same++
		}
	}
	if same != 5 || len(out.Desired) != 10 {
		t.Fatalf("soft cap: same-day %d of %d", same, len(out.Desired))
	}
	in.Target = 17
	out = Plan(in)
	if len(out.Desired) != 17 || out.Shortfall != 0 {
		t.Fatalf("relaxation when scarce: %d shortfall %d", len(out.Desired), out.Shortfall)
	}
}

func TestDueEpochCatchUp(t *testing.T) {
	anchor := t0
	interval := 168 * time.Hour
	due, next := dueEpoch(anchor, anchor.Add(interval), anchor.Add(time.Hour), interval)
	if due || !next.Equal(anchor.Add(interval)) {
		t.Fatalf("not due: %v %v", due, next)
	}
	// Three missed epochs produce one catch-up and the next future boundary.
	now := anchor.Add(3*interval + time.Hour)
	due, next = dueEpoch(anchor, anchor.Add(interval), now, interval)
	if !due || !next.Equal(anchor.Add(4*interval)) {
		t.Fatalf("catch-up: %v %v", due, next)
	}
}

func TestPlanETag(t *testing.T) {
	id := "11111111-2222-3333-4444-555555555555"
	etag := fmt.Sprintf(`"%s.%d"`, id, 42)
	if rev, ok := ParsePlanETag(id, etag); !ok || rev != 42 {
		t.Fatalf("parse: %d %v", rev, ok)
	}
	if _, ok := ParsePlanETag("other", etag); ok {
		t.Fatal("wrong plan accepted")
	}
	for _, bad := range []string{"", `"x"`, id + ".1", `"` + id + `.x"`} {
		if _, ok := ParsePlanETag(id, bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}
