package memory

import (
	"context"
	"errors"
	"time"
)

const (
	GlobalRecallLimit = 2
	GlobalRecallGap   = 5
	GlobalRecallDelay = 10 * time.Minute
)

// ReserveRecall records a genuine input once, even if it doesn't need a query.
// Inserting before searching makes misses and interrupted searches consume the
// same budget. The transaction's first operation acquires the SQLite write lock,
// so concurrent processes cannot both spend the same global allowance.
func (s *Store) ReserveRecall(ctx context.Context, sessionID, inputID string, scope Scope, now time.Time) (string, error) {
	if sessionID == "" || inputID == "" {
		return "", errors.New("memory: recall needs a session and input identity")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	row, err := tx.ExecContext(ctx, `INSERT INTO memory_recall_turn(session_id,input_id) VALUES (?,?) ON CONFLICT DO NOTHING`, sessionID, inputID)
	if err != nil {
		return "", err
	}
	n, err := row.RowsAffected()
	if err != nil || n == 0 {
		return "already considered this input", err
	}
	reason := ""
	if scope == ScopeGlobal {
		var attempts int
		var last, lastSeq int64
		err = tx.QueryRowContext(ctx, `SELECT count(*),coalesce(max(global_at),0),coalesce(max(seq),0)
FROM memory_recall_turn WHERE session_id=? AND global_at IS NOT NULL`, sessionID).Scan(&attempts, &last, &lastSeq)
		if err != nil {
			return "", err
		}
		switch {
		case attempts >= GlobalRecallLimit:
			reason = "global session limit reached"
		case attempts > 0:
			var distance int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM memory_recall_turn WHERE session_id=? AND seq>? AND input_id<>?`, sessionID, lastSeq, inputID).Scan(&distance); err != nil {
				return "", err
			}
			if distance < GlobalRecallGap || now.Sub(time.Unix(0, last)) < GlobalRecallDelay {
				reason = "global recall cooldown"
			}
		}
		if reason == "" {
			if _, err := tx.ExecContext(ctx, `UPDATE memory_recall_turn SET global_at=? WHERE session_id=? AND input_id=?`, now.UnixNano(), sessionID, inputID); err != nil {
				return "", err
			}
		}
	}
	return reason, tx.Commit()
}

// MarkRecallDelivered deduplicates by a content-version identity, not by the
// query or snippet. No plaintext query, path, or recalled body is stored here.
func (s *Store) MarkRecallDelivered(ctx context.Context, sessionID, sourceVersion string) (bool, error) {
	r, err := s.db.ExecContext(ctx, `INSERT INTO memory_recall_delivered VALUES (?,?) ON CONFLICT DO NOTHING`, sessionID, sourceVersion)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}
