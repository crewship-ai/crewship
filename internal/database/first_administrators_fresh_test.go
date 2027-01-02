package database

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A server that nobody has set up yet has no administrator to bring back.
func TestFreshInstallHasNothingToSayAboutAdministrators(t *testing.T) {
	t.Setenv("CREWSHIP_OWNER_EMAIL", "")
	db, err := Open("file:" + filepath.Join(t.TempDir(), "new.db"))
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, Migrate(t.Context(), db.DB, slog.New(slog.DiscardHandler)))
	lines, err := OpenAccountReviews(t.Context(), db.DB)
	require.NoError(t, err)
	require.Empty(t, lines)
}
