// Package api implements the control-plane OpenAPI contract (api/openapi.yaml)
// on top of the ogen-generated bindings in internal/api/oas. Handlers only
// authenticate, validate and admit durable jobs; workers do the work.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/go-faster/jx"
	ogenerrors "github.com/ogen-go/ogen/ogenerrors"

	"github.com/jfroy/immich-skylight/internal/api/oas"
	"github.com/jfroy/immich-skylight/internal/recommend"
	"github.com/jfroy/immich-skylight/internal/state"
)

// Principals.
const (
	PrincipalReader   = "reader"
	PrincipalOperator = "operator"
)

type ctxKey int

const (
	principalKey ctxKey = iota
	presentedKey
)

// Handler implements oas.Handler and oas.SecurityHandler.
type Handler struct {
	svc        *recommend.Service
	readToken  []byte
	writeToken []byte
	log        *slog.Logger
}

var (
	_ oas.Handler         = (*Handler)(nil)
	_ oas.SecurityHandler = (*Handler)(nil)
)

// NewHandler returns the API handler.
func NewHandler(svc *recommend.Service, readToken, writeToken string, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	return &Handler{svc: svc, readToken: []byte(readToken), writeToken: []byte(writeToken), log: log}
}

func equal(a string, b []byte) bool {
	return len(b) > 0 && subtle.ConstantTimeCompare([]byte(a), b) == 1
}

// principalOf classifies a presented token (constant-time).
func (h *Handler) principalOf(token string) string {
	switch {
	case equal(token, h.writeToken):
		return PrincipalOperator
	case equal(token, h.readToken):
		return PrincipalReader
	}
	return ""
}

// HandleReaderToken authorizes reads with the reader token.
func (h *Handler) HandleReaderToken(ctx context.Context, _ oas.OperationName, t oas.ReaderToken) (context.Context, error) {
	if equal(t.Token, h.readToken) {
		return context.WithValue(ctx, principalKey, PrincipalReader), nil
	}
	return ctx, ogenerrors.ErrSkipServerSecurity
}

// HandleOperatorToken authorizes the operator token (reads and mutations).
func (h *Handler) HandleOperatorToken(ctx context.Context, _ oas.OperationName, t oas.OperatorToken) (context.Context, error) {
	if equal(t.Token, h.writeToken) {
		return context.WithValue(ctx, principalKey, PrincipalOperator), nil
	}
	return ctx, ogenerrors.ErrSkipServerSecurity
}

func principal(ctx context.Context) string {
	p, _ := ctx.Value(principalKey).(string)
	return p
}

// --- errors ---------------------------------------------------------------------

// problemError carries an explicit problem.
type problemError struct {
	status int
	code   string
	detail string
}

func (e *problemError) Error() string { return e.detail }

func problem(status int, code, detail string) error { return &problemError{status, code, detail} }

// NewError maps handler and framework errors to RFC 9457 problems.
func (h *Handler) NewError(ctx context.Context, err error) *oas.ProblemStatusCode {
	status, code, detail := http.StatusInternalServerError, "internal", "internal error"
	var pe *problemError
	var ae *recommend.APIError
	var se *ogenerrors.SecurityError
	var dpe *ogenerrors.DecodeParamsError
	var dre *ogenerrors.DecodeRequestError
	switch {
	case errors.As(err, &se):
		status, code, detail = http.StatusUnauthorized, "unauthorized", "a valid bearer token is required"
		if presented, _ := ctx.Value(presentedKey).(string); presented == PrincipalReader {
			status, code, detail = http.StatusForbidden, "forbidden", "the operator token is required for this operation"
		}
	case errors.As(err, &dpe), errors.As(err, &dre):
		status, code = requestProblem(err)
		detail = err.Error()
	case errors.As(err, &pe):
		status, code, detail = pe.status, pe.code, pe.detail
	case errors.As(err, &ae):
		status, code, detail = ae.Status, ae.Code, ae.Detail
	case errors.Is(err, state.ErrNotFound):
		status, code, detail = http.StatusNotFound, "not_found", "not found"
	case errors.Is(err, state.ErrStale):
		status, code, detail = http.StatusPreconditionFailed, "stale", err.Error()
	case errors.Is(err, state.ErrBusy):
		status, code, detail = http.StatusConflict, "busy", err.Error()
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		status, code, detail = http.StatusServiceUnavailable, "unavailable", "request canceled or timed out"
	default:
		h.log.ErrorContext(ctx, "control API error", "err", err)
	}
	return &oas.ProblemStatusCode{StatusCode: status, Response: newProblem(status, code, detail)}
}

