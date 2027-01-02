package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/api/oas"
	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/recommend"
	"github.com/jfroy/immich-skylight/internal/state"
	"github.com/jfroy/immich-skylight/web"
)

const (
	readTok = "reader-token-000000000000000"
	opTok   = "operator-token-00000000000000"
)

// stubImmich satisfies recommend.Immich without a server.
type stubImmich struct{}

func (stubImmich) Version(context.Context) (immich.ServerVersion, error) {
	return immich.ServerVersion{Major: 2}, nil
}
func (stubImmich) People(context.Context, int, int, bool) (immich.PeoplePage, error) {
	return immich.PeoplePage{People: []immich.Person{{ID: "aaaaaaaa-0000-4000-8000-00000000000a", Name: "A"}}}, nil
}
func (stubImmich) Person(context.Context, string) (immich.Person, error) { return immich.Person{}, nil }
func (stubImmich) SearchPage(context.Context, immich.Query, string) (immich.Page, error) {
	return immich.Page{}, nil
}
func (stubImmich) AssetInfo(context.Context, string) (immich.Asset, error) {
	return immich.Asset{}, immich.ErrNotFound
}
func (stubImmich) Download(context.Context, string, immich.Rendition, int64) (*immich.Blob, error) {
	return nil, immich.ErrNotFound
}
func (stubImmich) Tags(context.Context) ([]immich.Tag, error)                  { return nil, nil }
func (stubImmich) UpsertTags(context.Context, []string) ([]immich.Tag, error)  { return nil, nil }
func (stubImmich) TagMembers(context.Context, string) (map[string]bool, error) { return nil, nil }
func (stubImmich) TagAssets(context.Context, string, []string, bool) ([]immich.BulkResult, error) {
	return nil, nil
}

