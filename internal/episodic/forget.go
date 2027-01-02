package episodic

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

const (
	forgetBatch = 200
	forgetPause = 100 * time.Millisecond
	forgetEvery = time.Hour
)

// forgetting lets one pass run at a time.
var forgetting = make(chan struct{}, 1)

// ForgetClosedVectors removes the vectors of entries recall does not return: text
// of a person's chat and text without a known source. Older versions stored them,
// and a source can go away later. It runs until ctx ends, also without an
// embedder. The entries themselves stay. The log gets a number only, not which
// entries they were nor what the database answered.
func ForgetClosedVectors(ctx context.Context, db *sql.DB, logger *slog.Logger) {
	for {
		if n, err := forgetPass(ctx, db, forgetBatch, forgetPause); err != nil && ctx.Err() == nil {
			logger.Warn("episodic: removing vectors failed, trying again later", "removed", n)
		} else if n > 0 {
			logger.Info("episodic: removed vectors that recall does not use", "removed", n)
		}
		if !wait(ctx, forgetEvery) {
			return
		}
	}
}

func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// forgetPass goes through all vectors once. Each batch is a short transaction of
// its own, and what recall returns is asked before it. When that cannot be asked,
// nothing of the batch is removed. A pass that was cut short loses nothing: what
// is done has no vector any more, and the next one starts again.
func forgetPass(ctx context.Context, db *sql.DB, batch int, pause time.Duration) (removed int, err error) {
	select {
	case forgetting <- struct{}{}:
		defer func() { <-forgetting }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	after := ""
	for {
		closed, last, seen, err := closedVectors(ctx, db, after, batch)
		if err != nil {
			return removed, err
		}
		if len(closed) > 0 {
			if err := forget(ctx, db, closed); err != nil {
				return removed, err
			}
			removed += len(closed)
		}
		if seen < batch {
			return removed, nil
		}
		after = last
		if !wait(ctx, pause) {
			return removed, ctx.Err()
		}
	}
}

func closedVectors(ctx context.Context, db *sql.DB, after string, batch int) (closed []string, last string, seen int, err error) {
	rows, err := db.QueryContext(ctx, `SELECT em.entry_id, `+chataudience.ChatContentRecallSQL("e")+`
		  FROM journal_embeddings em JOIN journal_entries e ON e.id = em.entry_id
		 WHERE em.entry_id > ? AND em.dim > 0 ORDER BY em.entry_id LIMIT ?`, after, batch)
	if err != nil {
		return nil, "", 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var recallable bool
		if err := rows.Scan(&last, &recallable); err != nil {
			return nil, "", 0, err
		}
		if seen++; !recallable {
			closed = append(closed, last)
		}
	}
	return closed, last, seen, rows.Err()
}

// forget leaves the marker the indexer writes for an entry it does not embed, so
// it does not come back to it, and drops the likeness computed from the vector.
func forget(ctx context.Context, db *sql.DB, ids []string) error {
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return withTx(ctx, db, "forget vectors: tx", "", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE journal_embeddings SET model='', dim=0, vector=X'' WHERE entry_id IN (SELECT value FROM json_each(?))`, string(list)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM memory_relations WHERE relation_kind='similar'
			AND (entry_id IN (SELECT value FROM json_each(?1)) OR related_entry_id IN (SELECT value FROM json_each(?1)))`, string(list))
		return err
	})
}
