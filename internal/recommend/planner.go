package recommend

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jfroy/immich-skylight/internal/media"
)

// Plan kinds.
const (
	KindInitial      = "initial"
	KindRotation     = "rotation"
	KindRefill       = "refill"
	KindTargetChange = "target_change"
	KindRevocation   = "revocation"
)

// PlanCandidate is an eligible asset offered to the planner.
type PlanCandidate struct {
	ID          string
	Score       float64
	Digest      string
	Day         string // capture day (UTC fallback)
	CapturedAt  time.Time
	People      []string // configured people present
	DuplicateID string   // Immich duplicate group, if any
	PHash       string
	LastAdded   time.Time // confirmed publish-tag addition
	LastRemoved time.Time // confirmed publish-tag removal
	Times       int       // confirmed additions so far
}

// PlanActive is a current selection member.
type PlanActive struct {
	ID string
	// Since is the confirmed publish-tag addition time (zero if not yet
	// confirmed, which protects it from rotation).
	Since time.Time
}

// PlanInput is everything the pure planner needs.
type PlanInput struct {
	Kind             string
	Now              time.Time
	Target           int
	RotationFraction float64
	MinResidence     time.Duration
	Cooldown         time.Duration
	DayCap           int
	Seed             string // installation/policy/epoch seed for stable ties
	Eligible         []PlanCandidate
	Active           []PlanActive
}

// PlanChangeOut is one planned membership change.
type PlanChangeOut struct {
	ID     string
	Reason string
	Urgent bool
	Pair   string
	Score  float64
	Digest string
}

// PlanOutput is the deterministic global plan.
type PlanOutput struct {
	Desired   []PlanCandidate
	Adds      []PlanChangeOut
	Removes   []PlanChangeOut
	Shortfall int
	Warnings  []string
}

// Near-duplicate grouping: same Immich duplicate group, or perceptual hashes
// within this Hamming distance captured within this window. Similar-looking
// photos years apart are not grouped by hash alone.
const (
	nearDupDistance = 6
	nearDupWindow   = 10 * time.Minute
)