type env struct {
	srv *httptest.Server
	svc *recommend.Service
	st  *state.State
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st, err := state.Open(context.Background(), filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{ImmichURL: "https://photos.example", Interval: time.Minute, Tags: []string{"Skylight/Publish"},
		Recommend: &config.Recommend{Publication: config.PublicationReview, CandidateTag: "Skylight/Candidates", PublishTag: "Skylight/Publish",
			TagMode: config.TagModeCreate, SyncPolicy: config.SyncExclusive, PersonIDs: []string{"aaaaaaaa-0000-4000-8000-00000000000a"},
			PersonMatch: config.MatchAny, TargetCount: 200, RotationInterval: 168 * time.Hour, RotationFraction: .25,
			Inference: config.Inference{Provider: config.ProviderNone, Architecture: config.ArchitectureNone},
			Control:   config.Control{ReadToken: readTok, WriteToken: opTok, MaxQueuedJobs: 3, DocsEnabled: true}}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := recommend.New(recommend.Options{Config: cfg, State: st, Immich: stubImmich{}, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewServer(ServerOptions{Handler: NewHandler(svc, readTok, opTok, log), Audit: st, DocsEnabled: true, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &env{srv: srv, svc: svc, st: st}
}

func (e *env) do(t *testing.T, method, path, token, body string, hdr map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, b
}

func problemCode(t *testing.T, resp *http.Response, b []byte) string {
	t.Helper()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("error content type %q for %d: %s", ct, resp.StatusCode, b)
	}
	var p struct{ Code string }
	_ = json.Unmarshal(b, &p)
	return p.Code
}

func TestAuthAndRoles(t *testing.T) {
	e := newEnv(t)
	// Reads need a token; the reader token suffices.
	resp, b := e.do(t, "GET", "/api/v1/status", "", "", nil)
	if resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") == "" {
		t.Fatalf("anonymous read: %d %s", resp.StatusCode, b)
	}
	problemCode(t, resp, b)
	if resp, _ := e.do(t, "GET", "/api/v1/status", "wrong-token", "", nil); resp.StatusCode != 401 {
		t.Fatalf("bad token: %d", resp.StatusCode)
	}
	for _, tok := range []string{readTok, opTok} {
		resp, b := e.do(t, "GET", "/api/v1/status", tok, "", nil)
		if resp.StatusCode != 200 {
			t.Fatalf("read with %s: %d %s", tok, resp.StatusCode, b)
		}
		if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Error("missing no-store or unexpected CORS header")
		}
	}
	// Mutations need the operator token: the reader gets 403.
	hdr := map[string]string{"Idempotency-Key": "key-reader-1"}
	resp, b = e.do(t, "POST", "/api/v1/scans", readTok, `{"kind":"full"}`, hdr)
	if resp.StatusCode != 403 || problemCode(t, resp, b) != "forbidden" {
		t.Fatalf("reader mutation: %d %s", resp.StatusCode, b)
	}
	// The workflow webhook secret and query-string tokens are never accepted.
	if resp, _ := e.do(t, "GET", "/api/v1/status?access_token="+opTok, "", "", nil); resp.StatusCode != 400 {
		t.Fatalf("query token: %d", resp.StatusCode)
	}
	// Basic auth works only for docs, never for the API.
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+opTok))
	if resp, _ := e.do(t, "GET", "/api/v1/status", "", "", map[string]string{"Authorization": basic}); resp.StatusCode != 401 {
		t.Fatalf("basic on API: %d", resp.StatusCode)
	}
}

func TestIdempotentAdmission(t *testing.T) {
	e := newEnv(t)
	hdr := map[string]string{"Idempotency-Key": "scan-key-0001"}
	resp, b := e.do(t, "POST", "/api/v1/scans", opTok, `{"kind":"full"}`, hdr)
	if resp.StatusCode != 202 {
		t.Fatalf("scan: %d %s", resp.StatusCode, b)
	}
	loc := resp.Header.Get("Location")
	var job oas.Job
	if err := json.Unmarshal(b, &job); err != nil || loc != "/api/v1/jobs/"+job.ID.String() || job.Status != oas.JobStatusAccepted {
		t.Fatalf("job %+v loc %s err %v", job, loc, err)
	}
	// Committed before 202: readable immediately.
	resp, b = e.do(t, "GET", loc, readTok, "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("job read: %d %s", resp.StatusCode, b)
	}
	// Replay returns the same job; a different body with the key conflicts.
	resp, b = e.do(t, "POST", "/api/v1/scans", opTok, `{"kind":"full"}`, hdr)
	var again oas.Job
	_ = json.Unmarshal(b, &again)
	if resp.StatusCode != 202 || again.ID != job.ID {
		t.Fatalf("replay: %d %s", resp.StatusCode, b)
	}
	resp, b = e.do(t, "POST", "/api/v1/scans", opTok, `{"kind":"incremental"}`, hdr)
	if resp.StatusCode != 409 || problemCode(t, resp, b) != "idempotency_conflict" {
		t.Fatalf("conflict: %d %s", resp.StatusCode, b)
	}
	// One scan at a time.
	resp, b = e.do(t, "POST", "/api/v1/scans", opTok, `{"kind":"full"}`, map[string]string{"Idempotency-Key": "scan-key-0002"})
	if resp.StatusCode != 409 || problemCode(t, resp, b) != "busy" {
		t.Fatalf("singleton: %d %s", resp.StatusCode, b)
	}
	// Queue bound: 429 once MaxQueuedJobs are active.
	for i, key := range []string{"plan-0000001", "plan-0000002", "plan-0000003"} {
		resp, b := e.do(t, "POST", "/api/v1/plans", opTok, `{"kind":"auto"}`, map[string]string{"Idempotency-Key": key})
		want := 202
		if i >= 2 {
			want = 429
		}
		if resp.StatusCode != want {
			t.Fatalf("plan %d: %d %s", i, resp.StatusCode, b)
		}
	}
	// Cancellation of a queued job is immediate and idempotent.
	resp, b = e.do(t, "POST", loc+"/cancel", opTok, "", map[string]string{"Idempotency-Key": "cancel-0001"})
	var canceled oas.Job
	_ = json.Unmarshal(b, &canceled)
	if resp.StatusCode != 200 || canceled.Status != oas.JobStatusCanceled || !canceled.CancelRequested {
		t.Fatalf("cancel: %d %s", resp.StatusCode, b)
	}
	// Jobs list paginates newest first.
	resp, b = e.do(t, "GET", "/api/v1/jobs?limit=2", readTok, "", nil)
	var page oas.JobPage
	_ = json.Unmarshal(b, &page)
	if resp.StatusCode != 200 || len(page.Items) != 2 || !page.NextCursor.Set || page.NextCursor.Null {
		t.Fatalf("page: %d %s", resp.StatusCode, b)
	}
	resp, b = e.do(t, "GET", "/api/v1/jobs?limit=2&cursor="+page.NextCursor.Value, readTok, "", nil)
	var page2 oas.JobPage
	_ = json.Unmarshal(b, &page2)
	if resp.StatusCode != 200 || len(page2.Items) == 0 || page2.Items[0].ID == page.Items[0].ID {
		t.Fatalf("page 2: %d %s", resp.StatusCode, b)
	}
}

func TestRequestValidation(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		name, method, path, body string
		hdr                      map[string]string
		status                   int
	}{
		{"unknown field", "POST", "/api/v1/scans", `{"kind":"full","extra":1}`, map[string]string{"Idempotency-Key": "k-unknown-1"}, 400},
		{"bad enum", "POST", "/api/v1/scans", `{"kind":"everything"}`, map[string]string{"Idempotency-Key": "k-enum-0001"}, 400},
		{"missing idempotency key", "POST", "/api/v1/scans", `{"kind":"full"}`, nil, 400},
		{"bad idempotency key", "POST", "/api/v1/scans", `{"kind":"full"}`, map[string]string{"Idempotency-Key": "bad key!"}, 400},
		{"limit too large", "GET", "/api/v1/jobs?limit=1000", "", nil, 400},
		{"bad uuid", "GET", "/api/v1/jobs/not-a-uuid", "", nil, 400},
		{"unknown job", "GET", "/api/v1/jobs/aaaaaaaa-0000-4000-8000-000000000001", "", nil, 404},
		{"unknown route", "GET", "/api/v1/nope", "", nil, 404},
		{"body too large", "POST", "/api/v1/control/pause", `{"scopes":["analysis"],"reason":"` + strings.Repeat("x", 70000) + `"}`, map[string]string{"Idempotency-Key": "k-large-001"}, 413},
		{"inference not configured", "POST", "/api/v1/analyses", `{"purpose":"analysis","max_assets":5,"statuses":["pending_analysis"]}`, map[string]string{"Idempotency-Key": "k-analysis-1"}, 409},
		{"unknown plan", "POST", "/api/v1/plans/aaaaaaaa-0000-4000-8000-000000000001/apply", "", map[string]string{"Idempotency-Key": "k-apply-001", "If-Match": `"x"`}, 404},
		{"apply without If-Match", "POST", "/api/v1/plans/aaaaaaaa-0000-4000-8000-000000000001/apply", "", map[string]string{"Idempotency-Key": "k-apply-002"}, 400},
		{"adoption not pending", "POST", "/api/v1/tag-adoptions", `{"role":"publish","tag_id":"aaaaaaaa-0000-4000-8000-000000000001","selector_transition_ack":false}`, map[string]string{"Idempotency-Key": "k-adopt-001", "If-Match": `"x"`}, 409},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, b := e.do(t, c.method, c.path, opTok, c.body, c.hdr)
			if resp.StatusCode != c.status {
				t.Fatalf("%d, want %d: %s", resp.StatusCode, c.status, b)
			}
			code := problemCode(t, resp, b)
			if want := map[int]string{400: "invalid_request", 413: "too_large"}[c.status]; want != "" && code != want {
				t.Errorf("code %q, want %q: %s", code, want, b)
			}
		})
	}
}

