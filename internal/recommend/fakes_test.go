package recommend

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/inference"
	"github.com/jfroy/immich-skylight/internal/media"
	"github.com/jfroy/immich-skylight/internal/state"
)

const (
	personA = "aaaaaaaa-0000-4000-8000-00000000000a"
	personB = "bbbbbbbb-0000-4000-8000-00000000000b"
)

// fakeImmich is an in-memory Immich implementing the recommender's
// consumer-owned interface.
type fakeImmich struct {
	mu         sync.Mutex
	people     map[string]immich.Person
	assets     map[string]immich.Asset
	images     map[string][]byte
	tags       map[string]immich.Tag
	members    map[string]map[string]bool
	nextTag    int
	upserts    int
	tagWrites  int
	failAfter  int // SearchPage fails after this many calls (0 = never)
	searches   int
	membersErr error // TagMembers fails with this
	ambiguous  bool  // next TagAssets returns ErrAmbiguous after applying
	pageSize   int
	version    immich.ServerVersion // zero means 4.0.1
	infoErr    error                // returned by every AssetInfo when set
}

func newFakeImmich() *fakeImmich {
	return &fakeImmich{people: map[string]immich.Person{personA: {ID: personA, Name: "A"}, personB: {ID: personB, Name: "B"}},
		assets: map[string]immich.Asset{}, images: map[string][]byte{}, tags: map[string]immich.Tag{}, members: map[string]map[string]bool{}, pageSize: 2}
}

// missing is Immich's answer for an entity that does not exist or that the
// key's user cannot reach: 400, not 404.
func missing(path, permission string) error {
	return &immich.Error{Method: "GET", Path: path, StatusCode: 400, Message: "Not found or no " + permission + " access"}
}

func (f *fakeImmich) Version(context.Context) (immich.ServerVersion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.version == (immich.ServerVersion{}) {
		return immich.ServerVersion{Major: 4, Patch: 1}, nil
	}
	return f.version, nil
}

