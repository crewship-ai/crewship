//go:build !clionly

package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/memory"
)

// recoverMemoryBeforeServe runs after migration and before server construction.
// If an intent cannot be settled, admitting another writer would make the
// filesystem/ledger disagreement harder to repair, so boot fails closed.
// An intent recorded by an agent run is republished only while that run still
// holds its authority; one whose run lost it while the process was down is
// settled as conflicted and publishes nothing.
func recoverMemoryBeforeServe(ctx context.Context, db *sql.DB, memoryRoot, storageRoot string, logger *slog.Logger) error {
	blobRoot := ""
	if memoryRoot != "" {
		blobRoot = filepath.Join(memoryRoot, "versions")
	}
	authority := api.MemoryRecoveryAuthority(db)
	// Writers that set no RecoverAuthorize of their own (the consolidator,
	// the memory tool) check a pending intent's run with the same authority.
	memory.SetDefaultRecoverAuthority(authority)
	recovered, conflicted, err := memory.RecoverPendingAuthorized(ctx, db, blobRoot, storageRoot, authority)
	if err != nil {
		return fmt.Errorf("recover pending memory mutations before serving: %w", err)
	}
	if recovered > 0 || conflicted > 0 {
		logger.Warn("memory mutation recovery completed before serving",
			"recovered", recovered, "conflicted", conflicted)
	}
	return nil
}