// Plan computes one global desired set shared by every frame. Safety,
// people, quality and exact-duplicate gates are never relaxed: only soft
// diversity preferences are, and a shortfall is reported rather than filled
// with ineligible photos.
func Plan(in PlanInput) PlanOutput {
	var out PlanOutput
	elig := map[string]PlanCandidate{}
	cands := slices.Clone(in.Eligible)
	slices.SortFunc(cands, func(a, b PlanCandidate) int { return cmp.Compare(a.ID, b.ID) })
	for _, c := range cands {
		elig[c.ID] = c
	}
	cluster := clusters(cands)

	// 1. Active members that lost eligibility are urgent removals.
	var keep []PlanCandidate
	since := map[string]time.Time{}
	for _, a := range sortedActive(in.Active) {
		c, ok := elig[a.ID]
		if !ok {
			out.Removes = append(out.Removes, PlanChangeOut{ID: a.ID, Reason: "revoked", Urgent: true})
			continue
		}
		keep = append(keep, c)
		since[a.ID] = a.Since
	}

	// 2. Exact/near duplicates among kept members: keep the best-ranked.
	keep = dedupeKeep(keep, cluster, &out)

	// 3. Shrink on target decrease: evict lowest priority, no replacement.
	if len(keep) > in.Target {
		ranked := slices.Clone(keep)
		slices.SortFunc(ranked, func(a, b PlanCandidate) int {
			return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.ID, b.ID))
		})
		for _, c := range ranked[in.Target:] {
			out.Removes = append(out.Removes, PlanChangeOut{ID: c.ID, Reason: "shrink", Urgent: true, Score: c.Score})
		}
		keepSet := map[string]bool{}
		for _, c := range ranked[:in.Target] {
			keepSet[c.ID] = true
		}
		keep = slices.DeleteFunc(keep, func(c PlanCandidate) bool { return !keepSet[c.ID] })
	}

	// Pool: eligible, unselected, outside cooldown, not duplicating a kept
	// member's cluster.
	selected := newSelection(in.DayCap)
	for _, c := range keep {
		selected.add(c, cluster[c.ID])
	}
	var pool []PlanCandidate
	for _, c := range cands {
		if selected.ids[c.ID] || selected.clusters[cluster[c.ID]] {
			continue
		}
		if !c.LastRemoved.IsZero() && in.Now.Sub(c.LastRemoved) < in.Cooldown {
			continue
		}
		pool = append(pool, c)
	}

	// 4. Fill vacancies immediately.
	vacancies := in.Target - len(keep)
	fills := selected.pick(pool, cluster, vacancies, in.Seed, in.Now)
	for _, c := range fills {
		out.Adds = append(out.Adds, PlanChangeOut{ID: c.ID, Reason: "fill", Score: c.Score, Digest: c.Digest})
	}
	pool = remaining(pool, selected, cluster)

	// 5. Weekly rotation of a full set: replace up to ceil(N·fraction)
	// members that met the minimum residence; newly filled slots are
	// protected this epoch.
	if in.Kind == KindRotation && vacancies <= 0 {
		k := int(math.Ceil(float64(in.Target) * in.RotationFraction))
		var outgoing []PlanCandidate
		for _, c := range keep {
			s := since[c.ID]
			if !s.IsZero() && in.Now.Sub(s) >= in.MinResidence {
				outgoing = append(outgoing, c)
			}
		}
		// Prefer the longest-resident, lower-ranked, over-represented.
		slices.SortFunc(outgoing, func(a, b PlanCandidate) int {
			return cmp.Or(
				since[a.ID].Compare(since[b.ID]),
				cmp.Compare(selected.overrep(a), selected.overrep(b))*-1,
				cmp.Compare(a.Score, b.Score),
				cmp.Compare(tie(in.Seed, a.ID), tie(in.Seed, b.ID)),
			)
		})
		outgoing = outgoing[:min(k, len(outgoing))]
		// Remove the outgoing members from diversity counts before picking
		// replacements, then pair one-to-one.
		for _, c := range outgoing {
			selected.remove(c, cluster[c.ID])
		}
		repl := selected.pick(pool, cluster, len(outgoing), in.Seed, in.Now)
		// Put back outgoing members that have no replacement.
		for i, c := range outgoing {
			if i >= len(repl) {
				selected.add(c, cluster[c.ID])
				continue
			}
			r := repl[i]
			out.Adds = append(out.Adds, PlanChangeOut{ID: r.ID, Reason: "rotation", Pair: c.ID, Score: r.Score, Digest: r.Digest})
			out.Removes = append(out.Removes, PlanChangeOut{ID: c.ID, Reason: "rotation", Pair: r.ID, Score: c.Score})
		}
		if len(repl) < len(outgoing) {
			out.Warnings = append(out.Warnings, fmt.Sprintf("rotation replaced %d of %d eligible outgoing photos: not enough eligible unselected candidates outside the cooldown", len(repl), len(outgoing)))
		}
	}

	for _, id := range selected.order {
		out.Desired = append(out.Desired, elig[id])
	}
	slices.SortFunc(out.Desired, func(a, b PlanCandidate) int { return cmp.Compare(a.ID, b.ID) })
	if n := len(out.Desired); n < in.Target {
		out.Shortfall = in.Target - n
		out.Warnings = append(out.Warnings, fmt.Sprintf("shortfall: %d eligible photos for a target of %d; standards are not lowered to fill it", n, in.Target))
	}
	return out
}

func sortedActive(a []PlanActive) []PlanActive {
	s := slices.Clone(a)
	slices.SortFunc(s, func(x, y PlanActive) int { return cmp.Compare(x.ID, y.ID) })
	return s
}

func dedupeKeep(keep []PlanCandidate, cluster map[string]string, out *PlanOutput) []PlanCandidate {
	best := map[string]PlanCandidate{}
	for _, c := range keep {
		k := cluster[c.ID]
		if b, ok := best[k]; !ok || c.Score > b.Score || c.Score == b.Score && c.ID < b.ID {
			best[k] = c
		}
	}
	var res []PlanCandidate
	for _, c := range keep {
		if best[cluster[c.ID]].ID == c.ID {
			res = append(res, c)
		} else {
			out.Removes = append(out.Removes, PlanChangeOut{ID: c.ID, Reason: "duplicate", Urgent: true, Score: c.Score})
		}
	}
	return res
}

