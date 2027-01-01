package state

import (
	"context"
	"database/sql"
	"errors"
)

// RecentAudit returns the newest audit entries.
func (s *State) RecentAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at, principal, method, route, status, COALESCE(operation_id,''), COALESCE(detail,'')
		FROM api_audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at string
		if err := rows.Scan(&at, &e.Principal, &e.Method, &e.Route, &e.Status, &e.OperationID, &e.Detail); err != nil {
			return nil, err
		}
		e.At = parseTS(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// FindOperation returns the operation admitted for an idempotency key.
func (s *State) FindOperation(ctx context.Context, principal, route, key string) (Operation, error) {
	op, err := scanOperation(s.db.QueryRowContext(ctx, opSelect+` WHERE principal = ? AND route = ? AND idempotency_key = ?`, principal, route, key))
	if errors.Is(err, sql.ErrNoRows) {
		return op, ErrNotFound
	}
	return op, err
}