// requestProblem classifies an error reading or validating a request.
func requestProblem(err error) (status int, code string) {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return http.StatusRequestEntityTooLarge, "too_large"
	}
	return http.StatusBadRequest, "invalid_request"
}

func newProblem(status int, code, detail string) oas.Problem {
	return oas.Problem{
		Type: "https://github.com/jfroy/immich-skylight/blob/main/docs/api-errors.md#" + code, Title: http.StatusText(status),
		Status: status, Detail: oas.NewOptString(detail), Code: oas.NewOptString(code),
	}
}

// --- mutations -------------------------------------------------------------------

func (h *Handler) submit(ctx context.Context, kind, route, key string, body any) (*oas.AcceptedHeaders, error) {
	op, _, err := h.svc.Submit(ctx, recommend.Submission{Kind: kind, Principal: principal(ctx), Route: route, IdempotencyKey: key, Body: body})
	if err != nil {
		return nil, err
	}
	job, err := h.job(ctx, op)
	if err != nil {
		return nil, err
	}
	return &oas.AcceptedHeaders{Location: "/api/v1/jobs/" + op.ID, Response: job}, nil
}

func (h *Handler) submitSync(ctx context.Context, kind, route, key string, body any) (state.Operation, error) {
	op, _, err := h.svc.Submit(ctx, recommend.Submission{Kind: kind, Principal: principal(ctx), Route: route, IdempotencyKey: key, Body: body})
	return op, err
}

// CreateScan implements createScan.
func (h *Handler) CreateScan(ctx context.Context, req *oas.ScanRequest, p oas.CreateScanParams) (*oas.AcceptedHeaders, error) {
	return h.submit(ctx, recommend.JobScan, "createScan", p.IdempotencyKey, recommend.ScanRequest{Kind: string(req.Kind)})
}

// CreateAnalysis implements createAnalysis.
func (h *Handler) CreateAnalysis(ctx context.Context, req *oas.AnalysisRequest, p oas.CreateAnalysisParams) (*oas.AcceptedHeaders, error) {
	r := recommend.AnalysisRequest{Purpose: string(req.Purpose), MaxAssets: req.MaxAssets}
	for _, id := range req.AssetIds {
		r.AssetIDs = append(r.AssetIDs, id.String())
	}
	for _, s := range req.Statuses {
		r.Statuses = append(r.Statuses, string(s))
	}
	return h.submit(ctx, recommend.JobAnalysis, "createAnalysis", p.IdempotencyKey, r)
}

// CreatePlan implements createPlan.
func (h *Handler) CreatePlan(ctx context.Context, req *oas.PlanRequest, p oas.CreatePlanParams) (*oas.AcceptedHeaders, error) {
	return h.submit(ctx, recommend.JobPlan, "createPlan", p.IdempotencyKey, recommend.PlanRequest{Kind: string(req.Kind)})
}

// ApplyPlan implements applyPlan.
func (h *Handler) ApplyPlan(ctx context.Context, p oas.ApplyPlanParams) (*oas.AcceptedHeaders, error) {
	return h.submit(ctx, recommend.JobPlanApply, "applyPlan:"+p.ID.String(), p.IdempotencyKey,
		recommend.ApplyRequest{PlanID: p.ID.String(), IfMatch: p.IfMatch})
}

// CreateTagAdoption implements createTagAdoption.
func (h *Handler) CreateTagAdoption(ctx context.Context, req *oas.TagAdoptionRequest, p oas.CreateTagAdoptionParams) (*oas.AcceptedHeaders, error) {
	return h.submit(ctx, recommend.JobTagAdoption, "createTagAdoption", p.IdempotencyKey, recommend.AdoptionRequest{
		Role: string(req.Role), TagID: req.TagID.String(), SelectorTransitionAck: req.SelectorTransitionAck, Note: req.Note.Value, IfMatch: p.IfMatch,
	})
}

// CreateReconciliation implements createReconciliation.
func (h *Handler) CreateReconciliation(ctx context.Context, req *oas.ReconciliationRequest, p oas.CreateReconciliationParams) (*oas.AcceptedHeaders, error) {
	return h.submit(ctx, recommend.JobReconciliation, "createReconciliation", p.IdempotencyKey, recommend.ReconcileRequest{
		Tags: req.Tags.Or(true), SyncNudge: req.SyncNudge.Or(true),
	})
}

