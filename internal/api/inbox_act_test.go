package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// PRD §18 scenario 15, second half (B15, #2389): acting on a NEEDS_HUMAN
// card resumes the run, writes a receipt, and updates the same thread.
// The fixture is the real mention fixture — real AssignmentHandler as the
// dispatcher, so `answer` produces a real assignment attached to the
// session that asked.

type needsHumanRig struct {
	f            *mentionFixture
	ih           *InboxHandler
	sessionID    string
	assignmentID string
	cardID       string
}

func setupNeedsHumanRig(t *testing.T) *needsHumanRig {
	t.Helper()
	f := setupMentionFixture(t)
	sessionID, assignmentID := "sess_b15", "asg_b15"
	seedSession(t, f, sessionID, "active")
	execOrFatal(t, f.db, `UPDATE issue_agent_sessions SET agent_version = 3 WHERE id = ?`, sessionID)
	seedSessionAssignment(t, f, assignmentID, sessionID, "COMPLETED")
	execOrFatal(t, f.db, `UPDATE issue_agent_sessions SET state = 'awaiting_input' WHERE id = ?`, sessionID)
	f.assign.createOutcomeInboxItem(context.Background(), assignmentID, f.wsID, "worker", "blocked: which bucket?")

	var cardID string
	if err := f.db.QueryRow(`SELECT id FROM inbox_items WHERE kind = ? AND source_id = ?`,
		inbox.KindRunNeedsHuman, assignmentID).Scan(&cardID); err != nil {
		t.Fatalf("card not raised: %v", err)
	}
	ih := NewInboxHandler(f.db, newTestLogger(), nil)
	ih.SetMentionDispatcher(f.assign)
	return &needsHumanRig{f: f, ih: ih, sessionID: sessionID, assignmentID: assignmentID, cardID: cardID}
}

func (r *needsHumanRig) act(t *testing.T, cardID, body string) *httptest.ResponseRecorder {
	t.Helper()
	return r.actAs(t, r.f.userID, "OWNER", cardID, body)
}

func (r *needsHumanRig) actAs(t *testing.T, userID, role, cardID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/x", strings.NewReader(body))
	req.SetPathValue("id", cardID)
	req = withWorkspaceUser(req, userID, r.f.wsID, role)
	rr := httptest.NewRecorder()
	r.ih.Act(rr, req)
	r.f.assign.WaitDispatches()
	return rr
}

func (r *needsHumanRig) card(t *testing.T) (state, action, by string, payload map[string]any) {
	t.Helper()
	var payloadJSON string
	var act, byp sql.NullString
	if err := r.f.db.QueryRow(`SELECT state, resolved_action, resolved_by_user_id, payload_json FROM inbox_items WHERE id = ?`, r.cardID).
		Scan(&state, &act, &byp, &payloadJSON); err != nil {
		t.Fatalf("read card: %v", err)
	}
	_ = json.Unmarshal([]byte(payloadJSON), &payload)
	return state, act.String, byp.String, payload
}

