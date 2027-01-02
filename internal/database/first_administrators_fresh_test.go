package database

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A server that nobody has set up yet has no administrator to bring back.
func TestFreshInstallHasNothingToSayAboutAdministrators(t *testing.T) {
	t.Setenv("CREWSHIP_OWNER_EMAIL", "")
	path := filepath.Join(t.TempDir(), "new.db")
	db, err := Open("file:" + path)
	require.NoError(t, err)
	defer db.Close()
	var warnings strings.Builder
	require.NoError(t, Migrate(t.Context(), db.DB, slog.New(slog.NewTextHandler(&warnings, &slog.HandlerOptions{Level: slog.LevelWarn}))))
	require.NotContains(t, warnings.String(), "NO INSTANCE ADMINISTRATOR")
	require.NotContains(t, warnings.String(), RestoreAccountCommand)
	lines, err := OpenAccountReviews(t.Context(), db.DB)
	require.NoError(t, err)
	require.Empty(t, lines)
	left, err := AdministratorLeft(t.Context(), db.DB, nil)
	require.NoError(t, err)
	require.Equal(t, NoAccounts, left)
	report := CheckUpgrade(t.Context(), db.DB, path)
	require.True(t, report.Complete)
	for _, f := range report.Findings {
		require.NotContains(t, []string{"no_administrator_left", "administrator_unconfirmed", "suspended_accounts"}, f.Code)
	}
}
