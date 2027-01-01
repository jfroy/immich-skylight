package state

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Candidate statuses.
const (
	StatusPendingMetadata  = "pending_metadata"
	StatusPendingAnalysis  = "pending_analysis"
	StatusEligible         = "eligible"
	StatusIneligiblePeople = "ineligible_people"
	StatusRejectedQuality  = "rejected_quality"
	StatusRejectedSafety   = "rejected_safety"
	StatusRejectedContent  = "rejected_content"
	StatusHeldReview       = "held_review"
	StatusUnavailable      = "unavailable"
)

// AllStatuses lists candidate statuses in display order.
var AllStatuses = []string{
	StatusPendingMetadata, StatusPendingAnalysis, StatusEligible, StatusIneligiblePeople,
	StatusRejectedQuality, StatusRejectedSafety, StatusRejectedContent, StatusHeldReview, StatusUnavailable,
}

// Asset is the recommender's record of one Immich asset.
type Asset struct {
	ID                 string
	MetadataRevision   string
	ImageRevision      string
	People             []string
	MatchedPeople      []string
	Visibility         string
	MimeType           string
	CapturedAt         time.Time
	CaptureDay         string
	Width, Height      int
	StackID            string
	ImmichUpdatedAt    time.Time
	Qualified          bool
	Status             string
	ReasonCodes        []string
	Score              *float64
	Quality            *float64
	Engagement         *float64
	RenditionDigest    string
	PerceptualHash     string
	AnalysisKey        string
	DecisionPolicy     string
	LastSeenGeneration int64
	FirstSeenAt        time.Time
	UpdatedAt          time.Time
	DecidedAt          time.Time
}

// AssetMetadata is the discovery-time view of an asset. MetadataStatus is ""
// when the asset is metadata-qualified, otherwise the non-qualifying status
// (pending_metadata, ineligible_people or unavailable).
type AssetMetadata struct {
	ID               string
	MetadataRevision string
	ImageRevision    string
	People           []string
	MatchedPeople    []string
	Visibility       string
	MimeType         string
	CapturedAt       time.Time
	CaptureDay       string
	Width, Height    int
	StackID          string
	ImmichUpdatedAt  time.Time
	MetadataStatus   string
	MetadataReasons  []string
}

// UpsertResult describes what changed.
type UpsertResult struct {
	New            bool
	ImageChanged   bool
	WasQualified   bool
	Qualified      bool
	PreviousStatus string
	Status         string
}

