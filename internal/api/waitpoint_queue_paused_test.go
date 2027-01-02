package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatentities"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/quiesce"
)

func setHold(t *testing.T, key string) {
	t.Helper()
	previous := quiesce.DefaultHolds().List()
	t.Cleanup(func() { quiesce.DefaultHolds().Replace(previous) })
	var holds []quiesce.Hold
	if key != "" {
		holds = []quiesce.Hold{{Key: key, Reason: "a private reason", Detail: "set by somebody"}}
	}
	quiesce.DefaultHolds().Replace(holds)
}

// Whoever approves learns that the run has to wait, and nothing else about the
// hold. Only a parked run waits: one that is not parked goes on.
func TestApproveWaitpointSaysThatTheRunWaitsForTheQueue(t *testing.T) {
	const waiting, running = "waiting", "running"
	for _, tc := range []struct {
		hold, run, want string
	}{
		{"", running, ""},
		{"", waiting, ""},
		{quiesce.HoldQueue, waiting, "true"},
		{quiesce.HoldAll, waiting, "true"},
		{quiesce.HoldRoutines, waiting, ""},
		{quiesce.HoldQueue, running, ""},
		{quiesce.HoldQueue, "", ""},
	} {
		for _, role := range []string{"MANAGER", "ADMIN", "OWNER"} {
			for _, approved := range []bool{true, false} {
				t.Run(fmt.Sprintf("hold=%s run=%s %s %t", tc.hold, tc.run, role, approved), func(t *testing.T) {
					h, userID, wsID := newPipelineHandlerForCRUDTest(t)
					h.SetRunStore(pipeline.NewRunStore(h.db))
					execOrFatal(t, h.db, `UPDATE workspace_members SET role=? WHERE workspace_id=? AND user_id=?`, role, wsID, userID)
					_, tok := seedPendingWaitpoint(t, h, wsID)
					if tc.run != "" {
						seedPipelineWithVersions(t, h, wsID, "p-hold", "held", 1)
						execOrFatal(t, h.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,current_step_id) VALUES('run-b14',?,'p-hold','held',?,'2026-10-16T08:00:00Z','gate')`, wsID, tc.run)
					}
					setHold(t, tc.hold)
					req := httptest.NewRequest("POST", "/x", strings.NewReader(fmt.Sprintf(`{"approved":%t}`, approved)))
					req.SetPathValue("token", tok)
					rr := httptest.NewRecorder()
					h.ApproveWaitpoint(rr, withWorkspaceUser(req, userID, wsID, role))
					if rr.Code != 200 {
						t.Fatalf("status %d: %s", rr.Code, rr.Body)
					}
					var got map[string]json.RawMessage
					if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
						t.Fatal(err)
					}
					waits := tc.want
					if !approved {
						waits = "" // a rejected run waits for nothing
					}
					if string(got["queue_paused"]) != waits {
						t.Fatalf("queue_paused = %q, want %q: %s", got["queue_paused"], waits, rr.Body)
					}
					for key := range got {
						if key != "ok" && key != "approved" && key != "queue_paused" {
							t.Fatalf("unexpected field %q: %s", key, rr.Body)
						}
					}
					want := "approved"
					if !approved {
						want = "denied"
					}
					if status, _ := waitpointRow(t, h, tok); status != want {
						t.Fatalf("the decision was stored as %q, want %q", status, want)
					}
				})
			}
		}
	}
}

// A refused decision says nothing about the queue.
func TestRefusedWaitpointDecisionDoesNotMentionTheQueue(t *testing.T) {
	h, userID, wsID := newPipelineHandlerForCRUDTest(t)
	_, tok := seedPendingWaitpoint(t, h, wsID)
	setHold(t, quiesce.HoldQueue)
	req := httptest.NewRequest("POST", "/x", strings.NewReader(`{"approved":true}`))
	req.SetPathValue("token", tok)
	rr := httptest.NewRecorder()
	h.ApproveWaitpoint(rr, withWorkspaceUser(req, userID, wsID, "MEMBER"))
	if rr.Code != 403 || strings.Contains(rr.Body.String(), "queue") {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
}

// The chat card's body has a fixed shape, so the chat says it in a header.
func TestChatDecisionAnswerSaysThatTheRunWaitsForTheQueue(t *testing.T) {
	for _, tc := range []struct{ hold, run, action, want string }{
		{"", "waiting", "approve", ""}, {quiesce.HoldQueue, "waiting", "approve", "true"}, {quiesce.HoldQueue, "running", "approve", ""}, {quiesce.HoldQueue, "waiting", "reject", ""},
	} {
		t.Run(tc.hold+" "+tc.run+" "+tc.action, func(t *testing.T) {
			d := newWaitpointCardRig(t, nil)
			d.r.PipelinesHandler.SetRunStore(pipeline.NewRunStore(d.f.h.db))
			execOrFatal(t, d.f.h.db, `UPDATE pipeline_runs SET status=? WHERE id='card-pipeline-run'`, tc.run)
			version := d.read(t).Decision.Source.Version
			setHold(t, tc.hold)
			raw, _ := json.Marshal(chatentities.DecisionAnswer{SourceID: d.id, ExpectedVersion: version, Action: tc.action, Values: map[string]json.RawMessage{}})
			req := httptest.NewRequest("POST", "/", bytes.NewReader(raw))
			req.Header.Set("Idempotency-Key", "hold-key")
			req.SetPathValue("chatId", d.f.chat)
			req.SetPathValue("sourceType", "waitpoint")
			req.SetPathValue("sourceId", d.id)
			rr := httptest.NewRecorder()
			d.r.chatDecisionAnswer(rr, withWorkspaceUser(req, d.f.user, d.f.workspace, "OWNER"))
			if rr.Code != 200 {
				t.Fatalf("status %d: %s", rr.Code, rr.Body)
			}
			if got := rr.Header().Get("X-Crewship-Queue-Paused"); got != tc.want {
				t.Fatalf("header %q, want %q", got, tc.want)
			}
			if strings.Contains(rr.Body.String(), "queue_paused") {
				t.Fatalf("the card's shape changed: %s", rr.Body)
			}
		})
	}
}

// An answer in the Inbox starts work that waits for the queue too.
func TestInboxAnswerSaysThatTheAgentWaitsForTheQueue(t *testing.T) {
	for _, tc := range []struct {
		hold, body string
		want       bool
	}{
		{"", `{"action":"answer","input":"x"}`, false},
		{quiesce.HoldQueue, `{"action":"answer","input":"x"}`, true},
		{quiesce.HoldAll, `{"action":"answer","input":"x"}`, true},
		{quiesce.HoldRoutines, `{"action":"answer","input":"x"}`, false},
		{quiesce.HoldQueue, `{"action":"dismiss"}`, false},
	} {
		t.Run(tc.hold+" "+tc.body, func(t *testing.T) {
			r := setupNeedsHumanRig(t)
			setHold(t, tc.hold)
			rr := r.act(t, r.cardID, tc.body)
			if rr.Code != 200 {
				t.Fatalf("status %d: %s", rr.Code, rr.Body)
			}
			if got := strings.Contains(rr.Body.String(), `"queue_paused":true`); got != tc.want || strings.Contains(rr.Body.String(), `"queue_paused":false`) {
				t.Fatalf("says that it waits = %t, want %t: %s", got, tc.want, rr.Body)
			}
		})
	}
}

// An answer behind a run in progress names that run. What that run waits for
// says nothing about the answer.
func TestInboxAnswerBehindARunDoesNotSpeakOfTheQueue(t *testing.T) {
	r := setupNeedsHumanRig(t)
	seedSessionAssignment(t, r.f, "asg_busy", r.sessionID, "PENDING")
	setHold(t, quiesce.HoldQueue)
	rr := r.act(t, r.cardID, `{"action":"answer","input":"x"}`)
	var got struct {
		Receipt inboxActReceipt `json:"receipt"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || rr.Code != 200 {
		t.Fatalf("status %d, %v: %s", rr.Code, err, rr.Body)
	}
	if got.Receipt.DispatchState != mentionDispatchQueued || got.Receipt.RunID != "asg_busy" {
		t.Fatalf("the answer is not behind the busy run: %+v", got.Receipt)
	}
	if strings.Contains(rr.Body.String(), "queue_paused") {
		t.Fatalf("speaks of the queue: %s", rr.Body)
	}
}
