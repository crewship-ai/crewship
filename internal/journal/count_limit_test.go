package journal_test

import (
	"fmt"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// Counting stops where it is told to.
func TestCountStopsAtTheLimit(t *testing.T) {
	db := testutil.MigratedDB(t)
	if _, err := db.Exec(`INSERT INTO workspaces(id,name,slug) VALUES('w','W','w')`); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if _, err := db.Exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary) VALUES(?,'w','2026-01-01T00:00:00.000Z','llm.call','agent','zebra')`, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	for _, search := range []string{"", "zebra"} {
		for most, want := range map[int64]int64{4: 4, 5: 5, 6: 5} {
			n, err := journal.CountUpTo(t.Context(), db.DB, journal.Query{WorkspaceID: "w", FTSQuery: search}, most)
			if err != nil || n != want {
				t.Errorf("%q up to %d: %d %v, want %d", search, most, n, err, want)
			}
		}
	}
}
