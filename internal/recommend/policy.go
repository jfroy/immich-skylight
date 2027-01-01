// Package recommend is the people-aware photo recommender: discovery,
// metadata/people eligibility, bounded analysis, the deterministic global
// planner and rotation schedule, and projection of two global Immich tags
// (candidates and publish). It never talks to Skylight: the existing sync
// engine delivers the publish tag, guarded by internal/managed.
package recommend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/inference"
	"github.com/jfroy/immich-skylight/internal/media"
	"github.com/jfroy/immich-skylight/internal/state"
)

// Scoring weights (tunable starting values; part of the decision hash).
var (
	qualityWeights    = [5]float64{.30, .25, .15, .20, .10} // sharpness, exposure, lighting, unobstructed, composition
	engagementWeights = [4]float64{.25, .30, .30, .15}      // smiling, play, interaction, visual interest
	baseWeights       = [2]float64{.70, .30}                // quality, engagement
)

// Policy is the validated, hashable recommendation policy.
type Policy struct {
	PersonIDs        []string `json:"person_ids"`
	PersonMatch      string   `json:"person_match"`
	Target           int      `json:"target"`
	RotationInterval string   `json:"rotation_interval"`
	RotationFraction float64  `json:"rotation_fraction"`
	MinResidence     string   `json:"min_residence"`
	RepeatCooldown   string   `json:"repeat_cooldown"`
	DayCap           int      `json:"day_cap"`
	MinQuality       float64  `json:"min_quality"`
	Weights          any      `json:"weights"`

	// Safety-relevant analysis identity: any change invalidates approvals.
	Architecture  string `json:"architecture"`
	ManifestHash  string `json:"manifest_hash"`
	VLMAnalyzer   string `json:"vlm_analyzer"`
	VLMModel      string `json:"vlm_model"`
	VLMRevision   string `json:"vlm_revision"`
	PromptVersion string `json:"prompt_version"`
	SchemaVersion int    `json:"schema_version"`
	Preprocess    string `json:"preprocess"`
	Rendition     string `json:"rendition"`
	UploadMaxEdge int    `json:"upload_max_edge"`
	VLMMaxEdge    int    `json:"vlm_max_edge"`
	MaxViews      int    `json:"max_views"`
}

// NewPolicy derives the policy from configuration and the loaded manifest.
func NewPolicy(r *config.Recommend, manifest *inference.Manifest) Policy {
	people := slices.Clone(r.PersonIDs)
	slices.Sort(people)
	p := Policy{
		PersonIDs: people, PersonMatch: string(r.PersonMatch), Target: r.TargetCount,
		RotationInterval: r.RotationInterval.String(), RotationFraction: r.RotationFraction,
		MinResidence: r.MinResidence.String(), RepeatCooldown: r.RepeatCooldown.String(),
		DayCap: r.DayCap, MinQuality: r.MinQuality,
		Weights:      map[string]any{"quality": qualityWeights, "engagement": engagementWeights, "base": baseWeights},
		Architecture: r.Inference.Architecture, PromptVersion: inference.PromptVersion, SchemaVersion: inference.SchemaVersion,
		Preprocess: media.PreprocessVersion, Rendition: string(r.Rendition), UploadMaxEdge: r.UploadMaxEdge,
		VLMMaxEdge: r.Inference.VLMMaxEdge, MaxViews: r.Inference.MaxViews,
	}
	if r.Inference.Enabled() {
		p.VLMAnalyzer, p.VLMModel, p.VLMRevision = "openai-compatible", r.Inference.Model, r.Inference.ModelRevision
	}
	if manifest != nil {
		p.ManifestHash = manifest.Hash
	}
	return p
}

func hashJSON(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12])
}

// Hash covers the entire policy.
func (p Policy) Hash() string { return hashJSON(p) }

// SafetyHash covers analysis identity: a change requires new clearance.
func (p Policy) SafetyHash() string {
	return hashJSON([]any{p.Architecture, p.ManifestHash, p.VLMAnalyzer, p.VLMModel, p.VLMRevision, p.PromptVersion,
		p.SchemaVersion, p.Preprocess, p.Rendition, p.UploadMaxEdge, p.VLMMaxEdge, p.MaxViews})
}

// DecisionHash covers everything that maps observations to a decision.
func (p Policy) DecisionHash() string {
	return hashJSON([]any{p.SafetyHash(), p.MinQuality, p.Weights})
}

