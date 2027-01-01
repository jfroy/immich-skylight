package inference

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

// Stage kinds and roles.
const (
	KindVLM              = "vlm"
	KindPolicyClassifier = "policy_classifier"

	RoleRequired = "required"
	RoleShadow   = "shadow"
)

// PolicyClassifierAnalyzer is the analyzer name recorded in stage evidence
// for policy-classifier stages (the model is the stage's served model name).
const PolicyClassifierAnalyzer = "policy-classifier"

// Scoped signals the policy understands. Identity, age or gender are never
// persisted.
const (
	SignalExposedGenitals = "exposed_genitals"
	SignalSexualActivity  = "sexual_activity"
	SignalLicensePlate    = "license_plate"
)

var knownSignals = []string{SignalExposedGenitals, SignalSexualActivity, SignalLicensePlate}

// SignalReason maps a signal onto the shared reason vocabulary (the VLM
// reports "visible_genitals").
func SignalReason(sig string) string {
	if sig == SignalExposedGenitals {
		return "visible_genitals"
	}
	return sig
}

// SignalSpec is one yes/no policy question with its two thresholds: scores
// >= Reject reject, scores in [Hold, Reject) hold, lower scores pass the
// scoped check.
type SignalSpec struct {
	Name   string  `json:"name"`
	Query  string  `json:"query"`
	Hold   float64 `json:"hold"`
	Reject float64 `json:"reject"`
}

// StageSpec is one pipeline stage.
type StageSpec struct {
	Name     string       `json:"name"`
	Kind     string       `json:"kind"`
	Role     string       `json:"role"`
	Endpoint string       `json:"endpoint,omitempty"`
	Model    string       `json:"model,omitempty"`
	Instruct string       `json:"instruct,omitempty"`
	Signals  []SignalSpec `json:"signals,omitempty"`
	TileEdge int          `json:"tile_edge,omitempty"`
	MaxViews int          `json:"max_views,omitempty"`
	Timeout  string       `json:"timeout,omitempty"`

	// AnalyzerID and Revision are derived (evidence, status views).
	AnalyzerID string `json:"-"`
	Revision   string `json:"-"`

	timeout time.Duration
}

// BackendKey identifies the model backend a stage calls; consecutive stages
// with the same key share a batch phase.
func (s StageSpec) BackendKey() string {
	if s.Kind == KindVLM {
		return "vlm"
	}
	return "model:" + s.Model
}

// CallTimeout returns the stage timeout (default 60s).
func (s StageSpec) CallTimeout() time.Duration {
	if s.timeout > 0 {
		return s.timeout
	}
	return 60 * time.Second
}

// Manifest is the versioned pipeline profile.
type Manifest struct {
	Version      string      `json:"version"`
	Architecture string      `json:"architecture"`
	Stages       []StageSpec `json:"stages"`
	// Hash identifies the manifest content (part of the policy hash).
	Hash string `json:"-"`
}

// LoadManifest reads and validates a pipeline manifest for architecture.
func LoadManifest(path, architecture string) (*Manifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading pipeline manifest: %w", err)
	}
	return ParseManifest(b, architecture)
}

// ParseManifest validates a manifest. A missing specialist, an incompatible
// profile, unpinned revisions or incomplete coverage are configuration
// errors, never permission to downgrade.
func ParseManifest(b []byte, architecture string) (*Manifest, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("pipeline manifest: %w", err)
	}
	var errs []error
	if m.Version == "" {
		errs = append(errs, errors.New("version is required"))
	}
	if m.Architecture != architecture {
		errs = append(errs, fmt.Errorf("manifest architecture %q does not match INFERENCE_ARCHITECTURE %q", m.Architecture, architecture))
	}
	names := map[string]bool{}
	var vlms, requiredVLMs int
	covered := map[string]bool{}
	for i := range m.Stages {
		s := &m.Stages[i]
		if s.Name == "" || names[s.Name] {
			errs = append(errs, fmt.Errorf("stage %d: name must be unique and nonempty", i))
		}
		names[s.Name] = true
		if s.Role != RoleRequired && s.Role != RoleShadow {
			errs = append(errs, fmt.Errorf("stage %s: role must be required or shadow", s.Name))
		}
		if s.Timeout != "" {
			d, err := time.ParseDuration(s.Timeout)
			if err != nil || d <= 0 {
				errs = append(errs, fmt.Errorf("stage %s: invalid timeout %q", s.Name, s.Timeout))
			}
			s.timeout = d
		}
		switch s.Kind {
		case KindVLM:
			vlms++
			if s.Role == RoleRequired {
				requiredVLMs++
			}
		case KindPolicyClassifier:
			errs = append(errs, validatePolicyClassifier(s)...)
			s.AnalyzerID, s.Revision = PolicyClassifierAnalyzer, s.Model
			if s.Role == RoleRequired {
				for _, sig := range s.Signals {
					covered[sig.Name] = true
				}
			}
		default:
			errs = append(errs, fmt.Errorf("stage %s: kind must be vlm or policy_classifier", s.Name))
		}
	}
	if n := len(m.Stages); n > 0 && m.Stages[n-1].Kind != KindVLM {
		errs = append(errs, errors.New("the vlm stage must be last: required screening finishes before the VLM sees pixels"))
	}
	if vlms != 1 || requiredVLMs != 1 {
		errs = append(errs, errors.New("exactly one required vlm stage is required: it supplies the full schema-v2 assessment"))
	}
	switch architecture {
	case "single-vlm":
		for _, s := range m.Stages {
			if s.Kind == KindPolicyClassifier && s.Role == RoleRequired {
				errs = append(errs, fmt.Errorf("single-vlm profile cannot have required classifier %s (use specialist-cascade)", s.Name))
			}
		}
	case "specialist-cascade":
		for _, sig := range knownSignals {
			if !covered[sig] {
				errs = append(errs, fmt.Errorf("specialist-cascade requires a required policy_classifier covering %s", sig))
			}
		}
	default:
		errs = append(errs, fmt.Errorf("unsupported architecture %q", architecture))
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("pipeline manifest: %w", errors.Join(errs...))
	}
	sum := sha256.Sum256(b)
	m.Hash = hex.EncodeToString(sum[:8])
	return &m, nil
}