func TestPlanApplyPrecondition(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sched, _ := e.st.GetSchedule(ctx, time.Hour, time.Now())
	p := state.Plan{ID: "bbbbbbbb-0000-4000-8000-000000000001", Kind: "initial", Status: state.PlanPreview, PolicyHash: "p",
		BaseRevision: sched.SelectionRevision, Target: 1, CreatedAt: time.Now()}
	if err := e.st.CreatePlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	resp, b := e.do(t, "GET", "/api/v1/plans/"+p.ID, readTok, "", nil)
	etag := resp.Header.Get("ETag")
	if resp.StatusCode != 200 || etag != recommend.PlanETag(p) {
		t.Fatalf("get plan: %d %q %s", resp.StatusCode, etag, b)
	}
	resp, b = e.do(t, "POST", "/api/v1/plans/"+p.ID+"/apply", opTok, "", map[string]string{"Idempotency-Key": "apply-0001", "If-Match": `"` + p.ID + `.99"`})
	if resp.StatusCode != 412 || problemCode(t, resp, b) != "stale" {
		t.Fatalf("stale If-Match: %d %s", resp.StatusCode, b)
	}
	_ = e.st.BumpSelectionRevision(ctx, time.Now())
	resp, b = e.do(t, "POST", "/api/v1/plans/"+p.ID+"/apply", opTok, "", map[string]string{"Idempotency-Key": "apply-0002", "If-Match": etag})
	if resp.StatusCode != 412 {
		t.Fatalf("superseded revision: %d %s", resp.StatusCode, b)
	}
}