func (f *fakeImmich) People(_ context.Context, page, size int, _ bool) (immich.PeoplePage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id := range f.people {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out immich.PeoplePage
	start := (page - 1) * size
	for i := start; i < min(len(ids), start+size); i++ {
		out.People = append(out.People, f.people[ids[i]])
	}
	out.HasNextPage = start+size < len(ids)
	return out, nil
}

func (f *fakeImmich) Person(_ context.Context, id string) (immich.Person, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.people[id]; ok {
		return p, nil
	}
	return immich.Person{}, missing("/api/people/"+id, "person.read")
}

func (f *fakeImmich) SearchPage(_ context.Context, q immich.Query, cursor string) (immich.Page, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches++
	if f.failAfter > 0 && f.searches > f.failAfter {
		return immich.Page{}, &immich.Error{Method: "POST", Path: "/api/search/metadata", StatusCode: 503, Message: "down"}
	}
	var ids []string
	for id, a := range f.assets {
		if a.IsTrashed {
			continue
		}
		if len(q.PersonIDs) > 0 && !slices.ContainsFunc(a.People, func(p immich.AssetPerson) bool { return p.ID == q.PersonIDs[0] }) {
			continue
		}
		if len(q.TagIDs) > 0 && !f.members[q.TagIDs[0]][id] {
			continue
		}
		if q.Visibility != "" && a.Visibility != q.Visibility {
			continue
		}
		if q.Unstacked && a.Stack != nil {
			continue
		}
		if !q.UpdatedAfter.IsZero() && a.UpdatedAt.Before(q.UpdatedAfter) {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	start := 0
	if cursor != "" {
		start, _ = strconv.Atoi(strings.TrimPrefix(cursor, "p:"))
	}
	var out immich.Page
	for i := start; i < min(len(ids), start+f.pageSize); i++ {
		a := f.assets[ids[i]]
		if !q.WithPeople {
			a.People = nil
		}
		a.Stack = nil // Immich reports stacks only on detail reads
		out.Items = append(out.Items, a)
	}
	if start+f.pageSize < len(ids) {
		out.Next = "p:" + strconv.Itoa(start+f.pageSize)
	}
	return out, nil
}

func (f *fakeImmich) AssetInfo(_ context.Context, id string) (immich.Asset, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.infoErr != nil {
		return immich.Asset{}, f.infoErr
	}
	if a, ok := f.assets[id]; ok {
		return a, nil
	}
	return immich.Asset{}, missing("/api/assets/"+id, "asset.read")
}

func (f *fakeImmich) Download(_ context.Context, id string, _ immich.Rendition, _ int64) (*immich.Blob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.images[id]; ok {
		return &immich.Blob{Data: b, ContentType: "image/jpeg"}, nil
	}
	if _, ok := f.assets[id]; !ok {
		return nil, missing("/api/assets/"+id+"/thumbnail", "asset.view")
	}
	return nil, &immich.Error{Method: "GET", Path: "/api/assets/" + id + "/thumbnail", StatusCode: 404, Message: "Asset media not found"}
}

func (f *fakeImmich) Tags(context.Context) ([]immich.Tag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []immich.Tag
	for _, t := range f.tags {
		out = append(out, t)
	}
	return out, nil
}

func (f *fakeImmich) UpsertTags(_ context.Context, paths []string) ([]immich.Tag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upserts++
	var out []immich.Tag
	for _, p := range paths {
		f.nextTag++
		t := immich.Tag{ID: fmt.Sprintf("cccccccc-0000-4000-8000-%012d", f.nextTag), Value: p, Name: p[strings.LastIndex(p, "/")+1:]}
		f.tags[t.ID] = t
		out = append(out, t)
	}
	return out, nil
}

func (f *fakeImmich) TagAssets(_ context.Context, tagID string, ids []string, add bool) ([]immich.BulkResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tagWrites++
	if f.members[tagID] == nil {
		f.members[tagID] = map[string]bool{}
	}
	var out []immich.BulkResult
	for _, id := range ids {
		r := immich.BulkResult{ID: id, Success: true}
		if _, ok := f.assets[id]; !ok && add {
			out = append(out, immich.BulkResult{ID: id, Error: immich.BulkNoPermission})
			continue
		}
		switch {
		case add && f.members[tagID][id]:
			r = immich.BulkResult{ID: id, Error: immich.BulkDuplicate}
		case !add && !f.members[tagID][id]:
			r = immich.BulkResult{ID: id, Error: immich.BulkNotFound}
		}
		if add {
			f.members[tagID][id] = true
		} else {
			delete(f.members[tagID], id)
		}
		out = append(out, r)
	}
	if f.ambiguous {
		f.ambiguous = false
		return nil, fmt.Errorf("%w: connection reset", immich.ErrAmbiguous)
	}
	return out, nil
}

func (f *fakeImmich) TagMembers(_ context.Context, tagID string) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.membersErr != nil {
		return nil, f.membersErr
	}
	out := map[string]bool{}
	for id := range f.members[tagID] {
		out[id] = true
	}
	return out, nil
}

func (f *fakeImmich) tagByPath(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, t := range f.tags {
		if t.Value == path {
			return id
		}
	}
	return ""
}

func (f *fakeImmich) memberCount(path string) int {
	id := f.tagByPath(path)
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.members[id])
}

// Marker colors encode the fake VLM's verdict in the pixels themselves.
const (
	markGood       = 200
	markPlate      = 40
	markScreenshot = 90
	markBlurry     = 140
	markUncertain  = 240
)

func solidJPEG(mark uint8, w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = mark, 128, 64, 255
	}
	var b bytes.Buffer
	_ = jpeg.Encode(&b, img, &jpeg.Options{Quality: 95})
	return b.Bytes()
}

var assetN int

// deleteAsset removes an asset permanently, tags included.
func (f *fakeImmich) deleteAsset(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.assets, id)
	delete(f.images, id)
	for _, m := range f.members {
		delete(m, id)
	}
}