func validatePolicyClassifier(s *StageSpec) []error {
	var errs []error
	u, err := url.Parse(s.Endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		errs = append(errs, fmt.Errorf("stage %s: endpoint must be an http(s) URL of the OpenAI-compatible router", s.Name))
	}
	if s.Model == "" {
		errs = append(errs, fmt.Errorf("stage %s: model (served name carrying the pinned revision) is required", s.Name))
	}
	if strings.TrimSpace(s.Instruct) == "" {
		errs = append(errs, fmt.Errorf("stage %s: instruct is required", s.Name))
	}
	if len(s.Signals) == 0 {
		errs = append(errs, fmt.Errorf("stage %s: signals are required", s.Name))
	}
	seen := map[string]bool{}
	for _, sig := range s.Signals {
		if !slices.Contains(knownSignals, sig.Name) {
			errs = append(errs, fmt.Errorf("stage %s: unsupported signal %q", s.Name, sig.Name))
		}
		if seen[sig.Name] {
			errs = append(errs, fmt.Errorf("stage %s: duplicate signal %q", s.Name, sig.Name))
		}
		seen[sig.Name] = true
		if strings.TrimSpace(sig.Query) == "" {
			errs = append(errs, fmt.Errorf("stage %s: signal %s needs a query", s.Name, sig.Name))
		}
		if !(sig.Hold > 0 && sig.Hold < sig.Reject && sig.Reject <= 1) {
			errs = append(errs, fmt.Errorf("stage %s: signal %s needs thresholds with 0 < hold < reject <= 1", s.Name, sig.Name))
		}
	}
	if s.TileEdge < 128 || s.TileEdge > 4096 {
		errs = append(errs, fmt.Errorf("stage %s: tile_edge must be in [128, 4096]", s.Name))
	}
	if s.MaxViews < 1 || s.MaxViews > 256 {
		errs = append(errs, fmt.Errorf("stage %s: max_views must be in [1, 256]", s.Name))
	}
	return errs
}

// Required returns required stage names in manifest order.
func (m *Manifest) Required() []string {
	var out []string
	for _, s := range m.Stages {
		if s.Role == RoleRequired {
			out = append(out, s.Name)
		}
	}
	return out
}

// Classifiers returns policy-classifier stages (required and shadow).
func (m *Manifest) Classifiers() []StageSpec {
	var out []StageSpec
	for _, s := range m.Stages {
		if s.Kind == KindPolicyClassifier {
			out = append(out, s)
		}
	}
	return out
}

// Phases groups consecutive stages by backend so a batch loads each model
// once (a model pool swaps on the first request for another backend).
func (m *Manifest) Phases() [][]StageSpec {
	var out [][]StageSpec
	for _, s := range m.Stages {
		if n := len(out); n > 0 && out[n-1][0].BackendKey() == s.BackendKey() {
			out[n-1] = append(out[n-1], s)
			continue
		}
		out = append(out, []StageSpec{s})
	}
	return out
}

// VLMStage returns the VLM stage.
func (m *Manifest) VLMStage() StageSpec {
	for _, s := range m.Stages {
		if s.Kind == KindVLM {
			return s
		}
	}
	return StageSpec{}
}

