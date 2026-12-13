package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// Reviving a soft-deleted routine purges its journal history through
// idx_journal_ws_pipeline_ts, not by reading and parsing every journal entry
// of every workspace under the writer. An entry with a malformed payload does
// not fail the save.
func TestStore_Save_RevivePurgesJournalThroughPipelineIndex(t *testing.T) {
	db := testutil.MigratedDB(t)
	ctx := context.Background()
	if _, err := db.Exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws_test','Test','test')`); err != nil {
		t.Fatal(err)
	}
	s := NewStore(db.DB)
	input := func() SaveInput {
		in := validSaveInput("purge-indexed")
		in.Author.CrewID, in.Author.AgentID = "", ""
		return in
	}
	first, err := s.Save(ctx, input())
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	const insert = `INSERT INTO journal_entries (id, workspace_id, entry_type, actor_type, summary, payload) VALUES (?, 'ws_test', ?, 'system', 's', ?)`
	for _, e := range [][]any{
		{"je-run", "pipeline.run.failed", `{"pipeline_id":"` + first.ID + `"}`},
		{"je-audit", "audit.entity.updated", `{"pipeline_id":"` + first.ID + `","action":"publish"}`},
		{"je-other", "pipeline.run.failed", `{"pipeline_id":"pln_other"}`},
		{"je-bad", "pipeline.run.failed", `not json`},
	} {
		if _, err := db.Exec(insert, e...); err != nil {
			t.Fatalf("seed %v: %v", e[0], err)
		}
	}
	if err := s.SoftDelete(ctx, first.ID); err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	if _, err := s.Save(ctx, input()); err != nil {
		t.Fatalf("revive save: %v", err)
	}
	rows, err := db.Query(`SELECT id FROM journal_entries WHERE id LIKE 'je-%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		left = append(left, id)
	}
	rows.Close()
	if got := strings.Join(left, ","); got != "je-bad,je-other" {
		t.Fatalf("journal entries left = %q, want je-bad,je-other", got)
	}

	for _, q := range []string{
		`SELECT workspace_id, seq FROM journal_entries WHERE ` + purgeJournalWhere,
		`DELETE FROM journal_entries WHERE ` + purgeJournalWhere,
	} {
		plan, err := db.Query(`EXPLAIN QUERY PLAN `+q, "ws_test", first.ID)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for plan.Next() {
			var id, parent, unused int
			var detail string
			if err := plan.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		plan.Close()
		if p := strings.Join(lines, "\n"); !strings.Contains(p, "journal_entries USING INDEX idx_journal_ws_pipeline_ts") {
			t.Fatalf("purge does not seek idx_journal_ws_pipeline_ts:\n%s\n%s", q, p)
		}
	}
}
