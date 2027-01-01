package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"time"
)

// Plan statuses.
const (
	PlanPreview    = "preview"
	PlanApproved   = "approved"
	PlanProjecting = "projecting"
	PlanComplete   = "complete"
	PlanSuperseded = "superseded"
	PlanFailed     = "failed"
)

// Plan/selection errors.
var (
	ErrStale         = errors.New("precondition failed: the preview is stale")
	ErrPlanNotActive = errors.New("plan is not a current preview")
)

// PlanItem is one member of a plan's desired global set.
type PlanItem struct {
	AssetID string   `json:"asset_id"`
	Digest  string   `json:"digest"`
	Score   *float64 `json:"score,omitempty"`
}

// PlanChange is one tag-membership change in a plan.
type PlanChange struct {
	AssetID string   `json:"asset_id"`
	Reason  string   `json:"reason"`
	Urgent  bool     `json:"urgent"`
	Score   *float64 `json:"score,omitempty"`
	Pair    string   `json:"pair,omitempty"`
	Digest  string   `json:"digest,omitempty"`
}

// SyncImpact estimates the delivery work a plan implies.
type SyncImpact struct {
	Frames          int `json:"frames"`
	UploadsExpected int `json:"uploads_expected"`
	DeletesExpected int `json:"deletes_expected"`
}

// Plan is an immutable global selection preview/commitment.
type Plan struct {
	ID            string
	Kind          string
	Status        string
	Epoch         int64
	ConsumesEpoch bool
	PolicyHash    string
	BaseRevision  int64
	Target        int
	Desired       []PlanItem
	Adds          []PlanChange
	Removes       []PlanChange
	Warnings      []string
	Shortfall     int
	SyncImpact    SyncImpact
	OperationID   string
	CreatedAt     time.Time
	ApprovedAt    time.Time
	ApprovedBy    string
	CompletedAt   time.Time
}

// CreatePlan stores a new preview.
func (s *State) CreatePlan(ctx context.Context, p Plan) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO recommend_plan(id, kind, status, epoch, consumes_epoch, policy_hash, base_revision, target,
		desired, adds, removes, warnings, shortfall, sync_impact, operation_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Kind, p.Status, p.Epoch, b2i(p.ConsumesEpoch), p.PolicyHash, p.BaseRevision, p.Target,
		mustJSON(nzItems(p.Desired)), mustJSON(nzChanges(p.Adds)), mustJSON(nzChanges(p.Removes)), mustJSON(nz(p.Warnings)), p.Shortfall,
		mustJSON(p.SyncImpact), nullStr(p.OperationID), ts(p.CreatedAt))
	return err
}

func nzItems(s []PlanItem) []PlanItem {
	if s == nil {
		return []PlanItem{}
	}
	return s
}

func nzChanges(s []PlanChange) []PlanChange {
	if s == nil {
		return []PlanChange{}
	}
	return s
}

const planSelect = `SELECT id, kind, status, epoch, consumes_epoch, policy_hash, base_revision, target, desired, adds, removes, warnings,
	shortfall, sync_impact, COALESCE(operation_id,''), created_at, approved_at, COALESCE(approved_by,''), completed_at FROM recommend_plan`

func scanPlan(r rowScanner) (Plan, error) {
	var p Plan
	var consumes int
	var desired, adds, removes, warnings, impact, created string
	var approved, completed sql.NullString
	err := r.Scan(&p.ID, &p.Kind, &p.Status, &p.Epoch, &consumes, &p.PolicyHash, &p.BaseRevision, &p.Target, &desired, &adds, &removes,
		&warnings, &p.Shortfall, &impact, &p.OperationID, &created, &approved, &p.ApprovedBy, &completed)
	if err != nil {
		return p, err
	}
	p.ConsumesEpoch = consumes != 0
	_ = json.Unmarshal([]byte(desired), &p.Desired)
	_ = json.Unmarshal([]byte(adds), &p.Adds)
	_ = json.Unmarshal([]byte(removes), &p.Removes)
	_ = json.Unmarshal([]byte(impact), &p.SyncImpact)
	p.Warnings = jsonStrings(warnings)
	p.CreatedAt, p.ApprovedAt, p.CompletedAt = parseTS(created), parseTS(approved.String), parseTS(completed.String)
	return p, nil
}

