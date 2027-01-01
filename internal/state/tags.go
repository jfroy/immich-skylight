package state

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Managed tag roles.
const (
	RoleCandidate = "candidate"
	RolePublish   = "publish"
)

// Tag binding states.
const (
	TagOK               = "ok"
	TagMissing          = "missing"
	TagRenamed          = "renamed"
	TagCollision        = "collision"
	TagPermissionDenied = "permission_denied"
	TagPendingAdoption  = "pending_adoption"
)

// TagBinding is a persisted managed-tag identity.
type TagBinding struct {
	Role      string
	TagID     string
	Path      string
	Mode      string
	Adoption  string // created|adopted|pending_adoption
	State     string
	Detail    string
	BoundAt   time.Time
	CheckedAt time.Time
}

// Usable reports whether projection may write this tag.
func (b TagBinding) Usable() bool { return b.TagID != "" && b.State == TagOK }

// TagBindings returns bindings keyed by role.
func (s *State) TagBindings(ctx context.Context) (map[string]TagBinding, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT role, tag_id, path, mode, adoption, state, COALESCE(detail,''), bound_at, checked_at FROM recommend_tag`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]TagBinding{}
	for rows.Next() {
		var b TagBinding
		var bound string
		var checked sql.NullString
		if err := rows.Scan(&b.Role, &b.TagID, &b.Path, &b.Mode, &b.Adoption, &b.State, &b.Detail, &bound, &checked); err != nil {
			return nil, err
		}
		b.BoundAt, b.CheckedAt = parseTS(bound), parseTS(checked.String)
		out[b.Role] = b
	}
	return out, rows.Err()
}

// SetTagBinding inserts or replaces a binding.
func (s *State) SetTagBinding(ctx context.Context, b TagBinding) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO recommend_tag(role, tag_id, path, mode, adoption, state, detail, bound_at, checked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(role) DO UPDATE SET tag_id = excluded.tag_id, path = excluded.path, mode = excluded.mode,
		adoption = excluded.adoption, state = excluded.state, detail = excluded.detail, bound_at = excluded.bound_at, checked_at = excluded.checked_at`,
		b.Role, b.TagID, b.Path, b.Mode, b.Adoption, b.State, nullStr(b.Detail), ts(b.BoundAt), nullTime(b.CheckedAt))
	return err
}

// SetTagState updates a binding's health without rebinding.
func (s *State) SetTagState(ctx context.Context, role, state, detail string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recommend_tag SET state = ?, detail = ?, checked_at = ? WHERE role = ?`, state, nullStr(detail), ts(now), role)
	return err
}

// --- observed membership ---------------------------------------------------

// ReplaceObservedMembership records an authoritative full readback of a
// managed tag. confirmed_added_at is preserved for continuing members.
func (s *State) ReplaceObservedMembership(ctx context.Context, role string, members map[string]bool, now time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS observed_tmp (asset_id TEXT PRIMARY KEY)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM observed_tmp`); err != nil {
			return err
		}
		for id := range members {
			if _, err := tx.ExecContext(ctx, `INSERT INTO observed_tmp(asset_id) VALUES (?)`, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM recommend_membership WHERE role = ? AND asset_id NOT IN (SELECT asset_id FROM observed_tmp)`, role); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO recommend_membership(role, asset_id, observed_at)
			SELECT ?, asset_id, ? FROM observed_tmp WHERE true
			ON CONFLICT(role, asset_id) DO UPDATE SET observed_at = excluded.observed_at`, role, ts(now)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM observed_tmp`)
		return err
	})
}

// SetObserved records a single confirmed membership change.
func (s *State) SetObserved(ctx context.Context, role, assetID string, member bool, now time.Time) error {
	if !member {
		_, err := s.db.ExecContext(ctx, `DELETE FROM recommend_membership WHERE role = ? AND asset_id = ?`, role, assetID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO recommend_membership(role, asset_id, observed_at, confirmed_added_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(role, asset_id) DO UPDATE SET observed_at = excluded.observed_at,
		confirmed_added_at = COALESCE(recommend_membership.confirmed_added_at, excluded.confirmed_added_at)`,
		role, assetID, ts(now), ts(now))
	return err
}

// ObservedMembers returns the last observed membership of role.
func (s *State) ObservedMembers(ctx context.Context, role string) (map[string]bool, error) {
	return s.idSet(ctx, `SELECT asset_id FROM recommend_membership WHERE role = ?`, role)
}

