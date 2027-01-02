package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetBoard(t *testing.T) {
	t.Run("pending handoff", func(t *testing.T) {
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.Path != "/api/v1/demo/scenarios" {
				t.Error("unexpected scenario request")
			}
			n++
			if n == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(202)
				io.WriteString(w, `{"key":"issue_task_review","status":"PENDING"}`)
				return
			}
			io.WriteString(w, `{"key":"issue_task_review","status":"CREATED"}`)
		}))
		defer srv.Close()
		status, err := boardReviewScenario(context.Background(), cli.NewClient(srv.URL, "fixture", ""))
		if err != nil || n != 2 || status != "CREATED" {
			t.Fatal(n, status, err)
		}
	})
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
		if (err != nil) != (i == 0) {
			t.Fatalf("pass %d: %+v: %v", i, rows, err)
		}
		if len(rows) != 10 {
			t.Fatalf("incomplete report: %+v", rows)
		}
		for _, row := range rows {
			if row.Step == "board.inbox-review" {
				if (i == 0 && row.Status != "MISSING") || (i == 1 && (row.Status != "EXISTING" || row.ID != ids["board.review-task"])) {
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
		if i == 0 {
			// The nightly lacks the isolated scenario producer. Model its
			// persisted outcome, then exercise the normal mission read route.
			if _, err := db.Exec("UPDATE mission_tasks SET needs_review=1 WHERE id=?", ids["board.review-task"]); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("UPDATE missions SET status='TODO' WHERE id=? AND status='BACKLOG' AND assignee_id IS NULL", ids["board.triage"]); err != nil {
				t.Fatal(err)
			}
		}
	}
}
