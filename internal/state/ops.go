package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Operation statuses.
const (
	OpAccepted  = "accepted"
	OpRunning   = "running"
	OpSucceeded = "succeeded"
	OpPartial   = "partial"
	OpFailed    = "failed"
	OpCanceled  = "canceled"
	OpDeferred  = "deferred"
)

// Sentinel errors for operation admission and fencing.
var (
	ErrIdempotencyConflict = errors.New("idempotency key reused with a different request")
	ErrOverloaded          = errors.New("too many queued jobs")
	ErrBusy                = errors.New("a job of this kind is already active")
	ErrNotFound            = errors.New("not found")
	ErrLeaseLost           = errors.New("lease lost (a newer worker owns this work)")
)

// Operation is a durable control-plane job.
type Operation struct {
	ID              string
	Kind            string
	Principal       string
	Route           string
	IdempotencyKey  string
	RequestHash     string
	Request         json.RawMessage
	Effective       json.RawMessage
	Status          string
	Progress        json.RawMessage
	Checkpoint      json.RawMessage
	Result          json.RawMessage // nil when absent
	ErrorCode       string
	ErrorDetail     string
	CancelRequested bool
	LeaseGeneration int64
	Attempts        int
	CreatedAt       time.Time
	UpdatedAt       time.Time
	StartedAt       time.Time
	FinishedAt      time.Time
	NextAttemptAt   time.Time
}

// Active reports whether the operation has not reached a terminal state.
func (o Operation) Active() bool {
	return o.Status == OpAccepted || o.Status == OpRunning || o.Status == OpDeferred
}

// NewOperation describes an admission request.
type NewOperation struct {
	Kind, Principal, Route, IdempotencyKey, RequestHash string
	Request, Effective                                  json.RawMessage
	// Singleton rejects admission while another active job of Kind exists.
	Singleton bool
	// Completed records a synchronously finished operation (e.g. pause).
	Completed *Completion
	// MaxActive bounds accepted+running jobs (0 = unbounded).
	MaxActive int
}

// Completion is a terminal outcome.
type Completion struct {
	Status      string
	Result      json.RawMessage
	ErrorCode   string
	ErrorDetail string
}

// AdmitOperation durably records a new job, or returns the existing one for
// a replayed idempotency key with the same request hash. The returned bool
// is true for a replay. The commit happens before this returns, so callers
// may acknowledge the job afterwards.
func (s *State) AdmitOperation(ctx context.Context, n NewOperation, now time.Time) (Operation, bool, error) {
	var out Operation
	replay := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		existing, err := scanOperation(tx.QueryRowContext(ctx, opSelect+` WHERE principal = ? AND route = ? AND idempotency_key = ?`,
			n.Principal, n.Route, n.IdempotencyKey))
		switch {
		case err == nil:
			if existing.RequestHash != n.RequestHash {
				return ErrIdempotencyConflict
			}
			out, replay = existing, true
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if n.Completed == nil {
			if n.MaxActive > 0 {
				var active int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_operation WHERE status IN ('accepted','running','deferred')`).Scan(&active); err != nil {
					return err
				}
				if active >= n.MaxActive {
					return ErrOverloaded
				}
			}
			if n.Singleton {
				var active int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_operation WHERE kind = ? AND status IN ('accepted','running','deferred')`, n.Kind).Scan(&active); err != nil {
					return err
				}
				if active > 0 {
					return ErrBusy
				}
			}
		}
		out = Operation{
			ID: newUUID(), Kind: n.Kind, Principal: n.Principal, Route: n.Route,
			IdempotencyKey: n.IdempotencyKey, RequestHash: n.RequestHash,
			Request: orEmpty(n.Request), Effective: orEmpty(n.Effective),
			Status: OpAccepted, Progress: json.RawMessage(`{}`), Checkpoint: json.RawMessage(`{}`),
			CreatedAt: now, UpdatedAt: now,
		}
		if c := n.Completed; c != nil {
			out.Status, out.Result, out.ErrorCode, out.ErrorDetail = c.Status, c.Result, c.ErrorCode, c.ErrorDetail
			out.StartedAt, out.FinishedAt = now, now
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO api_operation(id, kind, principal, route, idempotency_key, request_hash, request, effective,
			status, result, error_code, error_detail, created_at, updated_at, started_at, finished_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			out.ID, out.Kind, out.Principal, out.Route, out.IdempotencyKey, out.RequestHash, string(out.Request), string(out.Effective),
			out.Status, nullJSON(out.Result), nullStr(out.ErrorCode), nullStr(out.ErrorDetail), ts(now), ts(now), nullTime(out.StartedAt), nullTime(out.FinishedAt))
		return err
	})
	return out, replay, err
}

