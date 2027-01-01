//go:build !craftpackages && !real_gridcraft_engine

package server

import (
	"os"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// Most tests here open one or two private copies of the migrated database. Under
// the race detector, reading the schema of a copy is most of the time of a test,
// so copies are opened ahead of demand, as in internal/api. The builds with a
// real Craft engine have a TestMain of their own.
func TestMain(m *testing.M) {
	stop := testutil.PrefetchMigratedDBs(2, 4)
	code := m.Run()
	stop()
	os.Exit(code)
}
