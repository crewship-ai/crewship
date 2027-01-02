package journal

import (
	"context"
	"database/sql"
	"errors"
)

// TailState is a workspace chain's tip as an ordinary append would find it.
type TailState struct {
	Seq    int64  // highest chained seq, 0 for an empty chain
	TS     string // that entry's timestamp, empty for an empty chain
	Admits bool   // an ordinary append would chain onto it
	// Refusal says why it does not: "signing_key_unavailable" when the tail
	// was signed with a key this keyring no longer holds, "chain_integrity"
	// when it does not authenticate otherwise. Empty when Admits.
	Refusal string
}

// Tail refusal classes, as TailState.Refusal reports them.
const (
	RefusalSigningKeyUnavailable = "signing_key_unavailable"
	RefusalChainIntegrity        = "chain_integrity"
)

// RefusalOf classifies a chain admission error.
func RefusalOf(err error) string {
	if errors.Is(err, ErrSigningKeyUnavailable) {
		return RefusalSigningKeyUnavailable
	}
	return RefusalChainIntegrity
}

// WorkspaceTailState reads the workspace chain tail and reports whether an
// ordinary append would be admitted: the same tail check the writer makes
// (loadChainHeadWithKeys), in a read-only transaction. A tail that does not
// authenticate under keys, such as one signed with a lost key, does not
// admit, and the workspace's audited writes and agent runs are refused until
// an OWNER reseals it.
func WorkspaceTailState(ctx context.Context, db *sql.DB, workspace string, keys *SigningKeys) (TailState, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return TailState{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	var state TailState
	err = tx.QueryRowContext(ctx, `SELECT seq, ts FROM journal_entries WHERE workspace_id = ? AND seq > 0 ORDER BY seq DESC LIMIT 1`, workspace).Scan(&state.Seq, &state.TS)
	if errors.Is(err, sql.ErrNoRows) {
		state.Admits = true
		return state, nil
	}
	if err != nil {
		return TailState{}, err
	}
	if _, err := loadChainHeadWithKeys(ctx, tx, workspace, keys); err != nil {
		if !isChainAdmissionError(err) {
			return TailState{}, err
		}
		state.Refusal = RefusalOf(err)
		return state, nil
	}
	state.Admits = true
	return state, nil
}