// GetOperation returns one operation.
func (s *State) GetOperation(ctx context.Context, id string) (Operation, error) {
	op, err := scanOperation(s.db.QueryRowContext(ctx, opSelect+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return op, ErrNotFound
	}
	return op, err
}

// OperationFilter narrows ListOperations.
type OperationFilter struct {
	Status, Kind string
	// BeforeCreated/BeforeID form a keyset cursor: strictly older rows.
	BeforeCreated time.Time
	BeforeID      string
	Limit         int
}

// ListOperations returns operations newest first.
func (s *State) ListOperations(ctx context.Context, f OperationFilter) ([]Operation, error) {
	q := opSelect + ` WHERE 1=1`
	var args []any
	if f.Status != "" {
		q += ` AND status = ?`
		args = append(args, f.Status)
	}
	if f.Kind != "" {
		q += ` AND kind = ?`
		args = append(args, f.Kind)
	}
	if !f.BeforeCreated.IsZero() {
		q += ` AND (created_at < ? OR (created_at = ? AND id < ?))`
		args = append(args, ts(f.BeforeCreated), ts(f.BeforeCreated), f.BeforeID)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, max(f.Limit, 1))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Operation
	for rows.Next() {
		op, err := scanOperation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// ClaimOperation leases the oldest runnable job whose kind is in kinds: an
// accepted job, a deferred job whose retry time has come, or a running job
// whose lease expired (worker crash). The lease generation fences stale
// workers' later writes.
func (s *State) ClaimOperation(ctx context.Context, kinds []string, owner string, lease time.Duration, now time.Time) (*Operation, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	var out *Operation
	err := s.tx(ctx, func(tx *sql.Tx) error {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")
		args := []any{}
		for _, k := range kinds {
			args = append(args, k)
		}
		args = append(args, ts(now), ts(now))
		op, err := scanOperation(tx.QueryRowContext(ctx, opSelect+` WHERE kind IN (`+ph+`) AND (
				status = 'accepted'
				OR (status = 'deferred' AND next_attempt_at <= ?)
				OR (status = 'running' AND lease_expires_at <= ?))
			ORDER BY created_at LIMIT 1`, args...))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		op.LeaseGeneration++
		op.Attempts++
		op.Status = OpRunning
		if op.StartedAt.IsZero() {
			op.StartedAt = now
		}
		_, err = tx.ExecContext(ctx, `UPDATE api_operation SET status = 'running', lease_owner = ?, lease_expires_at = ?,
			lease_generation = ?, attempts = ?, started_at = ?, updated_at = ? WHERE id = ?`,
			owner, ts(now.Add(lease)), op.LeaseGeneration, op.Attempts, ts(op.StartedAt), ts(now), op.ID)
		out = &op
		return err
	})
	return out, err
}

// RenewOperationLease extends a lease if the generation still matches, and
// reports whether cancellation was requested.
func (s *State) RenewOperationLease(ctx context.Context, id string, gen int64, lease time.Duration, now time.Time) (canceled bool, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var cur int64
		var cancel int
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT lease_generation, cancel_requested, status FROM api_operation WHERE id = ?`, id).Scan(&cur, &cancel, &status); err != nil {
			return err
		}
		if cur != gen || status != OpRunning {
			return ErrLeaseLost
		}
		canceled = cancel != 0
		_, err := tx.ExecContext(ctx, `UPDATE api_operation SET lease_expires_at = ?, updated_at = ? WHERE id = ?`, ts(now.Add(lease)), ts(now), id)
		return err
	})
	return canceled, err
}

// OperationUpdate is a fenced progress/checkpoint write. Nil fields are kept.
type OperationUpdate struct {
	Progress   json.RawMessage
	Checkpoint json.RawMessage
	Result     json.RawMessage
}

// UpdateOperation persists progress, a resumable checkpoint and partial
// results. Stale lease generations are rejected.
func (s *State) UpdateOperation(ctx context.Context, id string, gen int64, u OperationUpdate, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE api_operation SET
			progress = COALESCE(?, progress), checkpoint = COALESCE(?, checkpoint), result = COALESCE(?, result), updated_at = ?
		WHERE id = ? AND lease_generation = ? AND status = 'running'`,
		nullJSON(u.Progress), nullJSON(u.Checkpoint), nullJSON(u.Result), ts(now), id, gen)
	return fenced(res, err)
}

// FinishOperation records a terminal (or deferred) outcome, fenced by lease.
// For OpDeferred, retryAt schedules the next claim.
func (s *State) FinishOperation(ctx context.Context, id string, gen int64, c Completion, retryAt, now time.Time) error {
	finished := any(ts(now))
	if c.Status == OpDeferred {
		finished = nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE api_operation SET status = ?, result = COALESCE(?, result), error_code = ?, error_detail = ?,
			lease_owner = NULL, lease_expires_at = NULL, next_attempt_at = ?, finished_at = ?, updated_at = ?
		WHERE id = ? AND lease_generation = ? AND status = 'running'`,
		c.Status, nullJSON(c.Result), nullStr(c.ErrorCode), nullStr(c.ErrorDetail), nullTime(retryAt), finished, ts(now), id, gen)
	return fenced(res, err)
}

// RequestCancel marks a job for cooperative cancellation. Accepted or
// deferred jobs that never started running are canceled immediately.
// Canceling a finished job is an idempotent no-op.
func (s *State) RequestCancel(ctx context.Context, id string, now time.Time) (Operation, error) {
	var out Operation
	err := s.tx(ctx, func(tx *sql.Tx) error {
		op, err := scanOperation(tx.QueryRowContext(ctx, opSelect+` WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		switch op.Status {
		case OpAccepted, OpDeferred:
			_, err = tx.ExecContext(ctx, `UPDATE api_operation SET status = 'canceled', cancel_requested = 1, finished_at = ?, updated_at = ?,
				lease_owner = NULL, lease_expires_at = NULL, error_code = 'canceled', error_detail = 'canceled before completion' WHERE id = ?`, ts(now), ts(now), id)
		case OpRunning:
			_, err = tx.ExecContext(ctx, `UPDATE api_operation SET cancel_requested = 1, updated_at = ? WHERE id = ?`, ts(now), id)
		}
		if err != nil {
			return err
		}
		out, err = scanOperation(tx.QueryRowContext(ctx, opSelect+` WHERE id = ?`, id))
		return err
	})
	return out, err
}

// CountActiveOperations returns accepted/running/deferred job counts.
func (s *State) CountActiveOperations(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_operation WHERE status IN ('accepted','running','deferred')`).Scan(&n)
	return n, err
}

const opSelect = `SELECT id, kind, principal, route, idempotency_key, request_hash, request, effective, status, progress, checkpoint,
	result, error_code, error_detail, cancel_requested, lease_generation, attempts, created_at, updated_at, started_at, finished_at, next_attempt_at
	FROM api_operation`

type rowScanner interface{ Scan(...any) error }

func scanOperation(r rowScanner) (Operation, error) {
	var o Operation
	var req, eff, prog, cp string
	var result, ecode, edetail, started, finished, next sql.NullString
	var created, updated string
	var cancel int
	err := r.Scan(&o.ID, &o.Kind, &o.Principal, &o.Route, &o.IdempotencyKey, &o.RequestHash, &req, &eff, &o.Status, &prog, &cp,
		&result, &ecode, &edetail, &cancel, &o.LeaseGeneration, &o.Attempts, &created, &updated, &started, &finished, &next)
	if err != nil {
		return o, err
	}
	o.Request, o.Effective, o.Progress, o.Checkpoint = json.RawMessage(req), json.RawMessage(eff), json.RawMessage(prog), json.RawMessage(cp)
	if result.Valid {
		o.Result = json.RawMessage(result.String)
	}
	o.ErrorCode, o.ErrorDetail = ecode.String, edetail.String
	o.CancelRequested = cancel != 0
	o.CreatedAt, o.UpdatedAt = parseTS(created), parseTS(updated)
	o.StartedAt, o.FinishedAt, o.NextAttemptAt = parseTS(started.String), parseTS(finished.String), parseTS(next.String)
	return o, nil
}

// AuditEntry is one redacted control-plane request record.
type AuditEntry struct {
	At          time.Time
	Principal   string
	Method      string
	Route       string
	Status      int
	OperationID string
	Detail      string
}

// Audit appends a redacted audit record.
func (s *State) Audit(ctx context.Context, e AuditEntry) error {
	if len(e.Detail) > 500 {
		e.Detail = e.Detail[:500]
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO api_audit(at, principal, method, route, status, operation_id, detail) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		ts(e.At), e.Principal, e.Method, e.Route, e.Status, nullStr(e.OperationID), nullStr(e.Detail))
	return err
}

// PruneRecords deletes audit records and terminal operations older than
// cutoff.
func (s *State) PruneRecords(ctx context.Context, cutoff time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM api_audit WHERE at < ?`, ts(cutoff)); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM api_operation WHERE finished_at IS NOT NULL AND finished_at < ?
		AND status IN ('succeeded','failed','canceled','partial')`, ts(cutoff))
	return err
}

// Pause scopes.
const (
	PauseAnalysis             = "analysis"
	PauseProjection           = "projection"
	PauseAutomaticPublication = "automatic_publication"
	PauseAllWrites            = "all_writes"
)

// PauseState is the set of paused scopes and the latest reason.
type PauseState struct {
	Scopes map[string]bool
	Reason string
}

// Paused reports whether scope is paused; all_writes also pauses every
// write scope (projection, automatic publication).
func (p PauseState) Paused(scope string) bool {
	if p.Scopes[scope] {
		return true
	}
	return scope != PauseAnalysis && p.Scopes[PauseAllWrites]
}

// List returns paused scopes in canonical order.
func (p PauseState) List() []string {
	var out []string
	for _, s := range []string{PauseAnalysis, PauseProjection, PauseAutomaticPublication, PauseAllWrites} {
		if p.Scopes[s] {
			out = append(out, s)
		}
	}
	return out
}

// SetPaused persists scoped pause flags.
func (s *State) SetPaused(ctx context.Context, scopes []string, paused bool, reason, principal string, now time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, sc := range scopes {
			if _, err := tx.ExecContext(ctx, `INSERT INTO recommend_control(scope, paused, reason, principal, updated_at) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(scope) DO UPDATE SET paused = excluded.paused, reason = excluded.reason, principal = excluded.principal, updated_at = excluded.updated_at`,
				sc, b2i(paused), nullStr(reason), principal, ts(now)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Pauses returns the persisted pause state.
func (s *State) Pauses(ctx context.Context) (PauseState, error) {
	p := PauseState{Scopes: map[string]bool{}}
	rows, err := s.db.QueryContext(ctx, `SELECT scope, paused, COALESCE(reason,'') FROM recommend_control ORDER BY updated_at`)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var sc, reason string
		var paused int
		if err := rows.Scan(&sc, &paused, &reason); err != nil {
			return p, err
		}
		if paused != 0 {
			p.Scopes[sc] = true
			p.Reason = reason
		}
	}
	return p, rows.Err()
}

// Meta reads an installation metadata value ("" when absent).
func (s *State) Meta(ctx context.Context, key string) (string, error) { return s.meta(ctx, key) }

// SetMeta writes an installation metadata value.
func (s *State) SetMeta(ctx context.Context, key, value string) error {
	return s.setMeta(ctx, key, value)
}

// --- helpers -------------------------------------------------------------

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTS(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return ts(t)
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullJSON(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

func orEmpty(b json.RawMessage) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage(`{}`)
	}
	return b
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func fenced(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrLeaseLost
	}
	return nil
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("state: marshal %T: %v", v, err))
	}
	return string(b)
}

func jsonStrings(s string) []string {
	var out []string
	_ = json.Unmarshal([]byte(s), &out)
	return out
}

// NewID returns a random UUID for records created outside the state package.
func NewID() string { return newUUID() }