func TestInboxAct_Answer_ResumesTheSessionThatAsked(t *testing.T) {
	r := setupNeedsHumanRig(t)
	rr := r.act(t, r.cardID, `{"action":"answer","input":"Use the staging bucket."}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		State   string          `json:"state"`
		Action  string          `json:"action"`
		Receipt inboxActReceipt `json:"receipt"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.State != "resolved" || resp.Action != "answer" {
		t.Fatalf("resp = %+v", resp)
	}

	// 1. The answer is a comment on the issue, by the person.
	var n int
	if err := r.f.db.QueryRow(`SELECT COUNT(*) FROM mission_comments WHERE mission_id = ? AND author_type = 'user' AND author_id = ? AND body = 'Use the staging bucket.'`,
		r.f.missionID, r.f.userID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("answer comment rows = %d (err %v), want 1", n, err)
	}
	if resp.Receipt.CommentID == "" {
		t.Error("receipt lacks the comment id")
	}

	// 2. It became a delivery to the SAME agent, and a new run attached
	//    to the SAME session — the run resumed from the card action.
	if resp.Receipt.DeliveryID == "" || resp.Receipt.DispatchState != mentionDispatchDispatched {
		t.Fatalf("receipt delivery = %q state = %q, want a delivery and %q", resp.Receipt.DeliveryID, resp.Receipt.DispatchState, mentionDispatchDispatched)
	}
	if resp.Receipt.RunID == "" || resp.Receipt.RunID == r.assignmentID {
		t.Fatalf("receipt run_id = %q, want a NEW run", resp.Receipt.RunID)
	}
	var runAgent, runSession string
	if err := r.f.db.QueryRow(`SELECT assigned_to_id, COALESCE(session_id,'') FROM assignments WHERE id = ?`, resp.Receipt.RunID).
		Scan(&runAgent, &runSession); err != nil {
		t.Fatalf("new run row: %v", err)
	}
	if runAgent != r.f.target || runSession != r.sessionID {
		t.Fatalf("new run = agent %s session %s, want agent %s session %s", runAgent, runSession, r.f.target, r.sessionID)
	}
	// Execution and canonical projection consume the answer delivery after
	// the inbox handler has accepted it and returned its durable receipt.
	drainMentionWork(t, r.f)
	var delAgent, delState string
	if err := r.f.db.QueryRow(`SELECT agent_id, state FROM mission_comment_mentions WHERE id = ?`, resp.Receipt.DeliveryID).Scan(&delAgent, &delState); err != nil {
		t.Fatalf("delivery row: %v", err)
	}
	if delAgent != r.f.target || delState != "consumed" {
		t.Fatalf("delivery = agent %s state %s, want %s consumed — the shared dispatcher and projection are drained, "+
			"so this is not load: either finishAssignment's consumeDeliveriesForRun or persist's terminal re-check must have closed the claim (#2407, #2437)",
			delAgent, delState, r.f.target)
	}
	if state, _ := sessionState(t, r.f, r.sessionID); state == "awaiting_input" {
		t.Fatalf("session still awaiting_input after the answer resumed it")
	}

	// 3. A receipt on the issue's event log, after the mentioned event,
	//    naming who acted and against which agent_version.
	var details, payloadJSON string
	if err := r.f.db.QueryRow(`SELECT details, payload_json FROM mission_activity WHERE mission_id = ? AND action = 'inbox_acted'`, r.f.missionID).
		Scan(&details, &payloadJSON); err != nil {
		t.Fatalf("receipt event: %v", err)
	}
	for _, want := range []string{"answer on NEEDS_HUMAN card " + r.cardID, "agent_version 3", "→ run " + resp.Receipt.RunID} {
		if !strings.Contains(details, want) {
			t.Errorf("receipt details %q lacks %q", details, want)
		}
	}
	if resp.Receipt.Seq == 0 || resp.Receipt.AgentVersion == nil || *resp.Receipt.AgentVersion != 3 {
		t.Errorf("receipt seq/agent_version = %d/%v", resp.Receipt.Seq, resp.Receipt.AgentVersion)
	}

	// 4. The same card, resolved in place with the receipt — no new card.
	state, action, by, payload := r.card(t)
	if state != "resolved" || action != "answer" || by != r.f.userID {
		t.Fatalf("card = (%s, %s, %s)", state, action, by)
	}
	if rec, ok := payload["receipt"].(map[string]any); !ok || rec["run_id"] != resp.Receipt.RunID {
		t.Fatalf("card payload receipt = %v", payload["receipt"])
	}
	if payload["who_can_act"] == nil || payload["context"] == nil {
		t.Error("acting dropped the producer's payload keys")
	}
	if err := r.f.db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE kind = ?`, inbox.KindRunNeedsHuman).Scan(&n); err != nil || n != 1 {
		t.Fatalf("run_needs_human cards = %d, want exactly 1", n)
	}

	// 5. Acting again is refused.
	if rr := r.act(t, r.cardID, `{"action":"dismiss"}`); rr.Code != http.StatusConflict {
		t.Fatalf("second act status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
}

func TestInboxAct_Answer_UndeliverableLeavesCardOpen(t *testing.T) {
	r := setupNeedsHumanRig(t)
	stub := &stubMentionDispatcher{err: &agentHeldError{msg: "agent is held"}}
	r.ih.SetMentionDispatcher(stub)
	rr := r.act(t, r.cardID, `{"action":"answer","input":"go ahead"}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "could not be delivered") {
		t.Errorf("body: %s", rr.Body.String())
	}
	if state, _, _, _ := r.card(t); state == "resolved" {
		t.Fatal("card resolved although nothing will pick the answer up")
	}
	var n int
	if err := r.f.db.QueryRow(`SELECT COUNT(*) FROM mission_comments WHERE mission_id = ? AND body = 'go ahead'`, r.f.missionID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the answer comment should still exist (rows=%d err=%v)", n, err)
	}
	if stub.count() != 1 {
		t.Fatalf("dispatch attempts = %d, want 1", stub.count())
	}
}

