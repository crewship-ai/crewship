package main

import (
	"context"
	"io"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetBoard(t *testing.T) {
	t.Setenv("CREWSHIP_RATELIMIT_DISABLED", "true")
	cfgPath, db := startIssueWorkAcceptanceServer(t)
	if _, err := db.Exec("UPDATE crews SET slug='engineering' WHERE id='iw-crew'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE agents SET agent_role='LEAD' WHERE id='iw-agent'"); err != nil {
		t.Fatal(err)
	}
	cfg := readCfg(t, cfgPath)
	client := cli.NewClient(cfg.Server, cfg.Token, cfg.Workspace)
	ids := map[string]string{}
	for i := 0; i < 2; i++ {
		rows, err := seedDatasetBoard(context.Background(), client, io.Discard)
		if err != nil {
			t.Fatalf("pass %d: %+v: %v", i, rows, err)
		}
		if len(rows) != 10 {
			t.Fatalf("incomplete report: %+v", rows)
		}
		for _, row := range rows {
			if row.Step == "board.inbox-review" {
				if row.Status != "SKIP" {
					t.Fatalf("unavailable producer: %+v", row)
				}
				continue
			}
			if i == 0 {
				if row.Status != "CREATED" || row.ID == "" {
					t.Fatalf("first pass: %+v", row)
				}
				ids[row.Step] = row.ID
			} else if row.Status != "EXISTING" || row.ID != ids[row.Step] {
				t.Fatalf("repeat: %+v", row)
			}
		}
	}
}
