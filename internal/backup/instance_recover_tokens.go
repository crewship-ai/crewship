package backup

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// revokeRecoveredCLITokens revokes every CLI token of a recovered instance, of
// both tiers, and reports how many it ended. The bundle may be older than a
// revocation and nothing here can tell, so no token comes back. The records
// stay, so people see which tokens to replace.
func revokeRecoveredCLITokens(ctx context.Context, db *sql.DB) (int, error) {
	res, err := db.ExecContext(ctx, `UPDATE cli_tokens SET revoked_at=? WHERE revoked_at IS NULL`, tsformat.Format(time.Now()))
	if err != nil {
		return 0, fmt.Errorf("backup: revoke source CLI tokens: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("backup: count revoked CLI tokens: %w", err)
	}
	var left int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cli_tokens WHERE revoked_at IS NULL`).Scan(&left); err != nil {
		return 0, fmt.Errorf("backup: check revoked CLI tokens: %w", err)
	}
	if left != 0 {
		return 0, fmt.Errorf("backup: revoke source CLI tokens: %d are still active", left)
	}
	return int(n), nil
}