func TestInboxAct_TakeOverAndDismiss_SettleSessionAndReceipt(t *testing.T) {
	for _, action := range []string{inboxActTakeOver, inboxActDismiss} {
		t.Run(action, func(t *testing.T) {
			r := setupNeedsHumanRig(t)
			rr := r.act(t, r.cardID, `{"action":"`+action+`"}`)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
			}
			if state, _ := sessionState(t, r.f, r.sessionID); state != "idle" {
				t.Fatalf("session state = %s, want idle", state)
			}
			state, got, by, payload := r.card(t)
			if state != "resolved" || got != action || by != r.f.userID {
				t.Fatalf("card = (%s, %s, %s)", state, got, by)
			}
			if payload["receipt"] == nil {
				t.Fatal("card lacks the receipt")
			}
			var n int
			if err := r.f.db.QueryRow(`SELECT COUNT(*) FROM mission_activity WHERE mission_id = ? AND action = 'inbox_acted' AND details LIKE ?`,
				r.f.missionID, action+" on NEEDS_HUMAN card %").Scan(&n); err != nil || n != 1 {
				t.Fatalf("receipt events = %d (err %v)", n, err)
			}
			if err := r.f.db.QueryRow(`SELECT COUNT(*) FROM mission_comment_mentions WHERE mission_id = ?`, r.f.missionID).Scan(&n); err != nil || n != 0 {
				t.Fatalf("deliveries = %d, want 0 — %s must not wake the agent", n, action)
			}
		})
	}
}

