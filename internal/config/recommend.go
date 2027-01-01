package config

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Publication selects whether planned selections reach the publish tag
// automatically or only after an operator applies a previewed plan.
type Publication string

const (
	PublicationReview    Publication = "review"
	PublicationAutomatic Publication = "automatic"
)

// TagMode selects how the two managed tags are bound.
type TagMode string

const (
	// TagModeCreate upserts missing tag paths.
	TagModeCreate TagMode = "create"
	// TagModeRequireExisting requires operators to provision both tags.
	TagModeRequireExisting TagMode = "require-existing"
)

// SyncPolicy describes how the managed publish tag coexists with other sync
// selectors.
type SyncPolicy string

const (
	// SyncExclusive: the publish tag is the only selector; removal enabled.
	SyncExclusive SyncPolicy = "exclusive"
	// SyncAdditive: other IMMICH_TAGS selectors remain; the recommender's
	// guarantees cover only its own collection.
	SyncAdditive SyncPolicy = "additive"
)

// PersonMatch is the Boolean rule applied to configured people.
type PersonMatch string

const (
	MatchAny PersonMatch = "any"
	MatchAll PersonMatch = "all"
)

// Inference architectures (pipeline profiles).
const (
	ArchitectureNone              = "none"
	ArchitectureSingleVLM         = "single-vlm"
	ArchitectureSpecialistCascade = "specialist-cascade"
)

// Inference providers.
const (
	ProviderNone             = "none"
	ProviderOpenAICompatible = "openai-compatible"
	ProviderVLLM             = "vllm"
)

// Recommend configures the people-aware recommender. It is nil unless
// RECOMMEND_ENABLED=true.
type Recommend struct {
	Publication  Publication
	CandidateTag string
	PublishTag   string
	TagMode      TagMode
	SyncPolicy   SyncPolicy

	PersonIDs   []string
	PersonMatch PersonMatch

	TargetCount      int
	RotationInterval time.Duration
	RotationFraction float64
	MinResidence     time.Duration
	RepeatCooldown   time.Duration
	FullScanInterval time.Duration
	MinQuality       float64
	// DayCap is the soft per-capture-day diversity cap.
	DayCap int

	// Rendition is the Immich rendition both analysis and sync prepare the
	// sanitized upload image from (preview or fullsize).
	Rendition ImageSource
	// UploadMaxEdge bounds the long edge of the sanitized upload rendition.
	UploadMaxEdge int
	// MaxDecodedPixels bounds decoded image size (decompression-bomb guard).
	MaxDecodedPixels int64
	// MinEdge rejects renditions whose short edge is smaller.
	MinEdge int

	// ArrivalDebounce delays analysis of webhook arrivals.
	ArrivalDebounce time.Duration
	// WebhookQueueLimit bounds pending ingest work.
	WebhookQueueLimit int
	// WebhookRatePerMinute bounds accepted webhook events.
	WebhookRatePerMinute int
	// EvaluationLabelsFile is an optional private labeled set (kept outside
	// git) used by evaluation analyses.
	EvaluationLabelsFile string

	Inference Inference
	Control   Control
}

// Inference configures analyzers and per-request limits.
type Inference struct {
	Architecture      string
	PipelineFile      string
	Provider          string
	BaseURL           string
	APIKey            string
	Model             string
	ModelRevision     string
	AllowInsecureHTTP bool
	Timeout           time.Duration
	Concurrency       int
	MaxOutputTokens   int
	// VLMMaxEdge is the long edge of the whole-image view sent to the VLM;
	// larger upload renditions add full-coverage tiles.
	VLMMaxEdge int
	// MaxViews bounds image views (whole + tiles) per asset and stage.
	MaxViews int
	// MaxRetries bounds retried attempts per analysis.
	MaxRetries int
	// BatchSize, BatchDelay, BatchTimeout and SwapWait shape batch phases
	// (one model swap per phase on a shared GPU).
	BatchSize int
	// BatchMemoryBytes caps retained prepared renditions, independently of
	// item count. Decode/resize and per-worker views need additional memory.
	BatchMemoryBytes int64
	BatchDelay       time.Duration
	BatchTimeout     time.Duration
	SwapWait         time.Duration
	// AnalysisWindow limits when batches start (UTC); empty means always.
	AnalysisWindow []Window
}