// UpsertAssetMetadata records discovery metadata in generation gen. Pixel
// changes clear the current decision; qualification changes move between
// metadata statuses and pending_analysis without discarding cached stage
// evidence (a later analysis reuses it by key).
func (s *State) UpsertAssetMetadata(ctx context.Context, m AssetMetadata, gen int64, now time.Time) (UpsertResult, error) {
	var r UpsertResult
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var prevImage, prevStatus string
		var prevQualified int
		err := tx.QueryRowContext(ctx, `SELECT image_revision, status, qualified FROM recommend_asset WHERE asset_id = ?`, m.ID).
			Scan(&prevImage, &prevStatus, &prevQualified)
		qualified := m.MetadataStatus == ""
		r.Qualified = qualified
		switch {
		case errors.Is(err, sql.ErrNoRows):
			r.New = true
			status, reasons := m.MetadataStatus, m.MetadataReasons
			if qualified {
				status, reasons = StatusPendingAnalysis, nil
			}
			r.Status = status
			_, err = tx.ExecContext(ctx, `INSERT INTO recommend_asset(asset_id, metadata_revision, image_revision, people, matched_people, visibility,
				mime_type, captured_at, capture_day, width, height, stack_id, immich_updated_at, qualified, status, reason_codes,
				last_seen_generation, first_seen_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				m.ID, m.MetadataRevision, m.ImageRevision, mustJSON(nz(m.People)), mustJSON(nz(m.MatchedPeople)), m.Visibility,
				nullStr(m.MimeType), nullTime(m.CapturedAt), nullStr(m.CaptureDay), m.Width, m.Height, nullStr(m.StackID), nullTime(m.ImmichUpdatedAt),
				b2i(qualified), status, mustJSON(nz(reasons)), gen, ts(now), ts(now))
			return err
		case err != nil:
			return err
		}
		r.PreviousStatus, r.WasQualified = prevStatus, prevQualified != 0
		r.ImageChanged = prevImage != m.ImageRevision
		status := prevStatus
		reasons := any(nil) // keep
		clearDecision := r.ImageChanged
		switch {
		case !qualified:
			status = m.MetadataStatus
			reasons = mustJSON(nz(m.MetadataReasons))
		case !r.WasQualified || r.ImageChanged || isMetadataStatus(prevStatus):
			status = StatusPendingAnalysis
			reasons = "[]"
		}
		r.Status = status
		q := `UPDATE recommend_asset SET metadata_revision = ?, image_revision = ?, people = ?, matched_people = ?, visibility = ?,
			mime_type = ?, captured_at = ?, capture_day = ?, width = ?, height = ?, stack_id = ?, immich_updated_at = ?, qualified = ?,
			status = ?, reason_codes = COALESCE(?, reason_codes), last_seen_generation = MAX(last_seen_generation, ?), updated_at = ?`
		if clearDecision {
			q += `, score = NULL, quality = NULL, engagement = NULL, rendition_digest = NULL, perceptual_hash = NULL, analysis_key = NULL, decision_policy = NULL, decided_at = NULL`
		}
		_, err = tx.ExecContext(ctx, q+` WHERE asset_id = ?`,
			m.MetadataRevision, m.ImageRevision, mustJSON(nz(m.People)), mustJSON(nz(m.MatchedPeople)), m.Visibility,
			nullStr(m.MimeType), nullTime(m.CapturedAt), nullStr(m.CaptureDay), m.Width, m.Height, nullStr(m.StackID), nullTime(m.ImmichUpdatedAt),
			b2i(qualified), status, reasons, gen, ts(now), m.ID)
		return err
	})
	return r, err
}

func isMetadataStatus(s string) bool {
	return s == StatusPendingMetadata || s == StatusIneligiblePeople || s == StatusUnavailable
}

func nz(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// MarkAssetUnavailable records an authoritative disappearance (deleted,
// trashed, hidden, or no longer visible to the key).
func (s *State) MarkAssetUnavailable(ctx context.Context, id, reason string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recommend_asset SET qualified = 0, status = 'unavailable', reason_codes = ?, updated_at = ? WHERE asset_id = ?`,
		mustJSON([]string{reason}), ts(now), id)
	return err
}

// Decision is an analysis outcome for one asset.
type Decision struct {
	Status          string
	ReasonCodes     []string
	Score           *float64
	Quality         *float64
	Engagement      *float64
	RenditionDigest string // set only for eligible decisions
	PerceptualHash  string
	AnalysisKey     string
	Policy          string
}

// SetDecision stores an analysis decision if the asset's pixels and
// qualification have not changed since analysis began (imageRevision fence).
// It returns false when the result is stale.
func (s *State) SetDecision(ctx context.Context, id, imageRevision string, d Decision, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE recommend_asset SET status = ?, reason_codes = ?, score = ?, quality = ?, engagement = ?,
			rendition_digest = ?, perceptual_hash = ?, analysis_key = ?, decision_policy = ?, decided_at = ?, updated_at = ?
		WHERE asset_id = ? AND image_revision = ? AND qualified = 1`,
		d.Status, mustJSON(nz(d.ReasonCodes)), d.Score, d.Quality, d.Engagement, nullStr(d.RenditionDigest), nullStr(d.PerceptualHash),
		nullStr(d.AnalysisKey), nullStr(d.Policy), ts(now), ts(now), id, imageRevision)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetAssetStatus changes only status/reasons (e.g. pending_analysis for a
// requested reanalysis, or held_review for persistent errors).
func (s *State) SetAssetStatus(ctx context.Context, id, status string, reasons []string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recommend_asset SET status = ?, reason_codes = ?, updated_at = ? WHERE asset_id = ?`,
		status, mustJSON(nz(reasons)), ts(now), id)
	return err
}