// CancelJob implements cancelJob.
func (h *Handler) CancelJob(ctx context.Context, p oas.CancelJobParams) (*oas.Job, error) {
	if _, err := h.submitSync(ctx, recommend.JobCancel, "cancelJob:"+p.ID.String(), p.IdempotencyKey, recommend.CancelRequest{JobID: p.ID.String()}); err != nil {
		return nil, err
	}
	return h.GetJob(ctx, oas.GetJobParams{ID: p.ID})
}

// Pause implements pause.
func (h *Handler) Pause(ctx context.Context, req *oas.PauseRequest, p oas.PauseParams) (*oas.ControlState, error) {
	var scopes []string
	for _, s := range req.Scopes {
		scopes = append(scopes, string(s))
	}
	if _, err := h.submitSync(ctx, recommend.JobControl, "pause", p.IdempotencyKey, recommend.ControlRequest{Scopes: scopes, Reason: req.Reason.Value}); err != nil {
		return nil, err
	}
	return h.controlState(ctx), nil
}

// Resume implements resume.
func (h *Handler) Resume(ctx context.Context, req *oas.ResumeRequest, p oas.ResumeParams) (*oas.ControlState, error) {
	var scopes []string
	for _, s := range req.Scopes {
		scopes = append(scopes, string(s))
	}
	if _, err := h.submitSync(ctx, recommend.JobControl, "resume", p.IdempotencyKey, recommend.ControlRequest{Scopes: scopes, Resume: true}); err != nil {
		return nil, err
	}
	return h.controlState(ctx), nil
}

// ResolveUnknownOutcome implements resolveUnknownOutcome.
func (h *Handler) ResolveUnknownOutcome(ctx context.Context, req *oas.OutcomeResolution, p oas.ResolveUnknownOutcomeParams) (*oas.SyncStatus, error) {
	r := recommend.ResolveRequest{ID: p.ID, Resolution: string(req.Resolution), Note: req.Note}
	for _, m := range req.MessageIds {
		r.MessageIDs = append(r.MessageIDs, int(m))
	}
	if _, err := h.submitSync(ctx, recommend.JobSyncResolution, "resolveUnknownOutcome:"+strconv.FormatInt(p.ID, 10), p.IdempotencyKey, r); err != nil {
		return nil, err
	}
	return h.GetSyncStatus(ctx)
}

func (h *Handler) controlState(ctx context.Context) *oas.ControlState {
	c := h.svc.Control(ctx)
	out := &oas.ControlState{PublicationMode: oas.ControlStatePublicationMode(c.Publication), DryRun: c.DryRun, Paused: []oas.PauseScope{}}
	for _, s := range c.Paused {
		out.Paused = append(out.Paused, oas.PauseScope(s))
	}
	if c.Reason != "" {
		out.Reason = oas.NewOptNilString(c.Reason)
	}
	return out
}

// --- jobs --------------------------------------------------------------------------

// GetJob implements getJob.
func (h *Handler) GetJob(ctx context.Context, p oas.GetJobParams) (*oas.Job, error) {
	op, err := h.svc.Job(ctx, p.ID.String())
	if err != nil {
		return nil, err
	}
	j, err := h.job(ctx, op)
	return &j, err
}

func (h *Handler) job(_ context.Context, op state.Operation) (oas.Job, error) {
	id, err := uuid.Parse(op.ID)
	if err != nil {
		return oas.Job{}, err
	}
	j := oas.Job{
		ID: id, Kind: oas.JobKind(op.Kind), Status: oas.JobStatus(op.Status), Principal: oas.Principal(op.Principal),
		CreatedAt: op.CreatedAt, UpdatedAt: op.UpdatedAt, CancelRequested: op.CancelRequested,
		StartedAt: optTime(op.StartedAt), FinishedAt: optTime(op.FinishedAt),
		Links: oas.JobLinks{Self: "/api/v1/jobs/" + op.ID},
	}
	if m := rawMap(op.Request); m != nil {
		j.Request = oas.NewOptJobRequest(oas.JobRequest(m))
	}
	if m := rawMap(op.Effective); len(m) > 0 {
		j.Effective = oas.NewOptJobEffective(oas.JobEffective(m))
	}
	var prog struct {
		Phase  string           `json:"phase"`
		Done   int64            `json:"done"`
		Total  *int64           `json:"total"`
		Counts map[string]int64 `json:"counts"`
	}
	_ = json.Unmarshal(op.Progress, &prog)
	j.Progress = oas.JobProgress{Phase: prog.Phase, Done: prog.Done}
	if j.Progress.Phase == "" {
		j.Progress.Phase = op.Status
	}
	if prog.Total != nil {
		j.Progress.Total = oas.NewOptNilInt64(*prog.Total)
	}
	if len(prog.Counts) > 0 {
		j.Progress.Counts = oas.NewOptJobProgressCounts(prog.Counts)
	}
	if m := rawMap(op.Result); m != nil {
		j.Result = oas.NewOptNilJobResult(oas.JobResult(m))
	} else {
		j.Result.SetToNull()
	}
	if op.ErrorCode != "" {
		j.Error = oas.NewOptNilJobError(oas.JobError{Code: op.ErrorCode, Detail: op.ErrorDetail})
	} else {
		j.Error.SetToNull()
	}
	return j, nil
}

