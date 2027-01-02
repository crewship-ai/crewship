package api

import (
	"net/http"
	"testing"
)

// A run without a human that came from a question about an artifact reads it and
// does not write it, also with a write grant its owner issued. Other artifacts
// and other runs are not held.
func TestUnattendedRun_FromAQuestionDoesNotWrite(t *testing.T) {
	g := newRunScopeRig(t)
	db, a := g.f.rig.db, g.f.a
	asked := g.standing(t, "ua-asked", a.AgentID, "write", a.HumanUserID)
	g.standing(t, "ua-other", a.AgentID, "write", a.HumanUserID)
	mustExec(t, db, `INSERT INTO page_question_holds(message_id,workspace_id,chat_id,page_id,source) VALUES('ua-question',?,?,?,?)`, a.WorkspaceID, a.ChatID, asked, craftMessageDocumentOpen)
	mustExec(t, db, `INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES('ua-origin',?,'ua-root',?,'ua-question','{}','2026-12-22T10:00:00Z')`, a.WorkspaceID, a.ChatID)
	free := g.unattended(t, "ua-run-free", a.AgentID, "SCHEDULED")
	run := g.unattended(t, "ua-run-asked", a.AgentID, "SCHEDULED")
	damaged := g.unattended(t, "ua-run-damaged", a.AgentID, "SCHEDULED")
	mustExec(t, db, `UPDATE journal_entries SET payload='{"chat_origin_id":' WHERE trace_id=? AND entry_type='run.started'`, damaged.runID)
	mustExec(t, db, `UPDATE journal_entries SET payload=json_set(payload,'$.chat_origin_id','ua-origin') WHERE trace_id=? AND entry_type='run.started'`, run.runID)
	if w := run.tool(g, "artifact_versions", "ua-asked", `{}`); w.Code != http.StatusOK {
		t.Fatalf("read: %d %s", w.Code, w.Body)
	}
	if w := run.tool(g, "artifact_publish", "ua-asked", artifactProjectBody(1, "Second")); w.Code != http.StatusForbidden {
		t.Errorf("write from the question: %d %s", w.Code, w.Body)
	}
	if w := run.tool(g, "artifact_publish", "ua-other", artifactProjectBody(1, "Second")); w.Code != http.StatusOK {
		t.Errorf("another artifact: %d %s", w.Code, w.Body)
	}
	if w := free.tool(g, "artifact_publish", "ua-asked", artifactProjectBody(1, "Second")); w.Code != http.StatusOK {
		t.Errorf("another run: %d %s", w.Code, w.Body)
	}
	// A start that cannot be read may have come from a question.
	if w := damaged.tool(g, "artifact_versions", "ua-other", `{}`); w.Code != http.StatusOK {
		t.Errorf("read with a damaged start: %d %s", w.Code, w.Body)
	}
	if w := damaged.tool(g, "artifact_publish", "ua-other", artifactProjectBody(2, "Third")); w.Code != http.StatusForbidden {
		t.Errorf("write with a damaged start: %d %s", w.Code, w.Body)
	}
}