// InvalidateDecisions returns qualified assets whose decision was made under
// another policy, or that are held without any decision because analysis kept
// failing, to pending_analysis (they reuse cached stage evidence when
// inputs/analyzers are unchanged). Eligible assets keep their approval until
// reanalysis completes only if keepEligible is true (weight-only changes);
// safety/content policy changes must pass false.
func (s *State) InvalidateDecisions(ctx context.Context, policy string, keepEligible bool, now time.Time) (int64, error) {
	q := `UPDATE recommend_asset SET status = 'pending_analysis', updated_at = ?
		WHERE qualified = 1 AND (decision_policy <> ? OR (decision_policy IS NULL AND status = 'held_review'))`
	if keepEligible {
		q += ` AND status <> 'eligible'`
	}
	res, err := s.db.ExecContext(ctx, q, ts(now), policy)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EnqueueUndecided queues analysis for every qualified asset that waits for a
// decision under policy and has no live work item, including eligible assets
// that keep their approval until they are rescored.
func (s *State) EnqueueUndecided(ctx context.Context, policy string, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO recommend_job(asset_id, kind, generation, status, next_attempt_at, created_at, updated_at)
		SELECT asset_id, 'analyze', 1, 'pending', ?, ?, ? FROM recommend_asset
			WHERE qualified = 1 AND (status = 'pending_analysis' OR decision_policy <> ?)
		ON CONFLICT(asset_id, kind) DO UPDATE SET
			generation = recommend_job.generation + 1, status = 'pending', attempts = 0,
			next_attempt_at = excluded.next_attempt_at, error_code = NULL, updated_at = excluded.updated_at
			WHERE recommend_job.status IN ('done', 'failed')`,
		ts(now), ts(now), ts(now), policy)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

const assetSelect = `SELECT asset_id, metadata_revision, image_revision, people, matched_people, visibility, COALESCE(mime_type,''),
	captured_at, COALESCE(capture_day,''), COALESCE(width,0), COALESCE(height,0), COALESCE(stack_id,''), immich_updated_at, qualified,
	status, reason_codes, score, quality, engagement, COALESCE(rendition_digest,''), COALESCE(perceptual_hash,''),
	COALESCE(analysis_key,''), COALESCE(decision_policy,''), last_seen_generation, first_seen_at, updated_at, decided_at
	FROM recommend_asset`

func scanAsset(r rowScanner) (Asset, error) {
	var a Asset
	var people, matched, reasons string
	var captured, updated, decided, immichUpdated sql.NullString
	var first, upd string
	var q int
	var score, quality, engagement sql.NullFloat64
	err := r.Scan(&a.ID, &a.MetadataRevision, &a.ImageRevision, &people, &matched, &a.Visibility, &a.MimeType,
		&captured, &a.CaptureDay, &a.Width, &a.Height, &a.StackID, &immichUpdated, &q,
		&a.Status, &reasons, &score, &quality, &engagement, &a.RenditionDigest, &a.PerceptualHash,
		&a.AnalysisKey, &a.DecisionPolicy, &a.LastSeenGeneration, &first, &upd, &decided)
	if err != nil {
		return a, err
	}
	_ = updated
	a.People, a.MatchedPeople, a.ReasonCodes = jsonStrings(people), jsonStrings(matched), jsonStrings(reasons)
	a.CapturedAt, a.ImmichUpdatedAt = parseTS(captured.String), parseTS(immichUpdated.String)
	a.Qualified = q != 0
	if score.Valid {
		a.Score = &score.Float64
	}
	if quality.Valid {
		a.Quality = &quality.Float64
	}
	if engagement.Valid {
		a.Engagement = &engagement.Float64
	}
	a.FirstSeenAt, a.UpdatedAt, a.DecidedAt = parseTS(first), parseTS(upd), parseTS(decided.String)
	return a, nil
}

// GetAsset returns one asset record.
func (s *State) GetAsset(ctx context.Context, id string) (Asset, error) {
	a, err := scanAsset(s.db.QueryRowContext(ctx, assetSelect+` WHERE asset_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

// AssetFilter narrows ListAssets.
type AssetFilter struct {
	Status    string
	Statuses  []string
	Qualified *bool
	Selected  *bool
	IDs       []string
	AfterID   string
	Limit     int
}

// ListAssets returns assets ordered by ID (keyset pagination via AfterID).
func (s *State) ListAssets(ctx context.Context, f AssetFilter) ([]Asset, error) {
	q := assetSelect + ` WHERE asset_id > ?`
	args := []any{f.AfterID}
	if f.Status != "" {
		q += ` AND status = ?`
		args = append(args, f.Status)
	}
	if len(f.Statuses) > 0 {
		q += ` AND status IN (` + placeholders(len(f.Statuses)) + `)`
		for _, st := range f.Statuses {
			args = append(args, st)
		}
	}
	if len(f.IDs) > 0 {
		q += ` AND asset_id IN (` + placeholders(len(f.IDs)) + `)`
		for _, id := range f.IDs {
			args = append(args, id)
		}
	}
	if f.Qualified != nil {
		q += ` AND qualified = ?`
		args = append(args, b2i(*f.Qualified))
	}
	if f.Selected != nil {
		if *f.Selected {
			q += ` AND asset_id IN (SELECT asset_id FROM recommend_selection)`
		} else {
			q += ` AND asset_id NOT IN (SELECT asset_id FROM recommend_selection)`
		}
	}
	q += ` ORDER BY asset_id LIMIT ?`
	limit := f.Limit
	if limit <= 0 {
		limit = 1 << 30
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Asset
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AssetCounts returns counts by status and the number of qualified assets.
func (s *State) AssetCounts(ctx context.Context) (map[string]int, int, error) {
	out := map[string]int{}
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM recommend_asset GROUP BY status`)
	if err != nil {
		return nil, 0, err
	}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			rows.Close()
			return nil, 0, err
		}
		out[st] = n
	}
	rows.Close()
	var q int
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM recommend_asset WHERE qualified = 1`).Scan(&q)
	return out, q, err
}

// QualifiedIDs returns every metadata-qualified asset ID.
func (s *State) QualifiedIDs(ctx context.Context) (map[string]bool, error) {
	return s.idSet(ctx, `SELECT asset_id FROM recommend_asset WHERE qualified = 1`)
}

// KnownIDs returns every recorded asset ID.
func (s *State) KnownIDs(ctx context.Context) (map[string]bool, error) {
	return s.idSet(ctx, `SELECT asset_id FROM recommend_asset`)
}

// UnseenQualified returns qualified assets not seen in generation gen (only
// meaningful after a complete full scan of that generation).
func (s *State) UnseenQualified(ctx context.Context, gen int64) ([]string, error) {
	set, err := s.idSet(ctx, `SELECT asset_id FROM recommend_asset WHERE qualified = 1 AND last_seen_generation < ?`, gen)
	if err != nil {
		return nil, err
	}
	return keys(set), nil
}

func (s *State) idSet(ctx context.Context, q string, args ...any) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// --- scans ---------------------------------------------------------------

// Scan is a discovery pass.
type Scan struct {
	Generation  int64
	Kind        string
	PolicyHash  string
	OperationID string
	Status      string
	Cursor      string
	LowerBound  time.Time
	UpperBound  time.Time
	Seen        int
	Qualified   int
	StartedAt   time.Time
	FinishedAt  time.Time
	Error       string
}

// StartScan creates a running scan with the next generation.
func (s *State) StartScan(ctx context.Context, sc Scan, now time.Time) (Scan, error) {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(generation), 0) + 1 FROM recommend_scan`).Scan(&sc.Generation); err != nil {
			return err
		}
		sc.Status, sc.StartedAt = "running", now
		if sc.Cursor == "" {
			sc.Cursor = "{}"
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO recommend_scan(generation, kind, policy_hash, operation_id, status, cursor, lower_bound, upper_bound, started_at)
			VALUES (?, ?, ?, ?, 'running', ?, ?, ?, ?)`, sc.Generation, sc.Kind, sc.PolicyHash, nullStr(sc.OperationID), sc.Cursor,
			nullTime(sc.LowerBound), nullTime(sc.UpperBound), ts(now))
		return err
	})
	return sc, err
}