// Enabled reports whether any analyzer is configured.
func (i Inference) Enabled() bool { return i.Provider != "" && i.Provider != ProviderNone }

// Local reports self-hosted vLLM models behind a gateway and a model-pool router.
func (i Inference) Local() bool { return i.Provider == ProviderVLLM }

// Control configures the authenticated control-plane listener.
type Control struct {
	Addr          string
	ReadToken     string
	WriteToken    string
	DocsEnabled   bool
	MaxQueuedJobs int
}

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// IsUUID reports whether s is a canonical textual UUID.
func IsUUID(s string) bool { return uuidRE.MatchString(s) }

// strictEnv parses environment values and aggregates errors rather than
// silently substituting defaults for malformed input.
type strictEnv struct{ errs []error }

func (p *strictEnv) fail(format string, args ...any) {
	p.errs = append(p.errs, fmt.Errorf(format, args...))
}

func (p *strictEnv) str(key, def string) string { return env(key, def) }

func (p *strictEnv) boolean(key string, def bool) bool {
	v := env(key, "")
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		p.fail("%s must be a boolean (got %q)", key, v)
		return def
	}
	return b
}

func (p *strictEnv) integer(key string, def, lo, hi int) int {
	v := env(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		p.fail("%s must be an integer in [%d, %d] (got %q)", key, lo, hi, v)
		return def
	}
	return n
}

func (p *strictEnv) duration(key string, def time.Duration) time.Duration {
	v := env(key, "")
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		p.fail("%s must be a positive duration (got %q)", key, v)
		return def
	}
	return d
}

// fraction parses a finite float in (lo, hi] or [lo, hi] when inclusiveLo.
func (p *strictEnv) fraction(key string, def, lo, hi float64, inclusiveLo bool) float64 {
	v := env(key, "")
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	ok := err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f <= hi && (f > lo || inclusiveLo && f == lo)
	if !ok {
		br := "("
		if inclusiveLo {
			br = "["
		}
		p.fail("%s must be a number in %s%g, %g] (got %q)", key, br, lo, hi, v)
		return def
	}
	return f
}

func (p *strictEnv) oneOf(key, def string, allowed ...string) string {
	v := strings.ToLower(env(key, def))
	if !slices.Contains(allowed, v) {
		p.fail("%s must be one of %s (got %q)", key, strings.Join(allowed, ", "), v)
		return def
	}
	return v
}