// clusters groups exact and near duplicates (union-find).
func clusters(cands []PlanCandidate) map[string]string {
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}
	union := func(a, b string) {
		ra, rb := find(a), find(b)
		if ra == rb {
			return
		}
		if ra < rb {
			parent[rb] = ra
		} else {
			parent[ra] = rb
		}
	}
	byDup := map[string]string{}
	byDay := map[string][]PlanCandidate{}
	for _, c := range cands {
		parent[c.ID] = c.ID
		byDay[c.Day] = append(byDay[c.Day], c)
	}
	for _, c := range cands {
		if c.DuplicateID != "" {
			if o, ok := byDup[c.DuplicateID]; ok {
				union(o, c.ID)
			} else {
				byDup[c.DuplicateID] = c.ID
			}
		}
	}
	for _, day := range byDay {
		for i := range day {
			for j := i + 1; j < len(day); j++ {
				a, b := day[i], day[j]
				if a.PHash == "" || b.PHash == "" || a.CapturedAt.IsZero() || b.CapturedAt.IsZero() {
					continue
				}
				dt := a.CapturedAt.Sub(b.CapturedAt)
				if dt < 0 {
					dt = -dt
				}
				if dt <= nearDupWindow && media.HashDistance(a.PHash, b.PHash) <= nearDupDistance {
					union(a.ID, b.ID)
				}
			}
		}
	}
	out := map[string]string{}
	for _, c := range cands {
		out[c.ID] = find(c.ID)
	}
	return out
}

type selection struct {
	dayCap   int
	ids      map[string]bool
	clusters map[string]bool
	days     map[string]int
	people   map[string]int
	byID     map[string]PlanCandidate
	order    []string
}

func newSelection(dayCap int) *selection {
	return &selection{dayCap: max(dayCap, 1), ids: map[string]bool{}, clusters: map[string]bool{}, days: map[string]int{}, people: map[string]int{}, byID: map[string]PlanCandidate{}}
}

func (s *selection) add(c PlanCandidate, cl string) {
	s.ids[c.ID], s.clusters[cl] = true, true
	s.days[c.Day]++
	for _, p := range c.People {
		s.people[p]++
	}
	s.byID[c.ID] = c
	s.order = append(s.order, c.ID)
}

func (s *selection) remove(c PlanCandidate, cl string) {
	delete(s.ids, c.ID)
	delete(s.clusters, cl)
	s.days[c.Day]--
	for _, p := range c.People {
		s.people[p]--
	}
	delete(s.byID, c.ID)
	s.order = slices.DeleteFunc(s.order, func(id string) bool { return id == c.ID })
}

// overrep measures how represented a candidate's day and people already are.
func (s *selection) overrep(c PlanCandidate) int {
	n := s.days[c.Day]
	for _, p := range c.People {
		n += s.people[p]
	}
	return n
}

// adjusted is the greedy objective: score minus soft diversity penalties,
// plus a preference for never- or least-recently-selected photos.
func (s *selection) adjusted(c PlanCandidate, now time.Time, strictDays bool) (float64, bool) {
	over := s.days[c.Day] - s.dayCap + 1
	if strictDays && over > 0 {
		return 0, false
	}
	v := c.Score
	if over > 0 {
		v -= 0.15 * float64(over)
	}
	if len(c.People) > 0 {
		minRep := math.MaxInt
		for _, p := range c.People {
			minRep = min(minRep, s.people[p])
		}
		// Group photos covering an under-represented person are preferred.
		v -= 0.01 * float64(minRep)
	}
	switch {
	case c.Times == 0:
		v += 0.05
	case !c.LastRemoved.IsZero():
		v += min(0.05, 0.05*now.Sub(c.LastRemoved).Hours()/(24*365))
	}
	return v, true
}

// pick greedily chooses up to n candidates: first honoring the per-day soft
// cap, then relaxing only that soft preference.
func (s *selection) pick(pool []PlanCandidate, cluster map[string]string, n int, seed string, now time.Time) []PlanCandidate {
	var picked []PlanCandidate
	for _, strict := range []bool{true, false} {
		for len(picked) < n {
			best, bestV := -1, 0.0
			for i, c := range pool {
				if s.ids[c.ID] || s.clusters[cluster[c.ID]] {
					continue
				}
				v, ok := s.adjusted(c, now, strict)
				if !ok {
					continue
				}
				if best < 0 || v > bestV || v == bestV && tie(seed, c.ID) < tie(seed, pool[best].ID) {
					best, bestV = i, v
				}
			}
			if best < 0 {
				break
			}
			c := pool[best]
			s.add(c, cluster[c.ID])
			picked = append(picked, c)
		}
	}
	return picked
}

func remaining(pool []PlanCandidate, s *selection, cluster map[string]string) []PlanCandidate {
	return slices.DeleteFunc(slices.Clone(pool), func(c PlanCandidate) bool { return s.ids[c.ID] || s.clusters[cluster[c.ID]] })
}

// tie is a stable per-seed tiebreaker.
func tie(seed, id string) uint64 {
	h := sha256.Sum256([]byte(seed + "\x00" + id))
	return binary.BigEndian.Uint64(h[:8])
}
