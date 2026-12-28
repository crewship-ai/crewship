package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/dispatch"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
)

// What a failed environment setup says, with an artificial marker in the
// command and another in its output.
const setupFailure = "postCreateCommand \"setup --key MARK-COMMAND\" exited with code 1: MARK-OUTPUT"

type setupFailsContainer struct{ verticalContainer }

func (setupFailsContainer) EnsureCrewRuntime(context.Context, provider.CrewConfig) (string, error) {
	return "", errors.New("provisioning crew c1 failed: " + setupFailure)
}

func noSetupText(t *testing.T, where, text string) {
	t.Helper()
	for _, mark := range []string{"MARK-", "postCreateCommand", "exited with code"} {
		if strings.Contains(text, mark) {
			t.Errorf("%s repeats the command or its output (%s): %s", where, mark, text)
		}
	}
}

// readWorkAsEveryRole checks the list and the detail, with its attempts and
// history, and returns the detail as a viewer gets it.
func readWorkAsEveryRole(t *testing.T, h *WorkItemsHandler, ws, id string) workItemDetailView {
	t.Helper()
	var viewer workItemDetailView
	for _, role := range []string{"VIEWER", "MEMBER", "MANAGER", "ADMIN"} {
		list := httptest.NewRecorder()
		h.List(list, workReq(t, http.MethodGet, "/work-items", "", "reader-"+role, ws, role))
		req := workReq(t, http.MethodGet, "/work-items/"+id, "", "reader-"+role, ws, role)
		req.SetPathValue("workItemId", id)
		get := httptest.NewRecorder()
		h.Get(get, req)
		if list.Code != 200 || get.Code != 200 || !strings.Contains(list.Body.String(), id) {
			t.Fatalf("%s: list %d, detail %d: %s", role, list.Code, get.Code, list.Body)
		}
		noSetupText(t, role+" list", list.Body.String())
		noSetupText(t, role+" detail", get.Body.String())
		if role == "VIEWER" {
			decodeJSON(t, get, &viewer)
		}
	}
	return viewer
}

func TestWorkReasonsFromBeforeAreServedAsFixedSentences(t *testing.T) {
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	id := seedWorkItem(t, db, seededWork{ID: "old-row", WorkspaceID: ws, State: "needs_reconciliation", Generation: 3, Attempts: 1})
	seedWorkAttempt(t, db, id, "old-run", 3)
	old := "webhook run failed before the agent started: start scheduled crew: " + setupFailure
	mustExec(t, db, `UPDATE work_items SET state_reason=? WHERE id=?`, old, id)
	mustExec(t, db, `UPDATE work_attempts SET start_reason=?, end_reason=?, ended_at=started_at WHERE work_id=?`, setupFailure, old, id)
	mustExec(t, db, `UPDATE work_events SET reason=? WHERE work_id=?`, old, id)

	h := NewWorkItemsHandler(db, quietLogger())
	got := readWorkAsEveryRole(t, h, ws, id)
	const want = "the run failed before the agent started: the crew did not start"
	if got.StateReason != want || got.Attempts[0].EndReason != want || got.Events[0].Reason != want ||
		got.Attempts[0].StartReason != work.ReasonNotShown {
		t.Fatalf("the kind of the failure is lost: %+v", got)
	}

	// The answer of an action is the same item.
	req := workReq(t, http.MethodPost, "/work-items/"+id+"/resolve",
		`{"state":"failed","generation":3,"runtime_stopped":true,"reason":"checked, MARK-NOTE"}`, user, ws, "MANAGER")
	req.SetPathValue("workItemId", id)
	rr := httptest.NewRecorder()
	h.Resolve(rr, req)
	if rr.Code != 200 {
		t.Fatalf("resolve: %d %s", rr.Code, rr.Body)
	}
	noSetupText(t, "resolve", rr.Body.String())
}