// CheckpointScan saves a committed page's cursor and counters.
func (s *State) CheckpointScan(ctx context.Context, gen int64, cursor string, seen, qualified int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recommend_scan SET cursor = ?, seen = ?, qualified = ? WHERE generation = ? AND status = 'running'`,
		cursor, seen, qualified, gen)
	return err
}

// FinishScan records a scan's outcome.
func (s *State) FinishScan(ctx context.Context, gen int64, status, errMsg string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recommend_scan SET status = ?, error = ?, finished_at = ? WHERE generation = ?`,
		status, nullStr(errMsg), ts(now), gen)
	return err
}

// RunningScans returns scans left running (e.g. by a crash), oldest first.
func (s *State) RunningScans(ctx context.Context) ([]Scan, error) {
	return s.scans(ctx, `WHERE status = 'running' ORDER BY generation`)
}

// LatestScan returns the newest scan of kind with status ("" = any).
func (s *State) LatestScan(ctx context.Context, kind, status string) (Scan, bool, error) {
	q, args := `WHERE kind = ?`, []any{kind}
	if status != "" {
		q += ` AND status = ?`
		args = append(args, status)
	}
	out, err := s.scans(ctx, q+` ORDER BY generation DESC LIMIT 1`, args...)
	if err != nil || len(out) == 0 {
		return Scan{}, false, err
	}
	return out[0], true, nil
}

