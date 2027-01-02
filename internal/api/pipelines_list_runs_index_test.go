package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// A routine's run list seeks idx_journal_ws_pipeline_ts instead of reading
// every journal entry of the workspace, and an entry with a malformed payload
// elsewhere in the workspace does not fail it.
func TestPipelineListRuns_UsesPipelineIndexAndSkipsMalformedPayloads(t *testing.T) {
	h, userID, wsID := newPipelineHandlerForCRUDTest(t)
	seedPipelineWithVersions(t, h, wsID, "pl-idx", "indexed", 1)
	const insert = `INSERT INTO journal_entries (id, workspace_id, trace_id, entry_type, actor_type, summary, payload, ts)
		VALUES (?, ?, ?, ?, 'system', 's', ?, ?)`
	for _, e := range [][]any{
		{"je-run", wsID, "r1", "pipeline.run.started", `{"pipeline_id":"pl-idx","run_id":"r1"}`, "2026-12-10T08:00:00.000000000Z"},
		{"je-other", wsID, "r2", "pipeline.run.started", `{"pipeline_id":"pl-other","run_id":"r2"}`, "2026-12-10T08:01:00.000000000Z"},
		{"je-bad", wsID, "r3", "pipeline.run.started", `not json`, "2026-12-10T08:02:00.000000000Z"},
	} {
		if _, err := h.db.Exec(insert, e...); err != nil {
			t.Fatalf("seed journal %v: %v", e[0], err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/pipelines/indexed/runs", nil)
	req.SetPathValue("slug", "indexed")
	req = withWorkspaceUser(req, userID, wsID, "ADMIN")
	rr := httptest.NewRecorder()
	h.ListRuns(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rr.Code, rr.Body.String())
	}
	var got []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v: %s", err, rr.Body.String())
	}
	if len(got) != 1 || got[0].ID != "je-run" {
		t.Fatalf("entries = %+v, want only je-run", got)
	}

	args := append(chataudience.JournalTextWithheldArgs("u"), wsID, "pipeline.%", "pl-idx")
	rows, err := h.db.Query(`EXPLAIN QUERY PLAN `+pipelineRunEntriesSQL, append(append(args, chataudience.JournalTextReadArgs("u")...), 50)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if p := strings.Join(plan, "\n"); !strings.Contains(p, "idx_journal_ws_pipeline_ts") || strings.Contains(p, "TEMP B-TREE") {
		t.Fatalf("run list does not seek idx_journal_ws_pipeline_ts in ts order:\n%s", p)
	}
}
