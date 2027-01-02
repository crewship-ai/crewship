package api

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// A run nobody can be named for passes nothing on, and that is reported. Fixed
// text goes out as before.
func TestRunWithoutAStarterPassesNothingOn(t *testing.T) {
	r := newNotSentRig(t)
	for slug, args := range map[string]string{"values": `"About {{ inputs.note }}"`, "fixed": `"Weekly check"`} {
		r.seedPipeline(t, "p-"+slug, slug, `{"dsl_version":"1.0","name":"`+slug+`","inputs":[{"name":"note","type":"string"}],"steps":[{"id":"create","type":"crewship","action":"issue.create","args":{"title":`+args+`}}]}`)
		res, err := r.exec.Run(t.Context(), pipeline.RunInput{PipelineID: "p-" + slug, WorkspaceID: r.ws, Mode: pipeline.ModeRun, Inputs: map[string]any{"note": "secret-note"}})
		if err != nil {
			t.Fatal(err)
		}
		told := len(r.told())
		if slug == "fixed" && res.Status != "WAITING" || slug == "values" && (res.Status != "FAILED" || !strings.Contains(res.ErrorMessage, "not sent") || told != 3) {
			t.Errorf("%s: %+v, told %d", slug, res, told)
		}
	}
	if r.actions.executed() != 0 {
		t.Errorf("%d actions", r.actions.executed())
	}
}

// An action approved before this version, in a run an agent started with nobody
// behind it: the card warns, the approval stays and nothing is made.
func TestApprovedActionOfAnAgentAloneIsReported(t *testing.T) {
	r := newNotSentRig(t)
	run, token := r.waiting("alone", heldCreate)
	r.do(`DELETE FROM pending_runs`)
	r.do(`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('agent-alone',?,'held-crew','Agent','agent-alone')`, r.ws)
	r.do(`UPDATE pipeline_runs SET triggered_via='call_pipeline',triggered_by_id=NULL,invoking_agent_id='agent-alone' WHERE id=?`, run)
	warning, err := pipeline.ApprovalWarning(t.Context(), r.db, r.ws, token)
	if err != nil || !strings.HasPrefix(warning, "If you approve this, this step will not be carried out: the text of this run comes from a chat") {
		t.Errorf("warning %q %v", warning, err)
	}
	if status, reason := r.approve(run, token, "admin"); status != "failed" || !strings.Contains(reason, "not sent") {
		t.Errorf("%s %q", status, reason)
	}
	const title = "This action was approved but was not carried out."
	if got := r.told(); len(got) != 2 || got[r.user] != title || got["admin"] != title || r.actions.executed() != 0 {
		t.Errorf("told %v, %d actions", got, r.actions.executed())
	}
}

// Saying no is an answer. Nobody else is told about it.
func TestRefusedSendingIsNotReported(t *testing.T) {
	c := newChatRuns(t)
	c.routine("refused", c.request("send", "/refused", "{{ inputs.note }}", ""))
	res := c.start("refused", "asked-in-managers", "mark")
	token, _, _, _ := c.card(res.RunID)
	c.decide(res.RunID, token, false)
	c.end(res.RunID, token)
	var told int
	if err := c.journalReaders.h.db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE json_extract(payload_json,'$.subkind')=?`, pipeline.NotSentSubkind).Scan(&told); err != nil || told != 0 {
		t.Errorf("told %d %v", told, err)
	}
}