// ObservedAt returns the newest observation time for role.
func (s *State) ObservedAt(ctx context.Context, role string) (time.Time, error) {
	var t sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT MAX(observed_at) FROM recommend_membership WHERE role = ?`, role).Scan(&t)
	return parseTS(t.String), err
}

// --- tag outbox -------------------------------------------------------------

// Tag operation statuses.
const (
	TagOpPending    = "pending"
	TagOpDone       = "done"
	TagOpUnknown    = "unknown"
	TagOpFailed     = "failed"
	TagOpSuperseded = "superseded"
)

// TagOperation is one planned membership change.
type TagOperation struct {
	ID          int64
	Role        string
	AssetID     string
	Action      string // add|remove
	PlanID      string
	PairAssetID string
	Urgent      bool
	Reason      string
	Status      string
	Attempts    int
	LastError   string
	NextAttempt time.Time
	CreatedAt   time.Time
}

func insertTagOp(ctx context.Context, tx *sql.Tx, op TagOperation, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO recommend_tag_operation(role, asset_id, action, plan_id, pair_asset_id, urgent, reason, status,
		next_attempt_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?)`,
		op.Role, op.AssetID, op.Action, nullStr(op.PlanID), nullStr(op.PairAssetID), b2i(op.Urgent), nullStr(op.Reason), ts(now), ts(now), ts(now))
	return err
}

// EnqueueTagOperations appends outbox entries, superseding older pending
// entries for the same role/asset (the newest intent wins).
func (s *State) EnqueueTagOperations(ctx context.Context, ops []TagOperation, now time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, op := range ops {
			if _, err := tx.ExecContext(ctx, `UPDATE recommend_tag_operation SET status = 'superseded', updated_at = ?
				WHERE role = ? AND asset_id = ? AND status IN ('pending','unknown')`, ts(now), op.Role, op.AssetID); err != nil {
				return err
			}
			if err := insertTagOp(ctx, tx, op, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// PendingTagOperations returns pending/unknown operations of role that are
// due, oldest first.
func (s *State) PendingTagOperations(ctx context.Context, role string, now time.Time) ([]TagOperation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, role, asset_id, action, COALESCE(plan_id,''), COALESCE(pair_asset_id,''), urgent, COALESCE(reason,''),
		status, attempts, COALESCE(last_error,''), next_attempt_at, created_at FROM recommend_tag_operation
		WHERE role = ? AND status IN ('pending','unknown') ORDER BY id`, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TagOperation
	for rows.Next() {
		var op TagOperation
		var urgent int
		var next, created string
		if err := rows.Scan(&op.ID, &op.Role, &op.AssetID, &op.Action, &op.PlanID, &op.PairAssetID, &urgent, &op.Reason,
			&op.Status, &op.Attempts, &op.LastError, &next, &created); err != nil {
			return nil, err
		}
		op.Urgent, op.NextAttempt, op.CreatedAt = urgent != 0, parseTS(next), parseTS(created)
		out = append(out, op)
	}
	return out, rows.Err()
}

// TagOpStatus returns the status of an operation by plan/asset/action
// ("" when none).
func (s *State) TagOpStatus(ctx context.Context, role, planID, assetID, action string) (string, error) {
	var st string
	err := s.db.QueryRowContext(ctx, `SELECT status FROM recommend_tag_operation WHERE role = ? AND COALESCE(plan_id,'') = ? AND asset_id = ? AND action = ?
		ORDER BY id DESC LIMIT 1`, role, planID, assetID, action).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return st, err
}

// ResolveTagOperation records an operation's outcome.
func (s *State) ResolveTagOperation(ctx context.Context, id int64, status, lastErr string, next, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recommend_tag_operation SET status = ?, last_error = ?, attempts = attempts + 1,
		next_attempt_at = ?, updated_at = ? WHERE id = ?`, status, nullStr(lastErr), ts(next), ts(now), id)
	return err
}

// TagOpCounts returns pending and unknown counts for role.
func (s *State) TagOpCounts(ctx context.Context, role string) (pending, unknown int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(status = 'pending'),0), COALESCE(SUM(status = 'unknown'),0)
		FROM recommend_tag_operation WHERE role = ?`, role).Scan(&pending, &unknown)
	return
}

// PruneTagOperations deletes finished outbox rows older than cutoff.
func (s *State) PruneTagOperations(ctx context.Context, cutoff time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM recommend_tag_operation WHERE status IN ('done','failed','superseded') AND updated_at < ?`, ts(cutoff))
	return err
}