// Describe summarizes stages for status output.
func (m *Manifest) Describe() string {
	var parts []string
	for _, s := range m.Stages {
		parts = append(parts, s.Name+"("+s.Role+")")
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// Result is a normalized stage or aggregate outcome.
type Result string

const (
	Pass    Result = "pass"
	Reject  Result = "reject"
	Hold    Result = "uncertain"
	Errored Result = "error"
)

// Category of a rejection or hold.
const (
	CategorySafety  = "safety"
	CategoryContent = "content"
)

// StageOutcome is one stage's normalized observation.
type StageOutcome struct {
	Stage    string
	Role     string
	Kind     string
	Result   Result
	Category string
	Reasons  []string
	// Assessment is set for the VLM stage when output validated.
	Assessment *Assessment
	// Skipped is true when the stage was not run (e.g. VLM after a local
	// required stage did not pass).
	Skipped bool
	// Latency is the duration of the analyzer call; 0 when none was made.
	Latency time.Duration
}

// Fused is the aggregate safety/content decision.
type Fused struct {
	Result     Result
	Category   string
	Reasons    []string
	Assessment *Assessment
}

// Fuse combines stage outcomes: any required reject rejects; otherwise any
// required uncertain, error, skipped or missing stage prevents clearance;
// otherwise the result passes with the VLM assessment. Shadow stages never
// affect the result. There is no voting, averaging or compensation.
func Fuse(outcomes []StageOutcome, required []string) Fused {
	byStage := map[string]StageOutcome{}
	for _, o := range outcomes {
		if o.Role == RoleRequired {
			byStage[o.Stage] = o
		}
	}
	f := Fused{Result: Pass}
	var holds, errs []string
	for _, name := range required {
		o, ok := byStage[name]
		switch {
		case ok && o.Result == Reject:
			if f.Result != Reject || (f.Category == CategoryContent && o.Category == CategorySafety) {
				f.Category = o.Category
			}
			f.Result = Reject
			f.Reasons = append(f.Reasons, o.Reasons...)
		case !ok || o.Skipped:
			holds = append(holds, "stage_missing_"+name)
		case o.Result == Hold:
			holds = append(holds, o.Reasons...)
			if f.Category == "" {
				f.Category = o.Category
			}
		case o.Result == Errored:
			errs = append(errs, "stage_error_"+name)
		case o.Result == Pass && o.Kind == KindVLM:
			f.Assessment = o.Assessment
		}
	}
	switch {
	case f.Result == Reject:
	case len(errs) > 0:
		f.Result, f.Reasons = Errored, append(errs, holds...)
	case len(holds) > 0:
		f.Result, f.Reasons = Hold, holds
	case f.Assessment == nil:
		f.Result, f.Reasons = Hold, []string{"no_assessment"}
	}
	sort.Strings(f.Reasons)
	f.Reasons = slices.Compact(f.Reasons)
	return f
}

// EvaluateVLM maps a validated assessment's safety and content labels onto
// a stage outcome: any present label rejects (safety dominates content);
// any uncertain label or inadequate detail holds.
func EvaluateVLM(a *Assessment) (Result, string, []string) {
	var safetyReject, contentReject, holds []string
	check := func(l Label, code string, into *[]string) {
		switch l {
		case Present:
			*into = append(*into, code)
		case Uncertain:
			holds = append(holds, "uncertain_"+code)
		}
	}
	check(a.Safety.VisibleGenitals, "visible_genitals", &safetyReject)
	check(a.Safety.SexualActivity, "sexual_activity", &safetyReject)
	check(a.Safety.LicensePlate, "license_plate", &safetyReject)
	check(a.ContentExclusions.Screenshot, "screenshot", &contentReject)
	check(a.ContentExclusions.Document, "document", &contentReject)
	check(a.ContentExclusions.Advertisement, "advertisement", &contentReject)
	check(a.ContentExclusions.PosterBillboard, "poster_billboard", &contentReject)
	check(a.ContentExclusions.OtherCommercial, "commercial_subject", &contentReject)
	if !a.Safety.AdequateDetail {
		holds = append(holds, "insufficient_detail")
	}
	switch {
	case len(safetyReject) > 0:
		return Reject, CategorySafety, safetyReject
	case len(contentReject) > 0:
		return Reject, CategoryContent, contentReject
	case len(holds) > 0:
		cat := CategoryContent
		for _, h := range holds {
			if h == "insufficient_detail" || isSafetyCode(strings.TrimPrefix(h, "uncertain_")) {
				cat = CategorySafety
			}
		}
		return Hold, cat, holds
	}
	return Pass, "", nil
}

func isSafetyCode(c string) bool {
	return c == "visible_genitals" || c == "sexual_activity" || c == "license_plate"
}
