package testutil

import (
	"database/sql"
	"testing"
)

// BeforeGuestAdministratorInvariant returns a private in-memory database
// without the Guest/administrator triggers. Each caller seeds its own legacy
// rows and runs the real upgrade. Only the empty pre-upgrade image is shared.
func BeforeGuestAdministratorInvariant(t *testing.T) *sql.DB {
	t.Helper()
	return memoryWithoutMigration(t, "guest_administrator_invariant")
}
