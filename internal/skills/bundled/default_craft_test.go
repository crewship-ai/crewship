package bundled_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/skills/bundled"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// A workspace whose routine-author entry did not come from the bundled set
// still creates agents: that playbook is skipped, the others are attached.
// Crewship Craft itself must be the bundled one.
func TestAssignDefaultCraftSkill_SkipsAnOptionalPlaybookFromAnotherSource(t *testing.T) {
	db := testutil.MigratedSQLDB(t)
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	if err := bundled.Install(ctx, db, slog.New(slog.NewTextHandler(discardWriter{}, nil))); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE skills SET source = 'IMPORTED' WHERE vendor = 'crewship' AND slug = 'routine-author'`); err != nil {
		t.Fatalf("mark routine-author as imported: %v", err)
	}
	assign := func(agentID string) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if err := bundled.AssignDefaultCraftSkill(ctx, tx, agentID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := assign("agent-1"); err != nil {
		t.Fatalf("assign with an imported routine-author: %v", err)
	}
	rows, err := db.Query(`SELECT s.slug FROM agent_skills a JOIN skills s ON s.id = a.skill_id WHERE a.agent_id = 'agent-1' ORDER BY s.slug`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var slug string
		_ = rows.Scan(&slug)
		got = append(got, slug)
	}
	rows.Close()
	if len(got) != 3 || got[0] != "crewship-artifacts" || got[1] != "crewship-craft" || got[2] != "crewship-excel" {
		t.Fatalf("attached %v, want crewship-artifacts, crewship-craft and crewship-excel", got)
	}

	if _, err := db.Exec(`UPDATE skills SET source = 'IMPORTED' WHERE vendor = 'crewship' AND slug = 'crewship-craft'`); err != nil {
		t.Fatal(err)
	}
	if err := assign("agent-2"); err == nil {
		t.Fatal("an imported crewship-craft was attached as the default")
	}
}