// addAsset registers an image with people and a marker verdict.
func (f *fakeImmich) addAsset(t0 time.Time, mark uint8, people ...string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	assetN++
	id := fmt.Sprintf("dddddddd-0000-4000-8000-%012d", assetN)
	var ps []immich.AssetPerson
	for _, p := range people {
		ps = append(ps, immich.AssetPerson{ID: p})
	}
	w, h := 64.0, 48.0
	local := t0.Add(-time.Duration(assetN) * 24 * time.Hour)
	f.assets[id] = immich.Asset{ID: id, Type: "IMAGE", OriginalMimeType: "image/jpeg", Checksum: "sum-" + id, Visibility: "timeline",
		FileCreatedAt: local, LocalDateTime: local, UpdatedAt: t0, People: ps}
	a := f.assets[id]
	a.ExifInfo.ExifImageWidth, a.ExifInfo.ExifImageHeight = &w, &h
	f.assets[id] = a
	f.images[id] = solidJPEG(mark, 64, 48)
	return id
}

// fakeVLM decodes the marker color from the whole view.
type fakeVLM struct {
	log   *callLog
	after func() // called after each assessment (tests cancel batches here)
	mu    sync.Mutex
	calls int
	err   error
}

func (v *fakeVLM) AnalyzerID() string { return "openai-compatible" }
func (v *fakeVLM) Model() string      { return "fake-model" }
func (v *fakeVLM) Revision() string   { return "r1" }

func (v *fakeVLM) Assess(_ context.Context, views []media.View, _ int) (inference.VLMResult, error) {
	v.log.add("vlm")
	v.mu.Lock()
	v.calls++
	err := v.err
	after := v.after
	v.mu.Unlock()
	if after != nil {
		defer after()
	}
	if err != nil {
		return inference.VLMResult{}, err
	}
	img, _ := jpeg.Decode(bytes.NewReader(views[0].JPEG))
	r, _, _, _ := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()/2).RGBA()
	mark := int(r >> 8)
	a := inference.Assessment{SchemaVersion: 2,
		Safety:            inference.Safety{VisibleGenitals: inference.Absent, SexualActivity: inference.Absent, LicensePlate: inference.Absent, AdequateDetail: true},
		ContentExclusions: inference.ContentExclusions{Screenshot: inference.Absent, Document: inference.Absent, Advertisement: inference.Absent, PosterBillboard: inference.Absent, OtherCommercial: inference.Absent},
		Quality:           inference.Quality{Sharpness: 0.9, Exposure: 0.9, Lighting: 0.9, Unobstructed: 1, Composition: 0.8},
		Engagement:        inference.Engagement{Smiling: 0.5, PlayActivity: 0.5, Interaction: 0.5, VisualInterest: 0.5},
		ReasonCodes:       []string{"clear_subjects"},
	}
	near := func(m int) bool { return mark > m-15 && mark < m+15 }
	switch {
	case near(markPlate):
		a.Safety.LicensePlate = inference.Present
		a.Engagement.Smiling = 1 // attractive photos still reject
	case near(markScreenshot):
		a.ContentExclusions.Screenshot = inference.Present
	case near(markBlurry):
		a.Defects.SevereBlur = true
	case near(markUncertain):
		a.Safety.VisibleGenitals = inference.Uncertain
	default:
		a.Engagement.Smiling = float64(mark%7) / 7 // varied scores
	}
	return inference.VLMResult{Assessment: &a, RequestID: fmt.Sprintf("req-%d-%d", mark, time.Now().UnixNano())}, nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type harness struct {
	svc   *Service
	im    *fakeImmich
	vlm   *fakeVLM
	st    *state.State
	cfg   *config.Config
	clock *clock
	ctx   context.Context
}

const singleManifest = `{"version":"t1","architecture":"single-vlm","stages":[{"name":"vlm","kind":"vlm","role":"required"}]}`