// GetPlan returns one plan.
func (s *State) GetPlan(ctx context.Context, id string) (Plan, error) {
	p, err := scanPlan(s.db.QueryRowContext(ctx, planSelect+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// ListPlans returns plans newest first (keyset on created_at, id).
func (s *State) ListPlans(ctx context.Context, beforeCreated time.Time, beforeID string, limit int) ([]Plan, error) {
	q, args := planSelect, []any{}
	if !beforeCreated.IsZero() {
		q += ` WHERE (created_at < ? OR (created_at = ? AND id < ?))`
		args = append(args, ts(beforeCreated), ts(beforeCreated), beforeID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at DESC, id DESC LIMIT ?`, append(args, max(limit, 1))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Plan
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetPlanStatus changes a plan's status.
func (s *State) SetPlanStatus(ctx context.Context, id, status string, now time.Time) error {
	q := `UPDATE recommend_plan SET status = ? WHERE id = ?`
	args := []any{status, id}
	if status == PlanComplete || status == PlanFailed {
		q = `UPDATE recommend_plan SET status = ?, completed_at = ? WHERE id = ?`
		args = []any{status, ts(now), id}
	}
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

// --- schedule ----------------------------------------------------------------

// Schedule is the global rotation schedule and selection revision.
type Schedule struct {
	Anchor               time.Time
	NextRotationAt       time.Time
	LastEpoch            int64
	SelectionRevision    int64
	ProjectionGeneration int64
	ActivePlanID         string
	UpdatedAt            time.Time
}

// GetSchedule returns the schedule, initializing it at now+interval.
func (s *State) GetSchedule(ctx context.Context, interval time.Duration, now time.Time) (Schedule, error) {
	var sc Schedule
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO recommend_schedule(id, anchor, next_rotation_at, updated_at) VALUES (1, ?, ?, ?)`,
			ts(now), ts(now.Add(interval)), ts(now)); err != nil {
			return err
		}
		var anchor, next, updated string
		var active sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT anchor, next_rotation_at, last_epoch, selection_revision, projection_generation, active_plan_id, updated_at
			FROM recommend_schedule WHERE id = 1`).Scan(&anchor, &next, &sc.LastEpoch, &sc.SelectionRevision, &sc.ProjectionGeneration, &active, &updated); err != nil {
			return err
		}
		sc.Anchor, sc.NextRotationAt, sc.UpdatedAt, sc.ActivePlanID = parseTS(anchor), parseTS(next), parseTS(updated), active.String
		return nil
	})
	return sc, err
}

// BumpSelectionRevision invalidates outstanding previews (e.g. after a tag
// rebinding or policy change).
func (s *State) BumpSelectionRevision(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recommend_schedule SET selection_revision = selection_revision + 1, updated_at = ? WHERE id = 1`, ts(now))
	return err
}

// --- apply / selection --------------------------------------------------------

// ApplyPlan commits a preview: it becomes the global selection, its publish
// changes enter the tag outbox, and the selection revision advances so
// other previews become stale. expectedRevision is the preview's base
// revision (the If-Match precondition). revalidate is called inside the
// transaction for every added asset and must return false when the asset is
// no longer eligible with the planned digest. nextRotation is recorded when
// the plan consumes an epoch.
func (s *State) ApplyPlan(ctx context.Context, planID string, expectedRevision int64, approver string, nextRotation time.Time, now time.Time) (Plan, error) {
	var p Plan
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		p, err = scanPlan(tx.QueryRowContext(ctx, planSelect+` WHERE id = ?`, planID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if p.Status != PlanPreview {
			return ErrPlanNotActive
		}
		var rev int64
		var active sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT selection_revision, active_plan_id FROM recommend_schedule WHERE id = 1`).Scan(&rev, &active); err != nil {
			return err
		}
		if rev != expectedRevision || p.BaseRevision != expectedRevision {
			return ErrStale
		}
		if active.Valid && active.String != "" {
			return ErrBusy
		}
		// Revalidate winners against current decisions: stale → 412.
		for _, a := range p.Adds {
			var status, digest string
			err := tx.QueryRowContext(ctx, `SELECT status, COALESCE(rendition_digest,'') FROM recommend_asset WHERE asset_id = ?`, a.AssetID).Scan(&status, &digest)
			if err != nil || status != StatusEligible || digest != a.Digest {
				return ErrStale
			}
			var revoked int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM recommend_revocation WHERE asset_id = ?`, a.AssetID).Scan(&revoked); err != nil {
				return err
			}
			if revoked > 0 {
				return ErrStale
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM recommend_selection`); err != nil {
			return err
		}
		for _, d := range p.Desired {
			if _, err := tx.ExecContext(ctx, `INSERT INTO recommend_selection(asset_id, plan_id, digest, score, selected_at) VALUES (?, ?, ?, ?, ?)`,
				d.AssetID, p.ID, d.Digest, d.Score, ts(now)); err != nil {
				return err
			}
		}
		for _, a := range p.Adds {
			if _, err := tx.ExecContext(ctx, `UPDATE recommend_tag_operation SET status = 'superseded', updated_at = ? WHERE role = 'publish' AND asset_id = ? AND status IN ('pending','unknown')`, ts(now), a.AssetID); err != nil {
				return err
			}
			if err := insertTagOp(ctx, tx, TagOperation{Role: RolePublish, AssetID: a.AssetID, Action: "add", PlanID: p.ID, Reason: a.Reason, PairAssetID: a.Pair}, now); err != nil {
				return err
			}
		}
		for _, r := range p.Removes {
			if _, err := tx.ExecContext(ctx, `UPDATE recommend_tag_operation SET status = 'superseded', updated_at = ? WHERE role = 'publish' AND asset_id = ? AND status IN ('pending','unknown')`, ts(now), r.AssetID); err != nil {
				return err
			}
			if err := insertTagOp(ctx, tx, TagOperation{Role: RolePublish, AssetID: r.AssetID, Action: "remove", PlanID: p.ID, Reason: r.Reason, PairAssetID: r.Pair, Urgent: r.Urgent}, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE recommend_plan SET status = 'projecting', approved_at = ?, approved_by = ? WHERE id = ?`, ts(now), approver, p.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE recommend_plan SET status = 'superseded' WHERE status = 'preview' AND id <> ?`, p.ID); err != nil {
			return err
		}
		q := `UPDATE recommend_schedule SET selection_revision = selection_revision + 1, active_plan_id = ?, updated_at = ?`
		args := []any{p.ID, ts(now)}
		if p.ConsumesEpoch {
			q += `, last_epoch = ?, next_rotation_at = ?`
			args = append(args, p.Epoch, ts(nextRotation))
		}
		_, err = tx.ExecContext(ctx, q+` WHERE id = 1`, args...)
		p.Status, p.ApprovedAt, p.ApprovedBy = PlanProjecting, now, approver
		return err
	})
	return p, err
}

// SelectionItem is one member of the committed global selection.
type SelectionItem struct {
	AssetID    string
	PlanID     string
	Digest     string
	Score      *float64
	SelectedAt time.Time
}

// Selection returns the committed global selection.
func (s *State) Selection(ctx context.Context) (map[string]SelectionItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT asset_id, plan_id, digest, score, selected_at FROM recommend_selection`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SelectionItem{}
	for rows.Next() {
		var it SelectionItem
		var score sql.NullFloat64
		var at string
		if err := rows.Scan(&it.AssetID, &it.PlanID, &it.Digest, &score, &at); err != nil {
			return nil, err
		}
		if score.Valid {
			it.Score = &score.Float64
		}
		it.SelectedAt = parseTS(at)
		out[it.AssetID] = it
	}
	return out, rows.Err()
}

// Revoke urgently removes an asset from the selection: it joins the durable
// deny set sync applies immediately, and an urgent publish removal enters the
// outbox without waiting for a replacement.
func (s *State) Revoke(ctx context.Context, assetID, reason string, now time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO recommend_revocation(asset_id, reason, created_at) VALUES (?, ?, ?)
			ON CONFLICT(asset_id) DO UPDATE SET reason = excluded.reason`, assetID, reason, ts(now)); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM recommend_selection WHERE asset_id = ?`, assetID)
		if err != nil {
			return err
		}
		var observed int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM recommend_membership WHERE role = 'publish' AND asset_id = ?`, assetID).Scan(&observed); err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 && observed == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE recommend_tag_operation SET status = 'superseded', updated_at = ? WHERE role = 'publish' AND asset_id = ? AND status IN ('pending','unknown')`, ts(now), assetID); err != nil {
			return err
		}
		if err := insertTagOp(ctx, tx, TagOperation{Role: RolePublish, AssetID: assetID, Action: "remove", Urgent: true, Reason: reason}, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE recommend_schedule SET selection_revision = selection_revision + 1, updated_at = ? WHERE id = 1`, ts(now))
		return err
	})
}

// Revocations returns the active deny set (asset -> reason).
func (s *State) Revocations(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT asset_id, reason FROM recommend_revocation`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, r string
		if err := rows.Scan(&id, &r); err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, rows.Err()
}

// ClearRevocation lifts a deny entry after the asset is re-approved.
func (s *State) ClearRevocation(ctx context.Context, assetID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM recommend_revocation WHERE asset_id = ?`, assetID)
	return err
}

// --- snapshots -------------------------------------------------------------------

// Snapshot is a completed, observed publish projection consumed by sync.
type Snapshot struct {
	Generation  int64
	PlanID      string
	CompletedAt time.Time
	Members     map[string]string // asset -> approved digest
	Pairs       map[string]string // outgoing -> incoming (routine rotation)
}

// CompleteProjection records a new snapshot generation, marks the plan (if
// any) complete and clears the active plan. Only the last keep snapshots are
// retained.
func (s *State) CompleteProjection(ctx context.Context, planID string, members, pairs map[string]string, keep int, now time.Time) (int64, error) {
	var gen int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(generation), 0) + 1 FROM recommend_snapshot`).Scan(&gen); err != nil {
			return err
		}
		// Projection is global, but replacement delivery is per frame and may
		// lag several generations. Carry the previous obligations forward;
		// sync checks each frame's sent inventory before removing an outgoing
		// photo. Re-selection supersedes that photo's old obligation.
		carried := map[string]string{}
		rows, err := tx.QueryContext(ctx, `SELECT outgoing, incoming FROM recommend_snapshot_pair WHERE generation = ?`, gen-1)
		if err != nil {
			return err
		}
		for rows.Next() {
			var out, in string
			if err := rows.Scan(&out, &in); err != nil {
				rows.Close()
				return err
			}
			carried[out] = in
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		maps.Copy(carried, pairs)
		// Follow successive routine rotations (A -> B -> C) so a frame that
		// missed B must receive C before losing A. A replacement explicitly
		// revoked/shrunk without another pair is handled by sync as before.
		merged := map[string]string{}
		for out, in := range carried {
			if _, selected := members[out]; selected {
				continue
			}
			seen := map[string]bool{out: true}
			for !seen[in] {
				seen[in] = true
				if _, selected := members[in]; selected || carried[in] == "" {
					break
				}
				in = carried[in]
			}
			merged[out] = in
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO recommend_snapshot(generation, plan_id, completed_at) VALUES (?, ?, ?)`, gen, nullStr(planID), ts(now)); err != nil {
			return err
		}
		for id, d := range members {
			if _, err := tx.ExecContext(ctx, `INSERT INTO recommend_snapshot_member(generation, asset_id, digest) VALUES (?, ?, ?)`, gen, id, d); err != nil {
				return err
			}
		}
		for out, in := range merged {
			if _, err := tx.ExecContext(ctx, `INSERT INTO recommend_snapshot_pair(generation, outgoing, incoming) VALUES (?, ?, ?)`, gen, out, in); err != nil {
				return err
			}
		}
		if planID != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE recommend_plan SET status = 'complete', completed_at = ? WHERE id = ?`, ts(now), planID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE recommend_schedule SET projection_generation = ?, active_plan_id = NULL, updated_at = ? WHERE id = 1`, gen, ts(now)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM recommend_snapshot WHERE generation <= ?`, gen-int64(max(keep, 1)))
		return err
	})
	return gen, err
}

// LatestSnapshot returns the newest completed projection.
func (s *State) LatestSnapshot(ctx context.Context) (Snapshot, bool, error) {
	var sn Snapshot
	var plan sql.NullString
	var at string
	err := s.db.QueryRowContext(ctx, `SELECT generation, plan_id, completed_at FROM recommend_snapshot ORDER BY generation DESC LIMIT 1`).Scan(&sn.Generation, &plan, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return sn, false, nil
	}
	if err != nil {
		return sn, false, err
	}
	sn.PlanID, sn.CompletedAt = plan.String, parseTS(at)
	sn.Members, sn.Pairs = map[string]string{}, map[string]string{}
	rows, err := s.db.QueryContext(ctx, `SELECT asset_id, digest FROM recommend_snapshot_member WHERE generation = ?`, sn.Generation)
	if err != nil {
		return sn, false, err
	}
	for rows.Next() {
		var id, d string
		if err := rows.Scan(&id, &d); err != nil {
			rows.Close()
			return sn, false, err
		}
		sn.Members[id] = d
	}
	rows.Close()
	rows, err = s.db.QueryContext(ctx, `SELECT outgoing, incoming FROM recommend_snapshot_pair WHERE generation = ?`, sn.Generation)
	if err != nil {
		return sn, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var o, i string
		if err := rows.Scan(&o, &i); err != nil {
			return sn, false, err
		}
		sn.Pairs[o] = i
	}
	return sn, true, rows.Err()
}

// --- history -----------------------------------------------------------------------

// HistoryEvent is a confirmed publish-tag change.
type HistoryEvent struct {
	AssetID string
	Event   string // added|removed
	PlanID  string
	Reason  string
	At      time.Time
}

// AppendHistory records a confirmed publish-tag change.
func (s *State) AppendHistory(ctx context.Context, e HistoryEvent) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO recommend_history(asset_id, event, plan_id, reason, at) VALUES (?, ?, ?, ?, ?)`,
		e.AssetID, e.Event, nullStr(e.PlanID), nullStr(e.Reason), ts(e.At))
	return err
}

// AssetHistory returns an asset's events, oldest first.
func (s *State) AssetHistory(ctx context.Context, assetID string) ([]HistoryEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT asset_id, event, COALESCE(plan_id,''), COALESCE(reason,''), at FROM recommend_history WHERE asset_id = ? ORDER BY id`, assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HistoryEvent
	for rows.Next() {
		var e HistoryEvent
		var at string
		if err := rows.Scan(&e.AssetID, &e.Event, &e.PlanID, &e.Reason, &at); err != nil {
			return nil, err
		}
		e.At = parseTS(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// HistorySummary is per-asset residence/cooldown information.
type HistorySummary struct {
	LastAdded   time.Time
	LastRemoved time.Time
	Times       int // number of confirmed additions
}

// HistorySummaries returns per-asset summaries of confirmed events.
func (s *State) HistorySummaries(ctx context.Context) (map[string]HistorySummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT asset_id,
		MAX(CASE WHEN event = 'added' THEN at END), MAX(CASE WHEN event = 'removed' THEN at END), SUM(event = 'added')
		FROM recommend_history GROUP BY asset_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]HistorySummary{}
	for rows.Next() {
		var id string
		var added, removed sql.NullString
		var h HistorySummary
		if err := rows.Scan(&id, &added, &removed, &h.Times); err != nil {
			return nil, err
		}
		h.LastAdded, h.LastRemoved = parseTS(added.String), parseTS(removed.String)
		out[id] = h
	}
	return out, rows.Err()
}

// EverPublished returns every asset ever confirmed on the publish tag.
func (s *State) EverPublished(ctx context.Context) (map[string]bool, error) {
	return s.idSet(ctx, `SELECT DISTINCT asset_id FROM recommend_history WHERE event = 'added'`)
}

// RestoreSelection puts a routine outgoing asset back into the selection
// when its paired replacement could not be added (the safe photo stays).
func (s *State) RestoreSelection(ctx context.Context, assetID, planID, digest string, score *float64, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO recommend_selection(asset_id, plan_id, digest, score, selected_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(asset_id) DO NOTHING`, assetID, planID, digest, score, ts(now))
	return err
}

// LeaseAsset takes the per-asset work item for an explicit job so
// background workers do not analyze the same asset concurrently. It fails
// (false) when another worker holds an unexpired lease.
func (s *State) LeaseAsset(ctx context.Context, assetID, kind, owner string, lease time.Duration, now time.Time) (Work, bool, error) {
	var w Work
	ok := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var status string
		var expires sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT status, lease_expires_at FROM recommend_job WHERE asset_id = ? AND kind = ?`, assetID, kind).Scan(&status, &expires)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx, `INSERT INTO recommend_job(asset_id, kind, generation, status, next_attempt_at, created_at, updated_at)
				VALUES (?, ?, 1, 'pending', ?, ?, ?)`, assetID, kind, ts(now), ts(now), ts(now)); err != nil {
				return err
			}
		case err != nil:
			return err
		case status == "leased" && parseTS(expires.String).After(now):
			return nil
		}
		if err := tx.QueryRowContext(ctx, `SELECT generation, lease_generation, attempts FROM recommend_job WHERE asset_id = ? AND kind = ?`, assetID, kind).
			Scan(&w.Generation, &w.LeaseGeneration, &w.Attempts); err != nil {
			return err
		}
		w.AssetID, w.Kind = assetID, kind
		w.LeaseGeneration++
		w.Attempts++
		_, err = tx.ExecContext(ctx, `UPDATE recommend_job SET status = 'leased', lease_owner = ?, lease_generation = ?, leased_at_gen = generation,
			lease_expires_at = ?, attempts = ?, updated_at = ? WHERE asset_id = ? AND kind = ?`,
			owner, w.LeaseGeneration, ts(now.Add(lease)), w.Attempts, ts(now), assetID, kind)
		ok = err == nil
		return err
	})
	return w, ok, err
}