func TestControlPauseResume(t *testing.T) {
	e := newEnv(t)
	resp, b := e.do(t, "POST", "/api/v1/control/pause", opTok, `{"scopes":["projection","analysis"],"reason":"maintenance"}`, map[string]string{"Idempotency-Key": "pause-0001"})
	var cs oas.ControlState
	_ = json.Unmarshal(b, &cs)
	if resp.StatusCode != 200 || len(cs.Paused) != 2 || cs.PublicationMode != "review" {
		t.Fatalf("pause: %d %s", resp.StatusCode, b)
	}
	resp, b = e.do(t, "POST", "/api/v1/control/resume", opTok, `{"scopes":["analysis"]}`, map[string]string{"Idempotency-Key": "resume-0001"})
	_ = json.Unmarshal(b, &cs)
	if resp.StatusCode != 200 || len(cs.Paused) != 1 || cs.Paused[0] != "projection" {
		t.Fatalf("resume: %d %s", resp.StatusCode, b)
	}
	// Audit records mutations without bodies or secrets.
	audits, err := e.st.RecentAudit(context.Background(), 10)
	if err != nil || len(audits) < 2 {
		t.Fatalf("audit: %v %v", audits, err)
	}
	for _, a := range audits {
		if a.Principal != "operator" || strings.Contains(a.Detail, opTok) || strings.Contains(a.Detail, "maintenance") {
			t.Errorf("audit entry %+v", a)
		}
	}
}

func TestReadEndpoints(t *testing.T) {
	e := newEnv(t)
	for _, path := range []string{"/api/v1/status", "/api/v1/people", "/api/v1/candidates", "/api/v1/tags",
		"/api/v1/plans", "/api/v1/jobs", "/api/v1/sync/status"} {
		resp, b := e.do(t, "GET", path, readTok, "", nil)
		if resp.StatusCode != 200 || !json.Valid(b) {
			t.Errorf("%s: %d %s", path, resp.StatusCode, b)
		}
	}
	// Generated client round-trip (response decoding validates the contract).
	c, err := oas.NewClient(e.srv.URL, tokens{})
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.GetStatus(context.Background())
	if err != nil {
		t.Fatalf("client status: %v", err)
	}
	if st.State == "" || st.Policy.Target != 200 || st.Tags.Publish.Path != "Skylight/Publish" {
		t.Fatalf("status: %+v", st)
	}
	people, err := c.ListPeople(context.Background(), oas.ListPeopleParams{})
	if err != nil || len(people.Items) != 1 || !people.Items[0].Configured {
		t.Fatalf("people: %+v %v", people, err)
	}
	job, err := c.CreatePlan(context.Background(), &oas.PlanRequest{Kind: oas.PlanRequestKindAuto}, oas.CreatePlanParams{IdempotencyKey: "client-plan-1"})
	if err != nil || !strings.HasPrefix(job.Location, "/api/v1/jobs/") {
		t.Fatalf("client plan: %+v %v", job, err)
	}
}

type tokens struct{}