// rawMap converts a JSON object into a generated free-form map.
func rawMap(b json.RawMessage) map[string]jx.Raw {
	if len(b) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil || m == nil {
		// Non-object results are wrapped.
		return map[string]jx.Raw{"value": jx.Raw(b)}
	}
	out := make(map[string]jx.Raw, len(m))
	for k, v := range m {
		out[k] = jx.Raw(v)
	}
	return out
}

// ListJobs implements listJobs.
func (h *Handler) ListJobs(ctx context.Context, p oas.ListJobsParams) (*oas.JobPage, error) {
	f := state.OperationFilter{Limit: limitOf(p.Limit) + 1, Status: string(p.Status.Value), Kind: string(p.Kind.Value)}
	if p.Cursor.Set {
		t, id, err := decodeTimeCursor(p.Cursor.Value)
		if err != nil {
			return nil, err
		}
		f.BeforeCreated, f.BeforeID = t, id
	}
	ops, err := h.svc.Jobs(ctx, f)
	if err != nil {
		return nil, err
	}
	page := &oas.JobPage{Items: []oas.Job{}}
	for i, op := range ops {
		if i == limitOf(p.Limit) {
			page.NextCursor = oas.NewOptNilString(encodeTimeCursor(ops[i-1].CreatedAt, ops[i-1].ID))
			break
		}
		j, err := h.job(ctx, op)
		if err != nil {
			return nil, err
		}
		page.Items = append(page.Items, j)
	}
	if !page.NextCursor.Set {
		page.NextCursor.SetToNull()
	}
	return page, nil
}

// --- reads ---------------------------------------------------------------------------

// GetStatus implements getStatus.
func (h *Handler) GetStatus(ctx context.Context) (*oas.Status, error) {
	st, err := h.svc.Status(ctx)
	if err != nil {
		return nil, err
	}
	pol := st.Policy
	interval, _ := time.ParseDuration(pol.RotationInterval)
	out := &oas.Status{
		Version: st.Version, State: oas.StatusState(st.State), Reasons: nonNil(st.Reasons),
		PublicationMode: oas.StatusPublicationMode(st.Control.Publication), DryRun: st.Control.DryRun,
		SyncPolicy: oas.StatusSyncPolicy(st.SyncPolicy), ScopeNotice: st.ScopeNotice,
		Policy: oas.PolicySummary{
			Hash: st.PolicyHash, PersonMatch: oas.PolicySummaryPersonMatch(pol.PersonMatch), PersonCount: len(pol.PersonIDs),
			Target: pol.Target, RotationIntervalSeconds: int64(interval.Seconds()), RotationFraction: pol.RotationFraction,
			MinQuality: pol.MinQuality, Architecture: pol.Architecture, Rendition: pol.Rendition,
		},
		Paused: []oas.PauseScope{},
		Bootstrap: oas.StatusBootstrap{Complete: st.Bootstrap, ScanRunning: st.ScanRunning,
			LastFullScanAt: optTime(st.LastFull), LastIncrementalScanAt: optTime(st.LastIncr)},
		Queue: oas.StatusQueue{PendingIngest: st.Queue.PendingIngest, PendingAnalysis: st.Queue.PendingAnalysis,
			Leased: st.Queue.Leased, ActiveJobs: st.ActiveJobs},
		Candidates: oas.StatusCandidates{Qualified: st.Qualified, ByStatus: oas.StatusCandidatesByStatus(st.ByStatus)},
		Selection: oas.SelectionStatus{
			Target: st.Target, Desired: st.Desired, Observed: st.Observed, Shortfall: st.Shortfall,
			NextRotationAt: optTime(st.Schedule.NextRotationAt), LastEpoch: st.Schedule.LastEpoch,
			SelectionRevision: st.Schedule.SelectionRevision, ProjectionGeneration: st.Schedule.ProjectionGeneration,
			ProjectionState: oas.SelectionStatusProjectionState(st.ProjState),
		},
		Tags:      oas.StatusTags{Candidate: tagBinding(st.Candidate), Publish: tagBinding(st.Publish)},
		Inference: inferenceStatus(st.Inference),
		Sync: oas.StatusSync{Ready: st.Sync.Ready, ManagedReady: st.Sync.ManagedReady, LastPassAt: optTime(st.Sync.LastPassAt),
			UnknownOutcomes: oas.NewOptInt(st.UnknownOps)},
	}
	if out.Candidates.ByStatus == nil {
		out.Candidates.ByStatus = oas.StatusCandidatesByStatus{}
	}
	for _, p := range st.Control.Paused {
		out.Paused = append(out.Paused, oas.PauseScope(p))
	}
	if !st.Queue.OldestPending.IsZero() {
		out.Queue.OldestPendingAgeSeconds = oas.NewOptNilInt64(int64(time.Since(st.Queue.OldestPending).Seconds()))
	} else {
		out.Queue.OldestPendingAgeSeconds.SetToNull()
	}
	if st.Schedule.ActivePlanID != "" {
		if id, err := uuid.Parse(st.Schedule.ActivePlanID); err == nil {
			out.Selection.ActivePlanID = oas.NewOptNilUUID(id)
		}
	} else {
		out.Selection.ActivePlanID.SetToNull()
	}
	if st.Sync.LastResult != "" {
		out.Sync.LastResult = oas.NewOptNilString(st.Sync.LastResult)
	} else {
		out.Sync.LastResult.SetToNull()
	}
	return out, nil
}