func TestInboxAct_Validation(t *testing.T) {
	r := setupNeedsHumanRig(t)
	for _, tc := range []struct {
		name string
		id   string
		body string
		want int
	}{
		{"unknown action", r.cardID, `{"action":"approve"}`, http.StatusBadRequest},
		{"answer without input", r.cardID, `{"action":"answer","input":"  "}`, http.StatusBadRequest},
		{"invalid json", r.cardID, `{`, http.StatusBadRequest},
		{"unknown card", "ibx_nope", `{"action":"dismiss"}`, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rr := r.act(t, tc.id, tc.body); rr.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.want, rr.Body.String())
			}
		})
	}
	// A kind with no server-side action is pointed at its source.
	if err := inbox.Insert(context.Background(), r.f.db, newTestLogger(), inbox.Item{
		WorkspaceID: r.f.wsID, Kind: "failed_run", SourceID: "asg_failed", Title: "failed", Priority: "high",
	}); err != nil {
		t.Fatal(err)
	}
	var otherID string
	if err := r.f.db.QueryRow(`SELECT id FROM inbox_items WHERE kind = 'failed_run'`).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	if rr := r.act(t, otherID, `{"action":"dismiss"}`); rr.Code != http.StatusConflict {
		t.Fatalf("failed_run act status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
}

// The card B6 raises now offers the kind's three actions.
func TestCreateOutcomeInboxItem_OffersAnswerTakeOverDismiss(t *testing.T) {
	r := setupNeedsHumanRig(t)
	var actionsJSON string
	if err := r.f.db.QueryRow(`SELECT actions_json FROM inbox_items WHERE id = ?`, r.cardID).Scan(&actionsJSON); err != nil {
		t.Fatal(err)
	}
	var actions []inbox.Action
	if err := json.Unmarshal([]byte(actionsJSON), &actions); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, a := range actions {
		got[a.ID] = true
	}
	for _, want := range []string{inboxActAnswer, inboxActTakeOver, inboxActDismiss} {
		if !got[want] {
			t.Errorf("card actions %s lack %q", actionsJSON, want)
		}
	}
}

// The run that an answer resumes has the rights of the person who answered.
// Without them the agent was refused even its own comment on the issue.
func TestInboxAct_Answer_CarriesTheAnswerersAuthority(t *testing.T) {
	for _, role := range []string{"OWNER", "MEMBER"} {
		t.Run(role, func(t *testing.T) {
			r := setupNeedsHumanRig(t)
			user := r.f.userID
			if role == "MEMBER" {
				user = "answering-member"
				seedAnsweringMember(t, r, user, role)
				execOrFatal(t, r.f.db, `UPDATE inbox_items SET target_user_id=?, target_role=NULL WHERE id=?`, user, r.cardID)
			}
			rr := r.actAs(t, user, role, r.cardID, `{"action":"answer","input":"Use the staging bucket."}`)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d; %s", rr.Code, rr.Body)
			}
			var resp struct {
				Receipt inboxActReceipt `json:"receipt"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			var origin string
			if err := r.f.db.QueryRow(`SELECT COALESCE(chat_origin_id,'') FROM assignments WHERE id=?`, resp.Receipt.RunID).Scan(&origin); err != nil {
				t.Fatal(err)
			}
			a, err := runauthority.ValidateOrigin(t.Context(), r.f.db, origin, r.f.target, r.f.wsID)
			if err != nil || a.HumanAuthority == nil || a.HumanAuthority.UserID != user {
				t.Fatalf("the resumed run has origin %q: %+v %v", origin, a.HumanAuthority, err)
			}
			// Once that person's standing changes, the authority is gone.
			execOrFatal(t, r.f.db, `UPDATE workspace_members SET role='VIEWER' WHERE user_id=?`, user)
			if _, err := runauthority.ValidateOrigin(t.Context(), r.f.db, origin, r.f.target, r.f.wsID); !errors.Is(err, runauthority.ErrRequesterStale) {
				t.Fatalf("after the role changed: %v", err)
			}
		})
	}
}

func TestInboxAct_Answer_RefusesARoleThatMayNotDirectAnAgent(t *testing.T) {
	r := setupNeedsHumanRig(t)
	seedAnsweringMember(t, r, "answering-viewer", "VIEWER")
	execOrFatal(t, r.f.db, `UPDATE inbox_items SET target_user_id='answering-viewer', target_role=NULL WHERE id=?`, r.cardID)
	rr := r.actAs(t, "answering-viewer", "VIEWER", r.cardID, `{"action":"answer","input":"Delete it all."}`)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d; %s", rr.Code, rr.Body)
	}
	var n int
	if err := r.f.db.QueryRow(`SELECT COUNT(*) FROM mission_comments`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d comments were written, %v", n, err)
	}
	if state, _, _, _ := r.card(t); state == "resolved" {
		t.Error("the card was closed")
	}
}

func seedAnsweringMember(t *testing.T, r *needsHumanRig, user, role string) {
	t.Helper()
	execOrFatal(t, r.f.db, `INSERT INTO users(id,email,full_name) VALUES(?,?,'Answering Person')`, user, user+"@example.test")
	execOrFatal(t, r.f.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, "wm-"+user, r.f.wsID, user, role)
}

// Reopened work is corrected by what an authorised person said last, not by
// whoever happened to write the last comment.
func TestStartIssue_CorrectiveTaskTakesAnAuthorisedComment(t *testing.T) {
	f := setupMentionFixture(t)
	f.comment(t, "Paint it BRAVO")
	execOrFatal(t, f.db, `INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at) VALUES
		('late-agent',?,'agent',?,'AGENTTEXT','2999-01-01T00:00:00Z','2999-01-01T00:00:00Z'),('late-person',?,'user',?,'UNPROVENTEXT','2999-01-02T00:00:00Z','2999-01-02T00:00:00Z')`, f.missionID, f.author, f.missionID, f.userID)
	execOrFatal(t, f.db, `INSERT INTO mission_tasks(id,mission_id,title,status,task_order,depends_on,created_at,updated_at) VALUES('done',?,'Done','COMPLETED',1,'[]','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, f.missionID)
	execOrFatal(t, f.db, `UPDATE missions SET delegate_agent_id=? WHERE id=?`, f.author, f.missionID)
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.SetPathValue("crewId", f.crewID)
	req.SetPathValue("identifier", f.ident)
	rr := httptest.NewRecorder()
	f.issues.Start(rr, withWorkspaceUser(req, f.userID, f.wsID, "OWNER"))
	var task string
	if err := f.db.QueryRow(`SELECT COALESCE(description,'') FROM mission_tasks WHERE id<>'done'`).Scan(&task); err != nil {
		t.Fatalf("%v; %d %s", err, rr.Code, rr.Body)
	}
	if !strings.Contains(task, "BRAVO") || strings.Contains(task, "AGENTTEXT") || strings.Contains(task, "UNPROVENTEXT") {
		t.Errorf("corrective task = %q", task)
	}
}

// reopened finishes the fixture's work once and hands back a function that
// starts it again and returns what the corrective task says.
func reopened(t *testing.T, f *mentionFixture, previousStart string) func() string {
	t.Helper()
	execOrFatal(t, f.db, `INSERT INTO mission_tasks(id,mission_id,title,status,task_order,depends_on,created_at,updated_at) VALUES('done',?,'Done','COMPLETED',1,'[]',?,?)`, f.missionID, previousStart, previousStart)
	execOrFatal(t, f.db, `INSERT INTO issue_executions(id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,created_at,updated_at) VALUES('previous',?,1,1,'accepted',?,?,?)`, f.missionID, f.target, previousStart, previousStart)
	execOrFatal(t, f.db, `UPDATE missions SET delegate_agent_id=? WHERE id=?`, f.author, f.missionID)
	return func() string {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.SetPathValue("crewId", f.crewID)
		req.SetPathValue("identifier", f.ident)
		rr := httptest.NewRecorder()
		f.issues.Start(rr, withWorkspaceUser(req, f.userID, f.wsID, "OWNER"))
		var task string
		if err := f.db.QueryRow(`SELECT COALESCE(description,'') FROM mission_tasks WHERE id<>'done'`).Scan(&task); err != nil {
			t.Fatalf("%v; %d %s", err, rr.Code, rr.Body)
		}
		return task
	}
}

// What the reviewer asked for is the correction, not a comment written before.
func TestStartIssue_CorrectsWhatTheReviewAskedFor(t *testing.T) {
	f := setupMentionFixture(t)
	f.comment(t, "OLDREQUEST paint it blue")
	start := reopened(t, f, "2026-01-01T00:00:00Z")
	execOrFatal(t, f.db, `UPDATE missions SET status='REVIEW' WHERE id=?`, f.missionID)
	req := httptest.NewRequest(http.MethodPost, "/", jsonBody(map[string]string{"action": "request_changes", "comment": "REVIEWTEXT make the header red"}))
	req.SetPathValue("crewId", f.crewID)
	req.SetPathValue("identifier", f.ident)
	rr := httptest.NewRecorder()
	f.issues.Review(rr, withWorkspaceUser(req, f.userID, f.wsID, "OWNER"))
	if rr.Code != http.StatusOK {
		t.Fatalf("review: %d %s", rr.Code, rr.Body)
	}
	if task := start(); !strings.Contains(task, "Changes requested: REVIEWTEXT") || strings.Contains(task, "OLDREQUEST") {
		t.Errorf("corrective task = %q", task)
	}
}

// A request an earlier run already had is not carried out a second time.
func TestStartIssue_DoesNotRepeatAnEarlierRequest(t *testing.T) {
	f := setupMentionFixture(t)
	f.comment(t, "DELETE THE OLD ROWS")
	execOrFatal(t, f.db, `UPDATE mission_comments SET created_at='2026-01-01T00:00:00Z' WHERE mission_id=?`, f.missionID)
	start := reopened(t, f, "2026-01-02T00:00:00Z")
	if task := start(); strings.Contains(task, "DELETE THE OLD ROWS") {
		t.Errorf("corrective task = %q", task)
	}
}

// The run that had the request failed, so the request is still what to do.
func TestStartIssue_KeepsARequestWhoseRunFailed(t *testing.T) {
	for _, stage := range []string{"failed", "superseded"} {
		t.Run(stage, func(t *testing.T) {
			f := setupMentionFixture(t)
			f.comment(t, "DELETE THE OLD ROWS")
			execOrFatal(t, f.db, `UPDATE mission_comments SET created_at='2026-01-01T00:00:00Z' WHERE mission_id=?`, f.missionID)
			start := reopened(t, f, "2026-01-02T00:00:00Z")
			execOrFatal(t, f.db, `UPDATE issue_executions SET stage=? WHERE id='previous'`, stage)
			if task := start(); !strings.Contains(task, "DELETE THE OLD ROWS") {
				t.Errorf("corrective task = %q", task)
			}
		})
	}
}

// The worker failed, a person finished the work and closed the issue. Opening
// it again must not hand out the old request a second time.
func TestStartIssue_DoesNotRepeatWhatAPersonClosed(t *testing.T) {
	setDone := func(f *mentionFixture, bulk bool) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		if bulk {
			req := httptest.NewRequest(http.MethodPost, "/", jsonBody(map[string]any{"ids": []string{f.missionID}, "updates": map[string]any{"status": "DONE"}}))
			f.issues.BulkUpdate(rr, withWorkspaceUser(req, f.userID, f.wsID, "OWNER"))
			return rr
		}
		req := httptest.NewRequest(http.MethodPatch, "/", jsonBody(map[string]any{"status": "DONE"}))
		req.SetPathValue("crewId", f.crewID)
		req.SetPathValue("identifier", f.ident)
		f.issues.Update(rr, withWorkspaceUser(req, f.userID, f.wsID, "OWNER"))
		return rr
	}
	for _, tc := range []struct {
		name         string
		close, bulk  bool
		wantsRequest bool
	}{{"left open", false, false, true}, {"closed", true, false, false}, {"closed in bulk", true, true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupMentionFixture(t)
			f.comment(t, "DELETE THE OLD ROWS")
			execOrFatal(t, f.db, `UPDATE mission_comments SET created_at='2026-01-01T00:00:00Z' WHERE mission_id=?`, f.missionID)
			start := reopened(t, f, "2026-01-02T00:00:00Z")
			execOrFatal(t, f.db, `UPDATE issue_executions SET stage='failed' WHERE id='previous'`)
			execOrFatal(t, f.db, `UPDATE missions SET status='REVIEW' WHERE id=?`, f.missionID)
			if tc.close {
				if rr := setDone(f, tc.bulk); rr.Code != http.StatusOK {
					t.Fatalf("close: %d %s", rr.Code, rr.Body)
				}
				var status string
				if err := f.db.QueryRow(`SELECT status FROM missions WHERE id=?`, f.missionID).Scan(&status); err != nil || status != "DONE" {
					t.Fatalf("status = %q, %v", status, err)
				}
			}
			execOrFatal(t, f.db, `UPDATE missions SET status='TODO' WHERE id=?`, f.missionID)
			if task := start(); strings.Contains(task, "DELETE THE OLD ROWS") != tc.wantsRequest {
				t.Errorf("corrective task = %q", task)
			}
		})
	}
}

// A start whose tasks could not be reset used to report success and do nothing.
func TestStartIssue_AFailedResetIsNotASuccess(t *testing.T) {
	f := setupMentionFixture(t)
	execOrFatal(t, f.db, `INSERT INTO mission_tasks(id,mission_id,title,status,task_order,depends_on,created_at,updated_at) VALUES('broken',?,'Broken','FAILED',1,'[]','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, f.missionID)
	execOrFatal(t, f.db, `UPDATE missions SET delegate_agent_id=?, status='TODO' WHERE id=?`, f.author, f.missionID)
	execOrFatal(t, f.db, `CREATE TRIGGER no_reset BEFORE UPDATE OF status ON mission_tasks BEGIN SELECT RAISE(ABORT,'no reset'); END`)
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.SetPathValue("crewId", f.crewID)
	req.SetPathValue("identifier", f.ident)
	rr := httptest.NewRecorder()
	f.issues.Start(rr, withWorkspaceUser(req, f.userID, f.wsID, "OWNER"))
	var status string
	if err := f.db.QueryRow(`SELECT status FROM missions WHERE id=?`, f.missionID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if rr.Code != http.StatusInternalServerError || status != "TODO" {
		t.Errorf("%d, issue is %s: %s", rr.Code, status, rr.Body)
	}
}