func (s *State) scans(ctx context.Context, where string, args ...any) ([]Scan, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT generation, kind, policy_hash, COALESCE(operation_id,''), status, cursor,
		lower_bound, upper_bound, seen, qualified, started_at, finished_at, COALESCE(error,'') FROM recommend_scan `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Scan
	for rows.Next() {
		var sc Scan
		var lo, hi, fin sql.NullString
		var started string
		if err := rows.Scan(&sc.Generation, &sc.Kind, &sc.PolicyHash, &sc.OperationID, &sc.Status, &sc.Cursor,
			&lo, &hi, &sc.Seen, &sc.Qualified, &started, &fin, &sc.Error); err != nil {
			return nil, err
		}
		sc.LowerBound, sc.UpperBound, sc.StartedAt, sc.FinishedAt = parseTS(lo.String), parseTS(hi.String), parseTS(started), parseTS(fin.String)
		out = append(out, sc)
	}
	return out, rows.Err()
}

// --- per-asset work queue -------------------------------------------------

// Asset work kinds.
const (
	WorkIngest  = "ingest"
	WorkAnalyze = "analyze"
)

// Work is a leased per-asset work item.
type Work struct {
	AssetID         string
	Kind            string
	Generation      int64 // dirty generation observed at claim
	LeaseGeneration int64
	Attempts        int
}

// EnqueueWork upserts pending work. An item that is currently leased gets a
// newer dirty generation so completion of that lease cannot swallow the new
// event; notBefore is the debounce time (the latest event wins).
func (s *State) EnqueueWork(ctx context.Context, assetID, kind string, notBefore, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO recommend_job(asset_id, kind, generation, status, next_attempt_at, created_at, updated_at)
		VALUES (?, ?, 1, 'pending', ?, ?, ?)
		ON CONFLICT(asset_id, kind) DO UPDATE SET
			generation = recommend_job.generation + 1,
			status = CASE WHEN recommend_job.status = 'leased' THEN 'leased' ELSE 'pending' END,
			attempts = CASE WHEN recommend_job.status IN ('done','failed') THEN 0 ELSE recommend_job.attempts END,
			next_attempt_at = excluded.next_attempt_at,
			error_code = NULL,
			updated_at = excluded.updated_at`,
		assetID, kind, ts(notBefore), ts(now), ts(now))
	return err
}