func inferenceStatus(v recommend.InferenceView) oas.InferenceStatus {
	out := oas.InferenceStatus{Enabled: v.Enabled, Architecture: v.Arch,
		Circuit: oas.InferenceStatusCircuitClosed, Stages: []oas.InferenceStatusStagesItem{}}
	if v.CircuitOpen {
		out.Circuit = oas.InferenceStatusCircuitOpen
	}
	if v.Provider != "" {
		out.Provider = oas.NewOptString(v.Provider)
	}
	if v.Model != "" {
		out.Model, out.ModelRevision = oas.NewOptString(v.Model), oas.NewOptString(v.Revision)
	}
	for _, s := range v.Stages {
		it := oas.InferenceStatusStagesItem{Name: s.Name, Role: oas.InferenceStatusStagesItemRole(s.Role), Analyzer: s.Analyzer}
		if s.Revision != "" {
			it.Revision = oas.NewOptString(s.Revision)
		}
		out.Stages = append(out.Stages, it)
	}
	return out
}

func tagBinding(v recommend.TagView) oas.TagBinding {
	st := v.State
	if st == "" {
		st = "unbound"
	}
	b := oas.TagBinding{Role: oas.TagBindingRole(v.Role), Path: v.Path, Mode: oas.TagBindingMode(v.Mode), State: oas.TagBindingState(st),
		Desired: v.Desired, Observed: v.Observed, Missing: v.Missing, Unexpected: v.Unexpected,
		PendingOperations: v.Pending, UnknownOperations: v.Unknown, ObservedAt: optTime(v.ObservedAt)}
	if id, err := uuid.Parse(v.TagID); err == nil {
		b.TagID = oas.NewOptNilUUID(id)
	} else {
		b.TagID.SetToNull()
	}
	if v.Detail != "" {
		b.Detail = oas.NewOptNilString(v.Detail)
	} else {
		b.Detail.SetToNull()
	}
	return b
}

// ListPeople implements listPeople.
func (h *Handler) ListPeople(ctx context.Context, p oas.ListPeopleParams) (*oas.PeoplePage, error) {
	page := 1
	if p.Cursor.Set {
		n, err := strconv.Atoi(p.Cursor.Value)
		if err != nil || n < 1 {
			return nil, problem(http.StatusBadRequest, "invalid_cursor", "invalid cursor")
		}
		page = n
	}
	people, more, err := h.svc.People(ctx, page, limitOf(p.Limit), p.WithHidden.Or(false))
	if err != nil {
		return nil, problem(http.StatusServiceUnavailable, "immich_unavailable", "reading Immich people: "+err.Error())
	}
	out := &oas.PeoplePage{Items: []oas.Person{}}
	for _, x := range people {
		id, err := uuid.Parse(x.ID)
		if err != nil {
			continue
		}
		out.Items = append(out.Items, oas.Person{ID: id, Name: x.Name, IsHidden: x.Hidden, Configured: x.Configured})
	}
	if more {
		out.NextCursor = oas.NewOptNilString(strconv.Itoa(page + 1))
	} else {
		out.NextCursor.SetToNull()
	}
	return out, nil
}

