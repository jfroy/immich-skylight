package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SyncOp is a sync-owned remote write intent.
type SyncOp struct {
	ID        int64
	AssetID   string
	FrameID   string
	Action    string
	Status    string
	Digest    string
	Detail    string
	StartedAt time.Time
}

// BeginSyncUpload journals an upload intent per frame before the remote
// call; the returned IDs map frame -> journal ID.
func (s *State) BeginSyncUpload(ctx context.Context, assetID string, frames []string, digest string, now time.Time) (map[string]int64, error) {
	out := map[string]int64{}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		for _, f := range frames {
			res, err := tx.ExecContext(ctx, `INSERT INTO sync_operation(asset_id, frame_id, action, status, digest, started_at, updated_at)
				VALUES (?, ?, 'upload', 'in_flight', ?, ?, ?)`, assetID, f, nullStr(digest), ts(now), ts(now))
			if err != nil {
				return err
			}
			id, _ := res.LastInsertId()
			out[f] = id
		}
		return nil
	})
	return out, err
}

// EndSyncOp resolves a journal entry: known outcomes delete it, ambiguous
// ones become unknown and hold the asset on that frame.
func (s *State) EndSyncOp(ctx context.Context, id int64, unknown bool, detail string, now time.Time) error {
	if !unknown {
		_, err := s.db.ExecContext(ctx, `DELETE FROM sync_operation WHERE id = ?`, id)
		return err
	}
	if len(detail) > 300 {
		detail = detail[:300]
	}
	_, err := s.db.ExecContext(ctx, `UPDATE sync_operation SET status = 'unknown', detail = ?, updated_at = ? WHERE id = ?`, nullStr(detail), ts(now), id)
	return err
}

func (s *State) markInFlightUnknown(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sync_operation SET status = 'unknown', detail = COALESCE(detail, 'process stopped during remote write'), updated_at = ?
		WHERE status = 'in_flight'`, ts(time.Now()))
	return err
}

// UnknownSyncOps returns unresolved unknown-outcome entries.
func (s *State) UnknownSyncOps(ctx context.Context) ([]SyncOp, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, asset_id, frame_id, action, status, COALESCE(digest,''), COALESCE(detail,''), started_at
		FROM sync_operation WHERE status = 'unknown' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncOp
	for rows.Next() {
		var o SyncOp
		var at string
		if err := rows.Scan(&o.ID, &o.AssetID, &o.FrameID, &o.Action, &o.Status, &o.Digest, &o.Detail, &at); err != nil {
			return nil, err
		}
		o.StartedAt = parseTS(at)
		out = append(out, o)
	}
	return out, rows.Err()
}

// ResolveSyncOp applies an operator's verified resolution. verified_present
// records the message IDs as sync-owned; verified_absent simply clears the
// hold. Both are audited by the caller.
func (s *State) ResolveSyncOp(ctx context.Context, id int64, present bool, messageIDs []int, now time.Time) error {
	var op SyncOp
	var at string
	err := s.db.QueryRowContext(ctx, `SELECT id, asset_id, frame_id, action, status, started_at FROM sync_operation WHERE id = ?`, id).
		Scan(&op.ID, &op.AssetID, &op.FrameID, &op.Action, &op.Status, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if op.Status != "unknown" {
		return fmt.Errorf("sync operation %d is %s, not unknown", id, op.Status)
	}
	if present {
		if len(messageIDs) == 0 {
			return errors.New("verified_present requires the observed message_ids")
		}
		rec, ok, err := s.Get(ctx, op.AssetID)
		if err != nil {
			return err
		}
		if !ok {
			rec = Sent{Messages: map[string][]int{}, SentAt: now}
		}
		rec.Messages[op.FrameID] = append(rec.Messages[op.FrameID], messageIDs...)
		if err := s.MarkSent(ctx, op.AssetID, rec); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, `UPDATE sync_operation SET status = 'resolved', detail = ?, updated_at = ? WHERE id = ?`,
		map[bool]string{true: "verified_present", false: "verified_absent"}[present], ts(now), id)
	return err
}

// UnknownSyncHolds returns asset -> frames held by unknown outcomes.
func (s *State) UnknownSyncHolds(ctx context.Context) (map[string]map[string]bool, error) {
	ops, err := s.UnknownSyncOps(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]bool{}
	for _, o := range ops {
		if out[o.AssetID] == nil {
			out[o.AssetID] = map[string]bool{}
		}
		out[o.AssetID][o.FrameID] = true
	}
	return out, nil
}
