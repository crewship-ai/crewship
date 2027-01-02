package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// craftConfirmRig is a PDF made from the person's file in the state after the
// agent asked to change it and its run ended.
type craftConfirmRig struct {
	*craftCreateRig
	page, id string
}

func newCraftConfirmRig(t *testing.T) *craftConfirmRig {
	t.Helper()
	return newCraftConfirmRigFor(t, nil)
}

func newCraftConfirmRigFor(t *testing.T, before func(*artifactPrincipalFixture)) *craftConfirmRig {
	t.Helper()
	r := &craftConfirmRig{craftCreateRig: newCraftCreateRig(t, before)}
	pdf, _ := craftapps.ByAlias("pdf")
	r.fileApp(t, craftCreateFileApp{app: pdf.ID, tool: "page_add_text"})
	r.files["upload.pdf"] = []byte("%PDF-1.7\n% somebody's\n%%EOF\n")
	r.page = r.create(t, "pdf", "Smlouva", "/crew/shared/upload.pdf", "file").PageID
	w := r.call("ask", "")
	var out craftagent.Outcome
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Status != craftagent.StatusNeedsConfirmation || out.Confirmation == nil {
		t.Fatalf("ask: %d %s", w.Code, w.Body)
	}
	r.id = out.Confirmation.ID
	mustExec(t, r.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,entry_type,actor_type,summary,trace_id) VALUES('confirm-ended',?,?,'run.completed','orchestrator','done',?)`, r.a.WorkspaceID, r.a.AgentID, r.a.RunID)
	return r
}

// call is the agent's own call.
func (r *craftConfirmRig) call(request, confirmation string) *httptest.ResponseRecorder {
	return r.tools(r.a.RunID, map[string]any{"op": "call", "doc": r.page, "tool": "page_add_text", "params": map[string]any{"text": "secret text"}, "base_version": 1, "request_id": request, "confirmation_id": confirmation})
}

func (r *craftConfirmRig) answer(user, decision string) (int, craftAgentConfirmationView) {
	method, body := http.MethodPost, `{"decision":"`+decision+`"}`
	if decision == "" {
		method, body = http.MethodGet, ""
	}
	req := httptest.NewRequest(method, "/x", strings.NewReader(body)).WithContext(r.person(user, r.source))
	req.SetPathValue("agentId", r.a.AgentID)
	req.SetPathValue("chatId", r.a.ChatID)
	req.SetPathValue("confirmationId", r.id)
	w := httptest.NewRecorder()
	r.m.confirmation(w, req)
	var v craftAgentConfirmationView
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	return w.Code, v
}

func (r *craftConfirmRig) check(t *testing.T, versions int, params bool) {
	t.Helper()
	if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=?`, r.page); n != versions {
		t.Errorf("%d versions, want %d", n, versions)
	}
	if n := r.count(t, `SELECT count(*) FROM craft_agent_confirmations WHERE id=? AND params IS NOT NULL`, r.id); (n == 1) != params {
		t.Errorf("parameters kept: %v, want %v", n == 1, params)
	}
}