// PendingWorkCount counts not-yet-done work of kind (for queue bounds).
func (s *State) PendingWorkCount(ctx context.Context, kind string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM recommend_job WHERE kind = ? AND status IN ('pending','leased')`, kind).Scan(&n)
	return n, err
}

// ClaimWork leases up to limit ready items of kind.
func (s *State) ClaimWork(ctx context.Context, kind, owner string, limit int, lease time.Duration, now time.Time) ([]Work, error) {
	var out []Work
	err := s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT asset_id, generation, lease_generation, attempts FROM recommend_job
			WHERE kind = ? AND ((status = 'pending' AND next_attempt_at <= ?) OR (status = 'leased' AND lease_expires_at <= ?))
			ORDER BY next_attempt_at LIMIT ?`, kind, ts(now), ts(now), limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			w := Work{Kind: kind}
			if err := rows.Scan(&w.AssetID, &w.Generation, &w.LeaseGeneration, &w.Attempts); err != nil {
				rows.Close()
				return err
			}
			w.LeaseGeneration++
			w.Attempts++
			out = append(out, w)
		}
		rows.Close()
		for _, w := range out {
			if _, err := tx.ExecContext(ctx, `UPDATE recommend_job SET status = 'leased', lease_owner = ?, lease_generation = ?, leased_at_gen = ?,
				lease_expires_at = ?, attempts = ?, updated_at = ? WHERE asset_id = ? AND kind = ?`,
				owner, w.LeaseGeneration, w.Generation, ts(now.Add(lease)), w.Attempts, ts(now), w.AssetID, kind); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// CompleteWork finishes a leased item. If a newer event arrived during the
// lease (dirty generation advanced) the item returns to pending instead.
func (s *State) CompleteWork(ctx context.Context, w Work, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE recommend_job SET
			status = CASE WHEN generation = leased_at_gen THEN 'done' ELSE 'pending' END,
			attempts = CASE WHEN generation = leased_at_gen THEN attempts ELSE 0 END,
			next_attempt_at = CASE WHEN generation = leased_at_gen THEN next_attempt_at ELSE ? END,
			lease_owner = NULL, lease_expires_at = NULL, error_code = NULL, updated_at = ?
		WHERE asset_id = ? AND kind = ? AND lease_generation = ? AND status = 'leased'`,
		ts(now), ts(now), w.AssetID, w.Kind, w.LeaseGeneration)
	return fenced(res, err)
}

// RetryWork reschedules a leased item (status: pending, or failed for a
// terminal error).
func (s *State) RetryWork(ctx context.Context, w Work, status, code string, next, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE recommend_job SET status = ?, error_code = ?, next_attempt_at = ?,
			lease_owner = NULL, lease_expires_at = NULL, updated_at = ?
		WHERE asset_id = ? AND kind = ? AND lease_generation = ? AND status = 'leased'`,
		status, nullStr(code), ts(next), ts(now), w.AssetID, w.Kind, w.LeaseGeneration)
	return fenced(res, err)
}

// DeferWork returns a leased item to pending without counting the attempt
// (e.g. the model pool was swapping or the batch deadline passed): nothing
// was learned about the asset.
func (s *State) DeferWork(ctx context.Context, w Work, code string, next, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE recommend_job SET status = 'pending', error_code = ?, next_attempt_at = ?,
			attempts = MAX(attempts - 1, 0), lease_owner = NULL, lease_expires_at = NULL, updated_at = ?
		WHERE asset_id = ? AND kind = ? AND lease_generation = ? AND status = 'leased'`,
		nullStr(code), ts(next), ts(now), w.AssetID, w.Kind, w.LeaseGeneration)
	return fenced(res, err)
}

// ReadyWorkStats counts items ClaimWork would return now and the earliest
// time any of them became ready (sub-second ordering is approximate).
func (s *State) ReadyWorkStats(ctx context.Context, kind string, now time.Time) (int, time.Time, error) {
	var n int
	var oldest sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(CASE WHEN status = 'leased' THEN lease_expires_at ELSE next_attempt_at END)
		FROM recommend_job WHERE kind = ? AND ((status = 'pending' AND next_attempt_at <= ?) OR (status = 'leased' AND lease_expires_at <= ?))`,
		kind, ts(now), ts(now)).Scan(&n, &oldest)
	return n, parseTS(oldest.String), err
}

// QueueStats summarizes the per-asset work queue.
type QueueStats struct {
	PendingIngest, PendingAnalysis, Leased int
	OldestPending                          time.Time
}

// WorkQueueStats returns queue depth and age.
func (s *State) WorkQueueStats(ctx context.Context) (QueueStats, error) {
	var q QueueStats
	var oldest sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(kind = 'ingest' AND status = 'pending'), 0),
		COALESCE(SUM(kind = 'analyze' AND status = 'pending'), 0),
		COALESCE(SUM(status = 'leased'), 0),
		MIN(CASE WHEN status = 'pending' THEN created_at END)
		FROM recommend_job`).Scan(&q.PendingIngest, &q.PendingAnalysis, &q.Leased, &oldest)
	q.OldestPending = parseTS(oldest.String)
	return q, err
}

// PruneWork removes finished work older than cutoff.
func (s *State) PruneWork(ctx context.Context, cutoff time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM recommend_job WHERE status IN ('done','failed') AND updated_at < ?`, ts(cutoff))
	return err
}

// --- analyses and stage evidence -------------------------------------------

