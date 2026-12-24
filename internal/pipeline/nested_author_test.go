package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A routine started without a person may call another one. The called routine
// answers for its own author, exactly as if it had been started directly.
func TestCalledRoutineAnswersForItsOwnAuthor(t *testing.T) {
	db := openStoreTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS users(id TEXT PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS workspace_members(workspace_id TEXT,user_id TEXT,role TEXT,capabilities TEXT,access_mode TEXT NOT NULL DEFAULT 'trusted')`,
	} {
		mustExec(t, db, statement)
	}
	if rows, err := db.Query(`SELECT suspended_at FROM users`); err != nil {
		mustExec(t, db, `ALTER TABLE users ADD COLUMN suspended_at TEXT`)
	} else {
		_ = rows.Close()
	}
	mustExec(t, db, `INSERT INTO users(id) VALUES('author')`)
	mustExec(t, db, `INSERT INTO workspace_members(workspace_id,user_id,role) VALUES('ws_test','author','MEMBER')`)

	store := NewStore(db)
	runner := newMockRunner()
	runner.outputsBySlug["agent_lead"] = []string{"from the called routine", "from the called routine", "from the called routine"}
	exec := NewExecutor(store, NewResolver(db), runner, nil)
	exec.invocationCheck = NewInvocationAuthorityChecker(db)
	parent := fakePipeline(t, "caller", `{"dsl_version":"1.0","name":"caller","steps":[{"id":"call","type":"call_pipeline","pipeline_slug":"called"}]}`, "crew_a", "agent_lead", store)
	child := fakePipeline(t, "called", `{"dsl_version":"1.0","name":"called","steps":[{"id":"say","type":"agent_run","agent_slug":"agent_lead","prompt":"say hi"}]}`, "crew_a", "agent_lead", store)
	exec.WithPipelineResolver(pipeResolverFn(func(context.Context, string, string) (*Pipeline, error) { return child, nil }))
	run := func(via TriggeredVia) *RunResult {
		t.Helper()
		res, err := exec.Run(t.Context(), RunInput{PipelineID: parent.ID, WorkspaceID: "ws_test", AuthorCrewID: "crew_a", Mode: ModeRun, TriggeredVia: via})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	if res := run(TriggeredViaSchedule); res.Status != "COMPLETED" || res.Output != "from the called routine" {
		t.Fatalf("an agent's routine: %s %q %s", res.Status, res.Output, res.ErrorMessage)
	}
	mustExec(t, db, `UPDATE pipelines SET author_user_id='author' WHERE slug='called'`)
	if res := run(TriggeredViaWebhook); res.Status != "COMPLETED" {
		t.Fatalf("a member's routine: %s %s", res.Status, res.ErrorMessage)
	}
	mustExec(t, db, `UPDATE users SET suspended_at='2026-01-01T00:00:00Z' WHERE id='author'`)
	if res := run(TriggeredViaSchedule); res.Status != "FAILED" || !strings.Contains(res.ErrorMessage, ErrInvocationAuthorityRevoked.Error()) {
		t.Fatalf("a suspended person's routine: %s %s", res.Status, res.ErrorMessage)
	}

	// The caller answers for its author too, before it calls anything.
	mustExec(t, db, `UPDATE pipelines SET author_user_id=CASE slug WHEN 'caller' THEN 'author' END`)
	if _, err := exec.Run(t.Context(), RunInput{PipelineID: parent.ID, WorkspaceID: "ws_test", AuthorCrewID: "crew_a", Mode: ModeRun, TriggeredVia: TriggeredViaSchedule}); !errors.Is(err, ErrInvocationAuthorityRevoked) {
		t.Fatalf("a suspended person's caller: %v", err)
	}
}