// The run that asked has ended and the server restarted since: Confirm makes
// the change once, however often it is sent, and the agent's next run sees it.
func TestCraftAgentConfirmedChangeIsMadeByTheServerOnce(t *testing.T) {
	r := newCraftConfirmRig(t)
	r.m = newCraftNativeAgentManager(r.m.human, r.m.documents, r.m.config)
	r.check(t, 1, true)
	if w := r.call("ask", r.id); w.Code == 200 {
		t.Fatalf("an ended run still changes documents: %s", w.Body)
	}
	if code, _ := r.answer("someone-else", "confirm"); code == 200 {
		t.Fatal("another person confirmed")
	}
	r.check(t, 1, true)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if code, v := r.answer(r.a.HumanUserID, "confirm"); code != 200 || (v.State != "used" && v.State != "confirmed") {
				t.Errorf("confirm: %d %+v", code, v)
			}
		})
	}
	wg.Wait()
	for _, decision := range []string{"confirm", ""} {
		if code, v := r.answer(r.a.HumanUserID, decision); code != 200 || v.State != "used" || v.Version != 2 || v.Reason != "" {
			t.Fatalf("%q: %d %+v", decision, code, v)
		}
	}
	if code, _ := r.answer(r.a.HumanUserID, "cancel"); code != http.StatusConflict {
		t.Fatalf("cancel after confirm: %d", code)
	}
	r.check(t, 2, false)
	if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=? AND version=2 AND actor=?`, r.page, "agent:"+r.a.AgentID); n != 1 {
		t.Error("the version does not name the agent")
	}
	if n := r.count(t, `SELECT count(*) FROM journal_entries WHERE entry_type='craft.agent_tool' AND trace_id=? AND json_extract(payload,'$.status')='saved'`, r.a.RunID); n != 1 {
		t.Errorf("%d audit lines of the change", n)
	}
	// Confirming opens only that one call: the ended run stays ended.
	if w := r.call("more", ""); w.Code == 200 {
		t.Fatalf("the ended run came back: %s", w.Body)
	}

	r.next(t, "run-after", "message-after")
	w := r.tools("run-after", map[string]any{"op": "documents"})
	var reply craftAgentDocumentsReply
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || len(reply.Confirmations) != 1 || reply.Confirmations[0].State != "used" || reply.Confirmations[0].Version != 2 {
		t.Fatalf("documents: %d %s", w.Code, w.Body)
	}
}

// What stops a confirmed change is checked when it is made, and said.
func TestCraftAgentConfirmedChangeThatIsNotMade(t *testing.T) {
	for name, tc := range map[string]struct {
		before        func(*testing.T, *craftConfirmRig)
		decision      string
		code          int
		state, reason string
		versions      int
		params        bool
	}{
		"cancelled": {decision: "cancel", code: 200, state: "declined", versions: 1},
		"expired": {before: func(t *testing.T, r *craftConfirmRig) {
			mustExec(t, r.db, `UPDATE craft_agent_confirmations SET expires_at=1`)
			if err := r.m.clearExpiredConfirmations(t.Context(), time.Now()); err != nil {
				t.Fatal(err)
			}
		}, decision: "confirm", code: http.StatusConflict, state: "expired", versions: 1},
		"confirmed but never made": {before: func(t *testing.T, r *craftConfirmRig) {
			mustExec(t, r.db, `UPDATE craft_agent_confirmations SET state='confirmed',expires_at=1`)
		}, decision: "confirm", code: 200, state: "expired", versions: 1, params: true},
		"newer version": {before: func(t *testing.T, r *craftConfirmRig) {
			mustExec(t, r.db, `INSERT INTO artifact_versions(workspace_id,page_id,version,manifest_json,actor,created_at) SELECT workspace_id,page_id,2,manifest_json,?,created_at FROM artifact_versions WHERE page_id=? AND version=1`, "user:"+r.a.HumanUserID, r.page)
			mustExec(t, r.db, `UPDATE artifact_version_heads SET latest_version=2 WHERE page_id=?`, r.page)
		}, decision: "confirm", code: 200, state: "used", reason: craftagent.ReasonVersionMoved, versions: 2},
		"edits turned off": {before: func(t *testing.T, r *craftConfirmRig) {
			if w := r.edits(r.person(r.a.HumanUserID, r.source), r.page, r.a.ChatID, false); w.Code != 200 {
				t.Fatalf("edits off: %d %s", w.Code, w.Body)
			}
		}, decision: "confirm", code: 200, state: "confirmed", reason: craftagent.ReasonConsent, versions: 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCraftConfirmRig(t)
			if tc.before != nil {
				tc.before(t, r)
			}
			code, v := r.answer(r.a.HumanUserID, tc.decision)
			if code != tc.code {
				t.Fatalf("%d %+v", code, v)
			}
			if code == 200 && (v.State != tc.state || v.Reason != tc.reason || (v.Message == "") != (tc.reason == "") || v.Version != 0) {
				t.Errorf("answer %+v", v)
			}
			if _, v = r.answer(r.a.HumanUserID, ""); v.State != tc.state || v.Version != 0 {
				t.Errorf("later %+v", v)
			}
			r.check(t, tc.versions, tc.params)
		})
	}
}

// The server stopped in the middle of the change: nothing was saved, and
// confirming again makes it once the interrupted attempt is over.
func TestCraftAgentConfirmedChangeContinuesAfterARestart(t *testing.T) {
	r := newCraftConfirmRig(t)
	sha := ""
	if err := r.db.QueryRow(`SELECT call_sha256 FROM craft_agent_confirmations WHERE id=?`, r.id).Scan(&sha); err != nil {
		t.Fatal(err)
	}
	mustExec(t, r.db, `UPDATE craft_agent_confirmations SET state='used'`)
	mustExec(t, r.db, `INSERT INTO craft_agent_requests(workspace_id,page_id,run_id,request_id,agent_id,tool,call_sha256,state,claim_until) VALUES(?,?,?,'ask',?,'pending',?,'pending',?)`,
		r.a.WorkspaceID, r.page, r.a.RunID, r.a.AgentID, sha, time.Now().Add(time.Minute).Unix())
	if code, v := r.answer(r.a.HumanUserID, "confirm"); code != 200 || v.State != "confirmed" || v.Reason != craftagent.ReasonInFlight {
		t.Fatalf("%d %+v", code, v)
	}
	r.check(t, 1, true)
	mustExec(t, r.db, `UPDATE craft_agent_requests SET claim_until=1 WHERE request_id='ask'`)
	if code, v := r.answer(r.a.HumanUserID, "confirm"); code != 200 || v.State != "used" || v.Version != 2 {
		t.Fatalf("%d %+v", code, v)
	}
	r.check(t, 2, false)
}

// Confirmed just before the question expires, with an engine slower than what
// was left: nobody is told that nothing was changed while the change is made.
func TestCraftAgentConfirmedChangeOutlastsTheExpiry(t *testing.T) {
	r := newCraftConfirmRig(t)
	during := 0
	r.saving = func() {
		mustExec(t, r.db, `UPDATE craft_agent_confirmations SET expires_at=1`)
		if err := r.m.clearExpiredConfirmations(t.Context(), time.Now()); err != nil {
			t.Error(err)
		}
		for _, decision := range []string{"", "confirm"} { // another window
			if code, v := r.answer(r.a.HumanUserID, decision); code != 200 || v.State != "confirmed" || v.Message != "" {
				t.Errorf("during, %q: %d %+v", decision, code, v)
			}
		}
		during++
	}
	code, v := r.answer(r.a.HumanUserID, "confirm")
	if during == 0 {
		t.Fatal("the change did not reach the save")
	}
	if code != 200 || v.State != "used" || v.Version != 2 {
		t.Fatalf("%d %+v", code, v)
	}
	r.saving = nil
	if _, v = r.answer(r.a.HumanUserID, ""); v.State != "used" || v.Version != 2 {
		t.Fatalf("later %+v", v)
	}
	r.check(t, 2, false)
}