func newHarness(t *testing.T, mut func(*config.Config)) *harness {
	t.Helper()
	return newHarnessWith(t, mut, singleManifest, config.ArchitectureSingleVLM, nil)
}

func newHarnessWith(t *testing.T, mut func(*config.Config), manifestJSON, arch string, opt func(*Options)) *harness {
	t.Helper()
	ctx := context.Background()
	st, err := state.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{
		ImmichURL: "https://photos.example", Tags: []string{"Skylight/Publish"}, RemoveUnselected: true, MaxUploadBytes: 25 << 20,
		Interval: 15 * time.Minute, HTTPAddr: ":8080",
		Recommend: &config.Recommend{
			Publication: config.PublicationReview, CandidateTag: "Skylight/Candidates", PublishTag: "Skylight/Publish",
			TagMode: config.TagModeCreate, SyncPolicy: config.SyncExclusive, PersonIDs: []string{personA, personB}, PersonMatch: config.MatchAny,
			TargetCount: 3, RotationInterval: 168 * time.Hour, RotationFraction: 0.34, MinResidence: 168 * time.Hour,
			RepeatCooldown: 672 * time.Hour, FullScanInterval: 24 * time.Hour, MinQuality: 0.65, DayCap: 5,
			Rendition: config.SourcePreview, UploadMaxEdge: 256, MaxDecodedPixels: 10_000_000, MinEdge: 16,
			ArrivalDebounce: 2 * time.Minute, WebhookQueueLimit: 100, WebhookRatePerMinute: 100,
			Inference: config.Inference{Architecture: config.ArchitectureSingleVLM, Provider: config.ProviderOpenAICompatible,
				Model: "fake-model", ModelRevision: "r1", Concurrency: 1,
				MaxOutputTokens: 800, VLMMaxEdge: 256, MaxViews: 4, MaxRetries: 1},
			Control: config.Control{Addr: ":8081", ReadToken: "r", WriteToken: "w", MaxQueuedJobs: 8},
		},
	}
	if mut != nil {
		mut(cfg)
	}
	manifest, err := inference.ParseManifest([]byte(manifestJSON), arch)
	if err != nil {
		t.Fatal(err)
	}
	im, vlm := newFakeImmich(), &fakeVLM{}
	clk := &clock{t: time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)}
	o := Options{Config: cfg, State: st, Immich: im, Manifest: manifest, Now: clk.Now, Version: "test", ImmichURL: "https://photos.example",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if cfg.Recommend.Inference.Enabled() {
		o.VLM = vlm
	} else {
		o.Manifest = nil
	}
	if opt != nil {
		opt(&o)
	}
	svc, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.recover(ctx); err != nil {
		t.Fatal(err)
	}
	svc.ready.Store(true)
	return &harness{svc: svc, im: im, vlm: vlm, st: st, cfg: cfg, clock: clk, ctx: ctx}
}

// analyzeAll runs queued analysis synchronously.
func (h *harness) analyzeAll(t *testing.T) {
	t.Helper()
	for range 50 {
		items, err := h.st.ClaimWork(h.ctx, state.WorkAnalyze, "test", 10, time.Minute, h.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		if len(items) == 0 {
			return
		}
		for _, w := range items {
			h.svc.finishWork(h.ctx, w, h.svc.analyzeOne(h.ctx, w.AssetID, analyzeOpts{}))
		}
	}
	t.Fatal("analysis did not drain")
}

func (h *harness) status(t *testing.T, id string) string {
	t.Helper()
	a, err := h.st.GetAsset(h.ctx, id)
	if err != nil {
		t.Fatalf("asset %s: %v", id, err)
	}
	return a.Status
}

const markNude = 15

// callLog records analyzer calls in order across fakes.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) add(s string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.calls = append(l.calls, s)
	l.mu.Unlock()
}