// loadRecommend parses the recommender configuration and validates its
// interaction with the existing sync selectors in c.
func loadRecommend(c *Config) (*Recommend, error) {
	p := &strictEnv{}
	if !p.boolean("RECOMMEND_ENABLED", false) {
		return nil, errors.Join(p.errs...)
	}
	r := &Recommend{
		Publication:          Publication(p.oneOf("RECOMMEND_PUBLICATION", "review", "review", "automatic")),
		CandidateTag:         strings.Trim(p.str("RECOMMEND_CANDIDATE_TAG", "Skylight/Candidates"), "/ "),
		PublishTag:           strings.Trim(p.str("RECOMMEND_PUBLISH_TAG", "Skylight/Publish"), "/ "),
		TagMode:              TagMode(p.oneOf("RECOMMEND_TAG_MODE", "create", "create", "require-existing")),
		SyncPolicy:           SyncPolicy(p.oneOf("RECOMMEND_SYNC_POLICY", "exclusive", "exclusive", "additive")),
		PersonIDs:            envList("RECOMMEND_PERSON_IDS"),
		PersonMatch:          PersonMatch(p.oneOf("RECOMMEND_PERSON_MATCH", "any", "any", "all")),
		TargetCount:          p.integer("RECOMMEND_TARGET_COUNT", 200, 1, 5000),
		RotationInterval:     p.duration("RECOMMEND_ROTATION_INTERVAL", 168*time.Hour),
		RotationFraction:     p.fraction("RECOMMEND_ROTATION_FRACTION", 0.25, 0, 1, false),
		MinResidence:         p.duration("RECOMMEND_MIN_RESIDENCE", 168*time.Hour),
		RepeatCooldown:       p.duration("RECOMMEND_REPEAT_COOLDOWN", 672*time.Hour),
		FullScanInterval:     p.duration("RECOMMEND_FULL_SCAN_INTERVAL", 24*time.Hour),
		MinQuality:           p.fraction("RECOMMEND_MIN_QUALITY", 0.65, 0, 1, true),
		DayCap:               p.integer("RECOMMEND_DAY_CAP", 5, 1, 1000),
		Rendition:            ImageSource(p.oneOf("RECOMMEND_RENDITION", "preview", "preview", "fullsize")),
		UploadMaxEdge:        p.integer("RECOMMEND_UPLOAD_MAX_EDGE", 2048, 256, 8192),
		MaxDecodedPixels:     int64(p.integer("RECOMMEND_MAX_DECODED_PIXELS", 50_000_000, 1_000_000, 200_000_000)),
		MinEdge:              p.integer("RECOMMEND_MIN_EDGE", 480, 1, 8192),
		ArrivalDebounce:      p.duration("RECOMMEND_ARRIVAL_DEBOUNCE", 2*time.Minute),
		WebhookQueueLimit:    p.integer("RECOMMEND_WEBHOOK_QUEUE_LIMIT", 10000, 1, 1_000_000),
		WebhookRatePerMinute: p.integer("RECOMMEND_WEBHOOK_RATE_PER_MINUTE", 600, 1, 100_000),
		EvaluationLabelsFile: p.str("RECOMMEND_EVALUATION_LABELS_FILE", ""),
	}

	inf := &r.Inference
	inf.Provider = p.oneOf("INFERENCE_PROVIDER", ProviderNone, ProviderNone, ProviderOpenAICompatible, ProviderVLLM)
	defArch := ArchitectureNone
	if inf.Enabled() {
		defArch = ArchitectureSingleVLM
	}
	inf.Architecture = p.oneOf("INFERENCE_ARCHITECTURE", defArch, ArchitectureNone, ArchitectureSingleVLM, ArchitectureSpecialistCascade)
	inf.PipelineFile = p.str("INFERENCE_PIPELINE_FILE", "")
	inf.BaseURL = strings.TrimRight(p.str("INFERENCE_BASE_URL", ""), "/")
	inf.APIKey = p.str("INFERENCE_API_KEY", "")
	inf.Model = p.str("INFERENCE_MODEL", "")
	inf.ModelRevision = p.str("INFERENCE_MODEL_REVISION", "")
	inf.AllowInsecureHTTP = p.boolean("INFERENCE_ALLOW_INSECURE_HTTP", false)
	inf.Timeout = p.duration("INFERENCE_TIMEOUT", 90*time.Second)
	inf.Concurrency = p.integer("INFERENCE_CONCURRENCY", 2, 1, 64)
	inf.MaxOutputTokens = p.integer("INFERENCE_MAX_OUTPUT_TOKENS", 800, 64, 32_768)
	inf.VLMMaxEdge = p.integer("INFERENCE_VLM_MAX_EDGE", 1536, 256, 4096)
	inf.MaxViews = p.integer("INFERENCE_MAX_VIEWS", 6, 1, 64)
	inf.MaxRetries = p.integer("INFERENCE_MAX_RETRIES", 2, 0, 10)
	inf.BatchSize = p.integer("INFERENCE_BATCH_SIZE", 64, 1, 1024)
	inf.BatchMemoryBytes = int64(p.integer("INFERENCE_BATCH_MEMORY_BYTES", 128<<20, 1<<20, 2<<30))
	inf.BatchDelay = p.duration("INFERENCE_BATCH_DELAY", time.Hour)
	inf.BatchTimeout = p.duration("INFERENCE_BATCH_TIMEOUT", time.Hour)
	inf.SwapWait = p.duration("INFERENCE_SWAP_WAIT", 10*time.Minute)
	if ws, err := ParseWindows(p.str("INFERENCE_ANALYSIS_WINDOW", "")); err != nil {
		p.fail("INFERENCE_ANALYSIS_WINDOW: %v", err)
	} else {
		inf.AnalysisWindow = ws
	}
	if p.boolean("INFERENCE_CLOUD_ESCALATION", false) {
		p.fail("INFERENCE_CLOUD_ESCALATION=true is not supported: no escalation path is implemented, and authorizing one endpoint never authorizes another")
	}

	ctl := &r.Control
	ctl.Addr = p.str("CONTROL_HTTP_ADDR", ":8081")
	ctl.ReadToken = p.str("CONTROL_READ_TOKEN", "")
	ctl.WriteToken = p.str("CONTROL_WRITE_TOKEN", "")
	ctl.DocsEnabled = p.boolean("CONTROL_DOCS_ENABLED", true)
	ctl.MaxQueuedJobs = p.integer("CONTROL_MAX_QUEUED_JOBS", 32, 1, 10_000)

	validateRecommend(p, c, r)
	return r, errors.Join(p.errs...)
}