// ListCandidates implements listCandidates.
func (h *Handler) ListCandidates(ctx context.Context, p oas.ListCandidatesParams) (*oas.CandidatePage, error) {
	limit := limitOf(p.Limit)
	f := state.AssetFilter{Limit: limit + 1, Status: string(p.Status.Value)}
	if p.Qualified.Set {
		v := p.Qualified.Value
		f.Qualified = &v
	}
	if p.Selected.Set {
		v := p.Selected.Value
		f.Selected = &v
	}
	if p.Cursor.Set {
		b, err := base64.RawURLEncoding.DecodeString(p.Cursor.Value)
		if err != nil {
			return nil, problem(http.StatusBadRequest, "invalid_cursor", "invalid cursor")
		}
		f.AfterID = string(b)
	}
	views, err := h.svc.Candidates(ctx, f)
	if err != nil {
		return nil, err
	}
	out := &oas.CandidatePage{Items: []oas.Candidate{}}
	for i, v := range views {
		if i == limit {
			out.NextCursor = oas.NewOptNilString(base64.RawURLEncoding.EncodeToString([]byte(views[i-1].Asset.ID)))
			break
		}
		if c, ok := candidate(v); ok {
			out.Items = append(out.Items, c)
		}
	}
	if !out.NextCursor.Set {
		out.NextCursor.SetToNull()
	}
	return out, nil
}

func candidate(v recommend.CandidateView) (oas.Candidate, bool) {
	a := v.Asset
	id, err := uuid.Parse(a.ID)
	if err != nil {
		return oas.Candidate{}, false
	}
	c := oas.Candidate{
		ID: id, Status: oas.CandidateStatus(a.Status), ReasonCodes: nonNil(a.ReasonCodes), Qualified: a.Qualified, Selected: v.Selected,
		Score: optFloat(a.Score), Quality: optFloat(a.Quality), Engagement: optFloat(a.Engagement), CapturedAt: optTime(a.CapturedAt),
		MatchedPeople: []uuid.UUID{}, CandidateTag: oas.Membership{Desired: v.CandidateTag[0], Observed: v.CandidateTag[1]},
		PublishTag: oas.Membership{Desired: v.PublishTag[0], Observed: v.PublishTag[1]}, ImmichURL: v.ImmichURL,
		DecidedAt: optTime(a.DecidedAt), UpdatedAt: a.UpdatedAt,
	}
	for _, p := range a.MatchedPeople {
		if u, err := uuid.Parse(p); err == nil {
			c.MatchedPeople = append(c.MatchedPeople, u)
		}
	}
	return c, true
}

// GetCandidate implements getCandidate.
func (h *Handler) GetCandidate(ctx context.Context, p oas.GetCandidateParams) (*oas.CandidateDetail, error) {
	v, err := h.svc.Candidate(ctx, p.ID.String())
	if err != nil {
		return nil, err
	}
	c, ok := candidate(v)
	if !ok {
		return nil, state.ErrNotFound
	}
	d := &oas.CandidateDetail{
		ID: c.ID, Status: c.Status, ReasonCodes: c.ReasonCodes, Qualified: c.Qualified, Selected: c.Selected, Score: c.Score,
		Quality: c.Quality, Engagement: c.Engagement, CapturedAt: c.CapturedAt, MatchedPeople: c.MatchedPeople,
		CandidateTag: c.CandidateTag, PublishTag: c.PublishTag, ImmichURL: c.ImmichURL, DecidedAt: c.DecidedAt, UpdatedAt: c.UpdatedAt,
		Explanation: v.Explanation, Stages: []oas.StageEvidence{}, History: []oas.HistoryEvent{},
	}
	if v.Asset.RenditionDigest != "" {
		d.RenditionDigest = oas.NewOptNilString(v.Asset.RenditionDigest)
	} else {
		d.RenditionDigest.SetToNull()
	}
	if v.Asset.Width > 0 {
		d.Width, d.Height = oas.NewOptNilInt(v.Asset.Width), oas.NewOptNilInt(v.Asset.Height)
	} else {
		d.Width.SetToNull()
		d.Height.SetToNull()
	}
	for _, e := range v.Evidence {
		var ev struct {
			Coverage struct {
				Views    int  `json:"views"`
				Complete bool `json:"complete"`
			} `json:"coverage"`
		}
		_ = json.Unmarshal([]byte(e.Evidence), &ev)
		d.Stages = append(d.Stages, oas.StageEvidence{Stage: e.Stage, Role: oas.StageEvidenceRole(e.Role), Analyzer: e.AnalyzerID,
			Revision: e.Revision, Result: oas.StageResult(e.Result), ReasonCodes: nonNil(e.ReasonCodes),
			CoverageComplete: ev.Coverage.Complete, Views: ev.Coverage.Views, CreatedAt: e.CreatedAt})
	}
	for _, e := range v.History {
		he := oas.HistoryEvent{Event: oas.HistoryEventEvent(e.Event), At: e.At}
		if id, err := uuid.Parse(e.PlanID); err == nil {
			he.PlanID = oas.NewOptNilUUID(id)
		} else {
			he.PlanID.SetToNull()
		}
		if e.Reason != "" {
			he.Reason = oas.NewOptNilString(e.Reason)
		} else {
			he.Reason.SetToNull()
		}
		d.History = append(d.History, he)
	}
	return d, nil
}