// StageEvidence is one stage's cached observation.
type StageEvidence struct {
	Key         string
	AssetID     string
	InputDigest string
	Stage       string
	Role        string
	AnalyzerID  string
	Revision    string
	Result      string
	ReasonCodes []string
	Evidence    string // JSON
	CreatedAt   time.Time
}

// PutStageEvidence stores (or replaces) a stage observation.
func (s *State) PutStageEvidence(ctx context.Context, e StageEvidence) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO recommend_stage_evidence(key, asset_id, input_digest, stage, role, analyzer_id, revision, result,
		reason_codes, evidence, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET result = excluded.result, reason_codes = excluded.reason_codes, evidence = excluded.evidence,
			created_at = excluded.created_at, role = excluded.role`,
		e.Key, e.AssetID, e.InputDigest, e.Stage, e.Role, e.AnalyzerID, e.Revision, e.Result, mustJSON(nz(e.ReasonCodes)), e.Evidence, ts(e.CreatedAt))
	return err
}

const evidenceSelect = `SELECT key, asset_id, input_digest, stage, role, analyzer_id, revision, result, reason_codes, evidence, created_at FROM recommend_stage_evidence`

func scanEvidence(r rowScanner) (StageEvidence, error) {
	var e StageEvidence
	var reasons, created string
	err := r.Scan(&e.Key, &e.AssetID, &e.InputDigest, &e.Stage, &e.Role, &e.AnalyzerID, &e.Revision, &e.Result, &reasons, &e.Evidence, &created)
	e.ReasonCodes, e.CreatedAt = jsonStrings(reasons), parseTS(created)
	return e, err
}

// GetStageEvidence returns a cached stage observation by key.
func (s *State) GetStageEvidence(ctx context.Context, key string) (StageEvidence, bool, error) {
	e, err := scanEvidence(s.db.QueryRowContext(ctx, evidenceSelect+` WHERE key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return e, false, nil
	}
	return e, err == nil, err
}

// AssetEvidence returns stage evidence for an asset's input digest ("" = all).
func (s *State) AssetEvidence(ctx context.Context, assetID, digest string) ([]StageEvidence, error) {
	q, args := evidenceSelect+` WHERE asset_id = ?`, []any{assetID}
	if digest != "" {
		q += ` AND input_digest = ?`
		args = append(args, digest)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StageEvidence
	for rows.Next() {
		e, err := scanEvidence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Analysis is an aggregate (fused) decision record.
type Analysis struct {
	Key         string
	AssetID     string
	InputDigest string
	PolicyHash  string
	Decision    string
	ReasonCodes []string
	Observation string
	StageKeys   []string
	CreatedAt   time.Time
}

// PutAnalysis stores an aggregate decision.
func (s *State) PutAnalysis(ctx context.Context, a Analysis) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO recommend_analysis(key, asset_id, input_digest, policy_hash, decision, reason_codes, observation, stage_keys, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(key) DO UPDATE SET decision = excluded.decision, reason_codes = excluded.reason_codes,
		observation = excluded.observation, stage_keys = excluded.stage_keys, created_at = excluded.created_at`,
		a.Key, a.AssetID, a.InputDigest, a.PolicyHash, a.Decision, mustJSON(nz(a.ReasonCodes)), a.Observation, mustJSON(nz(a.StageKeys)), ts(a.CreatedAt))
	return err
}

// GetAnalysis returns an aggregate decision by key.
func (s *State) GetAnalysis(ctx context.Context, key string) (Analysis, bool, error) {
	var a Analysis
	var reasons, stages, created string
	err := s.db.QueryRowContext(ctx, `SELECT key, asset_id, input_digest, policy_hash, decision, reason_codes, observation, stage_keys, created_at
		FROM recommend_analysis WHERE key = ?`, key).Scan(&a.Key, &a.AssetID, &a.InputDigest, &a.PolicyHash, &a.Decision, &reasons, &a.Observation, &stages, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	a.ReasonCodes, a.StageKeys, a.CreatedAt = jsonStrings(reasons), jsonStrings(stages), parseTS(created)
	return a, err == nil, err
}

// PutPolicy records a policy body by hash (idempotent).
func (s *State) PutPolicy(ctx context.Context, hash, body string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO recommend_policy(hash, body, created_at) VALUES (?, ?, ?)`, hash, body, ts(now))
	return err
}