func (tokens) ReaderToken(context.Context, oas.OperationName) (oas.ReaderToken, error) {
	return oas.ReaderToken{Token: opTok}, nil
}
func (tokens) OperatorToken(context.Context, oas.OperationName) (oas.OperatorToken, error) {
	return oas.OperatorToken{Token: opTok}, nil
}

func TestDocsAndSpec(t *testing.T) {
	e := newEnv(t)
	for _, path := range []string{"/docs/", "/openapi.json", "/docs/openapi.json"} {
		if resp, _ := e.do(t, "GET", path, "", "", nil); resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "Basic") {
			t.Errorf("%s unauthenticated: %d", path, resp.StatusCode)
		}
	}
	basic := map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("me:"+readTok))}
	resp, b := e.do(t, "GET", "/docs/", "", "", basic)
	if resp.StatusCode != 200 || !bytes.Contains(b, []byte("swagger-ui-bundle.js")) || bytes.Contains(b, []byte("<script>")) {
		t.Fatalf("docs index: %d", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-eval") {
		t.Errorf("CSP %q", csp)
	}
	resp, b = e.do(t, "GET", "/docs/swagger-ui-bundle.js", "", "", basic)
	if resp.StatusCode != 200 || !bytes.Contains(b[:200], []byte("swagger-ui")) {
		t.Fatalf("bundle: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/docs/../openapi.yaml", "", "", basic); resp.StatusCode == 200 {
		t.Error("path traversal served")
	}
	resp, b = e.do(t, "GET", "/openapi.json", readTok, "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("spec: %d", resp.StatusCode)
	}
	var spec struct {
		OpenAPI string                               `json:"openapi"`
		Paths   map[string]map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(b, &spec); err != nil || spec.OpenAPI != "3.1.0" {
		t.Fatalf("spec: %v %s", err, spec.OpenAPI)
	}
	// Route inventory from the design, section 6.
	want := []string{
		"GET /api/v1/status", "GET /api/v1/people", "GET /api/v1/candidates", "GET /api/v1/candidates/{id}", "GET /api/v1/tags",
		"POST /api/v1/scans", "POST /api/v1/analyses", "POST /api/v1/plans",
		"GET /api/v1/plans", "GET /api/v1/plans/{id}", "POST /api/v1/plans/{id}/apply", "POST /api/v1/tag-adoptions",
		"POST /api/v1/reconciliations", "GET /api/v1/jobs", "GET /api/v1/jobs/{id}", "POST /api/v1/jobs/{id}/cancel",
		"POST /api/v1/control/pause", "POST /api/v1/control/resume", "GET /api/v1/sync/status",
		"POST /api/v1/sync/unknown-outcomes/{id}/resolve",
	}
	var got []string
	for path, ops := range spec.Paths {
		for method, op := range ops {
			got = append(got, strings.ToUpper(method)+" "+path)
			sec, _ := op["security"].([]any)
			if method == "post" {
				// Every mutation is operator-only and idempotent.
				if len(sec) != 1 || !strings.Contains(mustJSON(sec), "operatorToken") {
					t.Errorf("%s %s security %v", method, path, sec)
				}
				if !strings.Contains(mustJSON(op["parameters"]), "IdempotencyKey") {
					t.Errorf("%s %s lacks Idempotency-Key", method, path)
				}
			}
		}
	}
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("route inventory:\n got %v\nwant %v", got, want)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestSwaggerAssetsPinned(t *testing.T) {
	want := map[string]string{
		"docs/swagger-ui-bundle.js.gz": "36ef81d51bd5c46233f755a65940af586b8268a4a955728a98a37ddf8757a4d4",
		"docs/swagger-ui.css.gz":       "c79e36eeefcd73ec088e3571392583b58ef2f9341a6aa2f9575c124c552eb749",
	}
	for name, sum := range want {
		b, err := fs.ReadFile(web.Docs, name)
		if err != nil {
			t.Fatal(err)
		}
		got := sha256.Sum256(b)
		if hex.EncodeToString(got[:]) != sum {
			t.Errorf("%s digest changed; update web/docs/README.md after verifying provenance", name)
		}
	}
}