// GetTags implements getTags.
func (h *Handler) GetTags(ctx context.Context) (*oas.TagsStatus, error) {
	v, err := h.svc.Tags(ctx)
	if err != nil {
		return nil, err
	}
	out := &oas.TagsStatus{Candidate: tagBinding(v.Candidate), Publish: tagBinding(v.Publish), Adoptions: []oas.AdoptionPreview{},
		Selectors: oas.TagsStatusSelectors{ImmichTags: nonNil(v.ImmichTags), Favorites: v.Favorites, FrameTags: v.FrameTags,
			SyncPolicy: oas.TagsStatusSelectorsSyncPolicy(v.SyncPolicy)}}
	for _, a := range v.Adoptions {
		id, err := uuid.Parse(a.TagID)
		if err != nil {
			continue
		}
		ap := oas.AdoptionPreview{Role: oas.AdoptionPreviewRole(a.Role), TagID: id, Path: a.Path, Etag: a.ETag,
			ExistingMembers: a.ExistingMembers, WouldRemove: a.WouldRemove, SelectorTransitionRemovals: a.SelectorTransitionRemovals, SampleRemove: []uuid.UUID{}}
		for _, s := range a.SampleRemove {
			if u, err := uuid.Parse(s); err == nil {
				ap.SampleRemove = append(ap.SampleRemove, u)
			}
		}
		out.Adoptions = append(out.Adoptions, ap)
	}
	return out, nil
}

// ListPlans implements listPlans.
func (h *Handler) ListPlans(ctx context.Context, p oas.ListPlansParams) (*oas.PlanPage, error) {
	limit := limitOf(p.Limit)
	var before time.Time
	var beforeID string
	if p.Cursor.Set {
		t, id, err := decodeTimeCursor(p.Cursor.Value)
		if err != nil {
			return nil, err
		}
		before, beforeID = t, id
	}
	plans, err := h.svc.Plans(ctx, before, beforeID, limit+1)
	if err != nil {
		return nil, err
	}
	out := &oas.PlanPage{Items: []oas.Plan{}}
	for i, pl := range plans {
		if i == limit {
			out.NextCursor = oas.NewOptNilString(encodeTimeCursor(plans[i-1].CreatedAt, plans[i-1].ID))
			break
		}
		out.Items = append(out.Items, plan(pl))
	}
	if !out.NextCursor.Set {
		out.NextCursor.SetToNull()
	}
	return out, nil
}

// GetPlan implements getPlan.
func (h *Handler) GetPlan(ctx context.Context, p oas.GetPlanParams) (*oas.PlanHeaders, error) {
	pl, err := h.svc.Plan(ctx, p.ID.String())
	if err != nil {
		return nil, err
	}
	return &oas.PlanHeaders{ETag: recommend.PlanETag(pl), Response: plan(pl)}, nil
}