// Scores computes quality, engagement and the base score from validated
// observations. Engagement is never required: quiet portraits qualify.
func Scores(a *inference.Assessment) (q, e, base float64) {
	qv := [5]float64{a.Quality.Sharpness, a.Quality.Exposure, a.Quality.Lighting, a.Quality.Unobstructed, a.Quality.Composition}
	ev := [4]float64{a.Engagement.Smiling, a.Engagement.PlayActivity, a.Engagement.Interaction, a.Engagement.VisualInterest}
	for i, w := range qualityWeights {
		q += w * qv[i]
	}
	for i, w := range engagementWeights {
		e += w * ev[i]
	}
	return q, e, baseWeights[0]*q + baseWeights[1]*e
}

// Decide maps a fused safety/content outcome and the VLM observations onto
// a candidate status. Both hard gates apply before any scoring: attractive
// design or smiling faces cannot override a rejection or hold. It returns
// ok=false for errors (retriable, not a decision).
func (p Policy) Decide(f inference.Fused) (d state.Decision, ok bool) {
	switch f.Result {
	case inference.Reject:
		if f.Category == inference.CategoryContent {
			return state.Decision{Status: state.StatusRejectedContent, ReasonCodes: f.Reasons}, true
		}
		return state.Decision{Status: state.StatusRejectedSafety, ReasonCodes: f.Reasons}, true
	case inference.Hold:
		return state.Decision{Status: state.StatusHeldReview, ReasonCodes: f.Reasons}, true
	case inference.Errored:
		return state.Decision{}, false
	}
	a := f.Assessment
	q, e, base := Scores(a)
	d = state.Decision{Quality: &q, Engagement: &e, Score: &base, ReasonCodes: a.ReasonCodes}
	var faults []string
	if a.Defects.SevereBlur {
		faults = append(faults, "severe_blur")
	}
	if a.Defects.SevereUnderexposure {
		faults = append(faults, "severe_underexposure")
	}
	if a.Defects.SevereOverexposure {
		faults = append(faults, "severe_overexposure")
	}
	if a.Defects.LensObstruction {
		faults = append(faults, "lens_obstruction")
	}
	switch {
	case len(faults) > 0:
		d.Status, d.ReasonCodes = state.StatusRejectedQuality, faults
	case q < p.MinQuality:
		d.Status, d.ReasonCodes = state.StatusRejectedQuality, []string{"low_quality"}
	default:
		d.Status = state.StatusEligible
	}
	return d, true
}

// Explain renders a short human explanation of a candidate's state.
func Explain(a state.Asset) string {
	reasons := strings.Join(a.ReasonCodes, ", ")
	switch a.Status {
	case state.StatusEligible:
		s := "Eligible: passed metadata, people, safety and content gates"
		if a.Score != nil {
			s += fmt.Sprintf("; score %.3f (quality %.3f, engagement %.3f)", *a.Score, deref(a.Quality), deref(a.Engagement))
		}
		return s + "."
	case state.StatusPendingMetadata:
		return "Waiting for Immich metadata (people/face recognition may be incomplete): " + reasons
	case state.StatusPendingAnalysis:
		return "Metadata-qualified; waiting for analysis."
	case state.StatusIneligiblePeople:
		return "No configured person recognized (per RECOMMEND_PERSON_MATCH). A later full sweep re-checks late face recognition."
	case state.StatusRejectedQuality:
		return "Rejected for quality: " + reasons
	case state.StatusRejectedSafety:
		return "Rejected by a required safety check: " + reasons + ". Safety rejections are never overridden by other models."
	case state.StatusRejectedContent:
		return "Rejected as unsuitable content (primary subject): " + reasons
	case state.StatusHeldReview:
		return "Held: a required check was uncertain, refused, failed or incomplete (" + reasons + "). Unknown safety is not approval."
	case state.StatusUnavailable:
		return "Not in scope: " + reasons
	}
	return a.Status
}

func deref(f *float64) float64 {
	if f == nil {
		return 0
	}
	return *f
}

// residence helpers

// dueEpoch returns the next rotation boundary strictly after now, given the
// anchor and interval, and whether a rotation is currently due.
func dueEpoch(anchor, next, now time.Time, interval time.Duration) (due bool, following time.Time) {
	if now.Before(next) {
		return false, next
	}
	// At most one catch-up rotation: advance to the first future boundary.
	k := now.Sub(anchor)/interval + 1
	return true, anchor.Add(k * interval)
}