func validateRecommend(p *strictEnv, c *Config, r *Recommend) {
	// People: a nonempty list of UUIDs; never silently "any person".
	if len(r.PersonIDs) == 0 {
		p.fail("RECOMMEND_PERSON_IDS is required: list Immich person UUIDs (GET /api/v1/people on the control API lists them)")
	}
	seen := map[string]bool{}
	for i, id := range r.PersonIDs {
		if !IsUUID(id) {
			p.fail("RECOMMEND_PERSON_IDS: %q is not a UUID", id)
		}
		r.PersonIDs[i] = strings.ToLower(id)
		if seen[r.PersonIDs[i]] {
			p.fail("RECOMMEND_PERSON_IDS: %q is listed twice", id)
		}
		seen[r.PersonIDs[i]] = true
	}

	// Tags: two distinct, non-nested paths.
	if r.CandidateTag == "" || r.PublishTag == "" {
		p.fail("RECOMMEND_CANDIDATE_TAG and RECOMMEND_PUBLISH_TAG must be nonempty tag paths")
	} else {
		if strings.EqualFold(r.CandidateTag, r.PublishTag) {
			p.fail("RECOMMEND_CANDIDATE_TAG and RECOMMEND_PUBLISH_TAG must differ")
		}
		if pathContains(r.CandidateTag, r.PublishTag) || pathContains(r.PublishTag, r.CandidateTag) {
			p.fail("RECOMMEND_CANDIDATE_TAG and RECOMMEND_PUBLISH_TAG must not be nested (tag searches include descendants)")
		}
	}
	for _, t := range c.Tags {
		if SelectorReaches(t, r.CandidateTag) {
			p.fail("IMMICH_TAGS entry %q would select the candidate tag %q; the candidate tag is never a sync selector", t, r.CandidateTag)
		}
	}
	hasPublish := slices.ContainsFunc(c.Tags, func(t string) bool { return strings.EqualFold(t, r.PublishTag) })

	switch r.SyncPolicy {
	case SyncExclusive:
		if c.Favorites {
			p.fail("RECOMMEND_SYNC_POLICY=exclusive requires IMMICH_FAVORITES=false")
		}
		if len(c.Tags) != 1 || !hasPublish {
			p.fail("RECOMMEND_SYNC_POLICY=exclusive requires IMMICH_TAGS=%s (only the publish tag)", r.PublishTag)
		}
		if c.FrameTagTemplate != "" {
			p.fail("RECOMMEND_SYNC_POLICY=exclusive requires IMMICH_FRAME_TAG_TEMPLATE= (empty; no per-frame tags)")
		}
		if c.IncludeVideo {
			p.fail("RECOMMEND_SYNC_POLICY=exclusive requires INCLUDE_VIDEOS=false")
		}
		if !c.RemoveUnselected {
			p.fail("RECOMMEND_SYNC_POLICY=exclusive requires REMOVE_UNSELECTED=true")
		}
	case SyncAdditive:
		if !hasPublish {
			p.fail("RECOMMEND_SYNC_POLICY=additive requires the publish tag %q in IMMICH_TAGS", r.PublishTag)
		}
	}
	for _, t := range c.Tags {
		if !strings.EqualFold(t, r.PublishTag) && SelectorReaches(t, r.PublishTag) {
			p.fail("IMMICH_TAGS entry %q is an ancestor of the publish tag; managed membership would bypass the approval gate", t)
		}
	}

	// Inference.
	inf := r.Inference
	switch {
	case !inf.Enabled() && inf.Architecture != ArchitectureNone:
		p.fail("INFERENCE_ARCHITECTURE=%s requires INFERENCE_PROVIDER", inf.Architecture)
	case inf.Enabled() && inf.Architecture == ArchitectureNone:
		p.fail("INFERENCE_PROVIDER=%s requires INFERENCE_ARCHITECTURE single-vlm or specialist-cascade", inf.Provider)
	}
	if inf.Enabled() {
		if inf.BaseURL == "" || inf.Model == "" || inf.ModelRevision == "" {
			p.fail("INFERENCE_BASE_URL, INFERENCE_MODEL and INFERENCE_MODEL_REVISION are required (a mutable alias is not a revision)")
		}
		if inf.APIKey == "" {
			p.fail("INFERENCE_API_KEY is required (for example an inference-gateway virtual key)")
		}
		if strings.HasPrefix(strings.ToLower(inf.BaseURL), "http://") && !inf.AllowInsecureHTTP {
			p.fail("INFERENCE_BASE_URL must use https (set INFERENCE_ALLOW_INSECURE_HTTP=true only for a trusted local endpoint)")
		}
		if inf.PipelineFile == "" {
			p.fail("INFERENCE_PIPELINE_FILE is required: the pipeline manifest defines required stages and coverage")
		}
		if inf.Local() && inf.Timeout < 6*time.Minute {
			p.fail("INFERENCE_TIMEOUT must be at least 6m0s for provider vllm (the model-pool router holds requests while it swaps models)")
		}
		if inf.SwapWait >= inf.BatchTimeout {
			p.fail("INFERENCE_SWAP_WAIT must be shorter than INFERENCE_BATCH_TIMEOUT")
		}
	}
	if inf.VLMMaxEdge > r.UploadMaxEdge {
		p.fail("INFERENCE_VLM_MAX_EDGE (%d) must not exceed RECOMMEND_UPLOAD_MAX_EDGE (%d)", inf.VLMMaxEdge, r.UploadMaxEdge)
	}

	// Control plane.
	ctl := r.Control
	if ctl.Addr == "" {
		p.fail("CONTROL_HTTP_ADDR is required when RECOMMEND_ENABLED=true")
	}
	if ctl.Addr == c.HTTPAddr {
		p.fail("CONTROL_HTTP_ADDR must differ from HTTP_ADDR (metrics/health and workflow ingress are separate from control)")
	}
	if len(ctl.ReadToken) < 24 || len(ctl.WriteToken) < 24 {
		p.fail("CONTROL_READ_TOKEN and CONTROL_WRITE_TOKEN are required and must be at least 24 characters")
	}
	if ctl.ReadToken != "" && ctl.ReadToken == ctl.WriteToken {
		p.fail("CONTROL_READ_TOKEN and CONTROL_WRITE_TOKEN must differ")
	}
	if c.WebhookSecret != "" && (c.WebhookSecret == ctl.ReadToken || c.WebhookSecret == ctl.WriteToken) {
		p.fail("WEBHOOK_SECRET must differ from the control-plane tokens")
	}
}

// pathContains reports whether tag path child is anc or lies beneath it.
func pathContains(anc, child string) bool {
	a, c := strings.ToLower(anc), strings.ToLower(child)
	return a == c || strings.HasPrefix(c, a+"/")
}

// SelectorReaches reports whether an IMMICH_TAGS entry could select assets
// tagged with path. Entries are resolved by full path or by leaf name, and
// Immich tag searches include descendant tags, so an entry reaches path when
// it names path itself or any of its ancestors.
func SelectorReaches(entry, path string) bool {
	if strings.Contains(entry, "/") {
		return pathContains(strings.Trim(entry, "/"), path)
	}
	for _, seg := range strings.Split(path, "/") {
		if strings.EqualFold(seg, entry) {
			return true
		}
	}
	return false
}