func plan(p state.Plan) oas.Plan {
	id, _ := uuid.Parse(p.ID)
	out := oas.Plan{ID: id, Kind: oas.PlanKind(p.Kind), Status: oas.PlanStatus(p.Status), Epoch: p.Epoch, ConsumesEpoch: p.ConsumesEpoch,
		PolicyHash: p.PolicyHash, BaseRevision: p.BaseRevision, Etag: recommend.PlanETag(p), CreatedAt: p.CreatedAt,
		ApprovedAt: optTime(p.ApprovedAt), CompletedAt: optTime(p.CompletedAt), Target: p.Target, DesiredCount: len(p.Desired),
		Shortfall: p.Shortfall, Adds: []oas.PlanChange{}, Removes: []oas.PlanChange{}, Warnings: nonNil(p.Warnings),
		SyncImpact: oas.PlanSyncImpact{Frames: p.SyncImpact.Frames, UploadsExpected: p.SyncImpact.UploadsExpected, DeletesExpected: p.SyncImpact.DeletesExpected}}
	if p.ApprovedBy != "" {
		out.ApprovedBy = oas.NewOptNilString(p.ApprovedBy)
	} else {
		out.ApprovedBy.SetToNull()
	}
	conv := func(c state.PlanChange) oas.PlanChange {
		aid, _ := uuid.Parse(c.AssetID)
		pc := oas.PlanChange{AssetID: aid, Reason: c.Reason, Urgent: c.Urgent, Score: optFloat(c.Score)}
		if pid, err := uuid.Parse(c.Pair); err == nil {
			pc.Pair = oas.NewOptNilUUID(pid)
		} else {
			pc.Pair.SetToNull()
		}
		return pc
	}
	for _, c := range p.Adds {
		out.Adds = append(out.Adds, conv(c))
	}
	for _, c := range p.Removes {
		out.Removes = append(out.Removes, conv(c))
	}
	return out
}

// GetSyncStatus implements getSyncStatus.
func (h *Handler) GetSyncStatus(ctx context.Context) (*oas.SyncStatus, error) {
	v, err := h.svc.SyncStatus(ctx)
	if err != nil {
		return nil, err
	}
	r := v.Report
	out := &oas.SyncStatus{Ready: r.Ready, LastPassAt: optTime(r.LastPassAt), Frames: []oas.SyncStatusFramesItem{},
		UnknownOutcomes: []oas.SyncStatusUnknownOutcomesItem{},
		Managed: oas.SyncStatusManaged{Enabled: r.ManagedEnabled, Ready: r.ManagedReady, Approved: r.Approved, Denied: r.Denied, Blocked: r.Blocked,
			SnapshotCompletedAt: optTime(r.CompletedAt)}}
	if r.Generation > 0 {
		out.Managed.SnapshotGeneration = oas.NewOptNilInt64(r.Generation)
	} else {
		out.Managed.SnapshotGeneration.SetToNull()
	}
	if r.LastResult != "" {
		out.LastResult = oas.NewOptNilString(r.LastResult)
	} else {
		out.LastResult.SetToNull()
	}
	for _, f := range r.Frames {
		out.Frames = append(out.Frames, oas.SyncStatusFramesItem{FrameID: f.FrameID, Tracked: f.Tracked, PendingUploads: f.PendingUploads,
			PendingDeletes: f.PendingDeletes, RetainedPendingReplacement: f.RetainedPendingReplacement})
	}
	for _, u := range v.Unknown {
		it := oas.SyncStatusUnknownOutcomesItem{ID: u.ID, AssetID: u.AssetID, FrameID: u.FrameID,
			Action: oas.SyncStatusUnknownOutcomesItemAction(u.Action), StartedAt: u.StartedAt}
		if u.Detail != "" {
			it.Detail = oas.NewOptNilString(u.Detail)
		} else {
			it.Detail.SetToNull()
		}
		out.UnknownOutcomes = append(out.UnknownOutcomes, it)
	}
	return out, nil
}

// --- helpers -----------------------------------------------------------------------------

func limitOf(o oas.OptInt) int {
	if o.Set && o.Value > 0 {
		return min(o.Value, 200)
	}
	return 50
}

func optTime(t time.Time) oas.OptNilDateTime {
	if t.IsZero() {
		var o oas.OptNilDateTime
		o.SetToNull()
		return o
	}
	return oas.NewOptNilDateTime(t.UTC())
}

func optFloat(f *float64) oas.OptNilFloat64 {
	if f == nil {
		var o oas.OptNilFloat64
		o.SetToNull()
		return o
	}
	return oas.NewOptNilFloat64(*f)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func encodeTimeCursor(t time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(t.UTC().Format(time.RFC3339Nano) + "|" + id))
}

func decodeTimeCursor(c string) (time.Time, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", problem(http.StatusBadRequest, "invalid_cursor", "invalid cursor")
	}
	ts, id, ok := strings.Cut(string(b), "|")
	t, err := time.Parse(time.RFC3339Nano, ts)
	if !ok || err != nil {
		return time.Time{}, "", problem(http.StatusBadRequest, "invalid_cursor", "invalid cursor")
	}
	return t, id, nil
}