// A new attempt stores the fixed sentence from its first failure on, and the
// decision to try again stays what it was.
func TestWorkThatCannotStartStoresNoErrorText(t *testing.T) {
	for _, source := range []string{"schedule", "webhook"} {
		t.Run(source, func(t *testing.T) {
			rig := newVerticalRig(t)
			var logs lockedBuffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			rig.router.webhookHandler.container = setupFailsContainer{}
			rig.router.webhookHandler.logger = logger
			var id string
			if source == "schedule" {
				id = acceptScheduledInRig(t, rig).WorkID
			} else {
				id = rig.deliver(verticalBody).WorkID
			}
			stop, hint, err := rig.router.StartAgentWorkDispatcher(context.Background(), logger, nil, 4096, 2)
			if err != nil {
				t.Fatal(err)
			}
			rig.stopDispatcher = stop
			stored := func(when string) {
				for _, table := range []string{"work_items", "work_attempts", "work_events"} {
					noSetupText(t, when+" "+table, nativeTableText(t, rig.db, table))
				}
			}
			var it *work.Item
			retried := false
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if it, err = rig.store.Get(t.Context(), id); err != nil {
					t.Fatal(err)
				}
				if it.State == work.StateFailed {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("still %s after %d attempts", it.State, it.Attempts)
				}
				if it.State == work.StateRetryWait {
					if !retried {
						retried = true
						stored(fmt.Sprintf("after attempt %d", it.Attempts))
					}
					mustExec(t, rig.db, `UPDATE work_items SET eligible_at='2020-01-01T00:00:00.000Z' WHERE id=? AND state='retry_wait'`, id)
					hint(id)
				}
			}
			stop()
			if !retried || it.Attempts != work.MaxAttempts {
				t.Fatalf("the retries changed: retried %v, %d attempts", retried, it.Attempts)
			}
			stored("at the end")
			want := fmt.Sprintf("the run failed before the agent started: the crew did not start (no attempts left after %d)", work.MaxAttempts)
			got := readWorkAsEveryRole(t, NewWorkItemsHandler(rig.db, quietLogger()), rig.wsID, id)
			if got.StateReason != want || len(got.Attempts) != work.MaxAttempts {
				t.Fatalf("reason %q, %d attempts", got.StateReason, len(got.Attempts))
			}
			text := logs.text()
			noSetupText(t, "the server log", text)
			if !strings.Contains(text, id) || !strings.Contains(text, got.Attempts[0].RunID) || !strings.Contains(text, "the crew did not start") {
				t.Fatalf("the log does not name the work, the attempt and the kind:\n%s", text)
			}
		})
	}
}

func TestFailedSetupIsLoggedWithoutItsText(t *testing.T) {
	h := newJobsTestHandler(t)
	var logs lockedBuffer
	h.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	job := &ProvisionJob{CrewID: "crew-setup", Status: "running", StartedAt: time.Now(), Step: 4, Total: 6}
	h.jobs[job.CrewID] = job
	h.markJobFailed(job, "ws-setup", errors.New(setupFailure))
	noSetupText(t, "the server log", logs.text())
	if !strings.Contains(logs.text(), "crew_id=crew-setup") || !strings.Contains(logs.text(), "step=4") {
		t.Fatalf("the log does not say which crew and step: %s", logs.text())
	}
}

func TestARefusedStartIsToldByItsType(t *testing.T) {
	rt := &WebhookRuntime{}
	if err := fmt.Errorf("run: %w: %w", orchestrator.ErrExecRefused, errors.New("MARK")); !rt.NotCreated(err) || rt.Classify(dispatch.Assignment{}, err) != dispatch.OutcomeRetryable {
		t.Error("a refused start is not recognised")
	}
	// The dispatcher talks to the runtime that serves every kind of work.
	var served dispatch.Runtime = &agentWorkRuntime{}
	if told, ok := served.(interface{ NotCreated(error) bool }); !ok || !told.NotCreated(orchestrator.ErrExecRefused) {
		t.Error("the dispatcher is not told that nothing was created")
	}
	if err := fmt.Errorf("run: %w: MARK", provider.ErrExecNotStarted); !rt.NotCreated(err) || rt.Classify(dispatch.Assignment{}, err) != dispatch.OutcomeRetryable {
		t.Error("a process that never started is not recognised")
	}
	if err := error(&provider.ExecStartUnknownError{ExecID: "e1", Err: errors.New("cut off")}); rt.NotCreated(err) || rt.Classify(dispatch.Assignment{}, err) != dispatch.OutcomeUnclear {
		t.Error("an unknown start was taken for one that never happened")
	}
	if rt.NotCreated(errors.New(orchestrator.ErrExecRefused.Error())) {
		t.Error("the words alone were taken as proof")
	}
}