func (l *callLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

// fakeMetrics counts what analysis reports.
type fakeMetrics struct {
	Metrics
	mu        sync.Mutex
	inference []string       // stage/result per observation
	timed     int            // observations with a latency
	deferred  map[string]int // by phase
}

func (m *fakeMetrics) RecommendInference(stage, result string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inference = append(m.inference, stage+"/"+result)
	if d > 0 {
		m.timed++
	}
}

func (m *fakeMetrics) RecommendBatch(phase string, _ int, _, _ time.Duration, deferred int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deferred == nil {
		m.deferred = map[string]int{}
	}
	m.deferred[phase] += deferred
}

func (m *fakeMetrics) RecommendScan(string, string)          {}
func (m *fakeMetrics) RecommendTagDrift(string, int, int)    {}
func (m *fakeMetrics) RecommendJob(string, string)           {}
func (m *fakeMetrics) RecommendSelection(int, int, int, int) {}

// fakeGuard scores exposed_genitals high for markNude images. swaps makes
// the next N calls return a swapping CallError.
type fakeGuard struct {
	spec        inference.StageSpec
	log         *callLog
	mu          sync.Mutex
	swaps       int
	rateLimited int
	calls       int
	hold        func() // runs before a swap response (a router holding the request)
	err         error  // returned by every call when set
}

func (g *fakeGuard) Spec() inference.StageSpec { return g.spec }

func (g *fakeGuard) Classify(_ context.Context, views []media.View, cov media.Coverage) (inference.GuardOutcome, error) {
	g.mu.Lock()
	g.calls++
	if g.swaps > 0 {
		g.swaps--
		hold := g.hold
		g.mu.Unlock()
		if hold != nil {
			hold()
		}
		return inference.GuardOutcome{}, &inference.CallError{Code: inference.CodeSwapping, Retryable: true, RetryAfter: 5 * time.Second}
	}
	if g.err != nil {
		err := g.err
		g.mu.Unlock()
		return inference.GuardOutcome{}, err
	}
	if g.rateLimited > 0 {
		g.rateLimited--
		g.mu.Unlock()
		return inference.GuardOutcome{}, &inference.CallError{Code: "rate_limited", Retryable: true, RetryAfter: 3 * time.Second}
	}
	g.mu.Unlock()
	g.log.add("guard")
	img, _ := jpeg.Decode(bytes.NewReader(views[0].JPEG))
	r, _, _, _ := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()/2).RGBA()
	mark := int(r >> 8)
	scores := map[string][]float64{}
	for _, sig := range g.spec.Signals {
		s := 0.01
		if sig.Name == inference.SignalExposedGenitals && mark > markNude-10 && mark < markNude+10 {
			s = 0.95
		}
		scores[sig.Name] = []float64{s}
	}
	return inference.EvaluateGuard(g.spec, scores, nil, cov), nil
}

const cascadeManifest = `{"version":"t2","architecture":"specialist-cascade","stages":[
 {"name":"guard","kind":"policy_classifier","role":"required","model":"shieldstral-003ec7e2",
  "instruct":"Be strict.","tile_edge":1540,"max_views":16,"timeout":"360s","signals":[
   {"name":"exposed_genitals","query":"g?","hold":0.2,"reject":0.5},
   {"name":"sexual_activity","query":"s?","hold":0.2,"reject":0.5},
   {"name":"license_plate","query":"p?","hold":0.15,"reject":0.4}]},
 {"name":"vlm","kind":"vlm","role":"required"}]}`

func newCascadeHarness(t *testing.T, mut func(*config.Config)) (*harness, *fakeGuard, *callLog) {
	t.Helper()
	log := &callLog{}
	var g *fakeGuard
	h := newHarnessWith(t, func(c *config.Config) {
		c.Recommend.Inference.Architecture = config.ArchitectureSpecialistCascade
		if mut != nil {
			mut(c)
		}
	}, cascadeManifest, config.ArchitectureSpecialistCascade, func(o *Options) {
		g = &fakeGuard{spec: o.Manifest.Classifiers()[0], log: log}
		o.Guards = []GuardClient{g}
		o.VLM.(*fakeVLM).log = log
	})
	return h, g, log
}
