package server

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/crewship-ai/crewship/internal/keeper/secrets"
)

// secretsAdapter adapts *secrets.Store to the api.SecretGetter interface,
// which expects Get(credentialID string) (plainValue string, found bool).
type secretsAdapter struct {
	store  *secrets.Store
	db     *sql.DB
	logger *slog.Logger
}

// Get returns the plaintext value for the given credential ID, or a miss when
// the cached value is not the one stored now: the cache is filled once at
// start, and a value rotated since then must not be handed out. On a miss
// /keeper/execute reads the vault itself.
func (a *secretsAdapter) Get(credentialID string) (string, bool) {
	cred, found := a.store.Get(credentialID)
	if !found {
		return "", false
	}
	var current string
	err := a.db.QueryRow(`SELECT encrypted_value FROM credentials
		WHERE id = ? AND status = 'ACTIVE' AND deleted_at IS NULL`, credentialID).Scan(&current)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			a.logger.Error("keeper: check cached secret", "credential_id", credentialID, "error", err)
		}
		return "", false
	}
	if current != cred.Sealed {
		return "", false
	}
	return cred.PlainValue, true
}

// newSecretsAdapter creates a secrets store, loads all SECRET credentials from
// the database, and returns an adapter that satisfies api.SecretGetter.
// Returns nil if the store cannot be loaded (credentials may not be decryptable
// without a valid ENCRYPTION_KEY, which is acceptable in dev/test environments).
func newSecretsAdapter(ctx context.Context, db *sql.DB, logger *slog.Logger) *secretsAdapter {
	store := secrets.New()
	if err := store.Reload(ctx, db); err != nil {
		logger.Warn("keeper: failed to load secrets store — /keeper/execute ALLOW will return 500",
			"error", err)
		return nil
	}
	count := store.Count()
	logger.Info("keeper secrets store loaded", "secret_credentials", count)
	return &secretsAdapter{store: store, db: db, logger: logger}
}
