package api

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

// A document task has no time limit of its own. Long after the access token it
// was asked for with, and after a day on the host's clock, it still writes. A
// stop, signing out and every loss of access end it at once.
func TestCollaborationAgentTaskWorksWithoutATimeLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		query string
		ends  bool
	}{
		"nothing happens":          {``, false},
		"the session expires":      {``, false},
		"stopped":                  {`UPDATE work_attempts SET cancel_requested_at='2027-01-01T00:00:00Z' WHERE ?<>''`, true},
		"the run ended":            {`UPDATE work_attempts SET ended_at='2027-01-01T00:00:00Z' WHERE ?<>''`, true},
		"the server lost the run":  {`UPDATE work_attempts SET lease_expires_at='2027-01-01T00:00:00Z' WHERE ?<>''`, true},
		"signed out":               {`UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE user_id=?`, true},
		"the account is suspended": {`UPDATE users SET suspended_at='2027-01-01T00:00:00Z' WHERE id=?`, true},
		"the person left":          {`DELETE FROM workspace_members WHERE user_id=?`, true},
		"the agent lost its grant": {`DELETE FROM page_grants WHERE page_id='agent-shared-page' AND ?<>''`, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, source := originalSessionFixture(t)
			ends := time.Now().Add(3 * time.Second).UTC()
			source.ExpiresAt = ends.Format(time.RFC3339Nano)
			if name == "the session expires" {
				mustExec(t, f.rig.db, `UPDATE user_sessions SET expires_at=? WHERE id=?`, source.ExpiresAt, source.ID)
				if err := f.rig.db.QueryRow(`SELECT CAST(authority_revision AS TEXT) FROM users WHERE id=?`, source.UserID).Scan(&source.UserAuthorityRevision); err != nil {
					t.Fatal(err)
				}
			}
			x := newCollaborationAgentTestFixtureForPrincipal(t, f, source)
			store, err := newCollaborationAgentMandateStore(f.pages, true, x.fence, x.clock, collaborationAgentTaskLimit, 4)
			if err != nil {
				t.Fatal(err)
			}
			x.store = store
			_, d, h, _, _, a := collaborationRuntimeFixtureFor(t, x)
			var mandate string
			rt, err := newCollaborationAgentTaskRuntime(d, h, collaborationRuntimeEnvironment{}, func(_ context.Context, b collaborationAgentConfirmed) error {
				mandate = b.mandate
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			err = rt.Run(t.Context(), a, func() {
				if err := work.NewStore(f.rig.db).StartRunning(t.Context(), a.Item.ID, a.RunID, a.Generation, rt.Locator(a)); err != nil {
					t.Error(err)
				}
			})
			if !errors.Is(err, orchestrator.ErrPrivateRunUnqualified) || mandate == "" {
				t.Fatalf("run: %v %q", err, mandate)
			}
			var until string
			if err := f.rig.db.QueryRow(`SELECT expires_at FROM artifact_run_principals WHERE run_id=?`, a.RunID).Scan(&until); err != nil {
				t.Fatal(err)
			}
			if at, err := time.Parse(time.RFC3339Nano, until); err != nil || !at.Equal(artifactrun.NoEnd) {
				t.Errorf("the run's access ends at %s: %v", until, err)
			}
			time.Sleep(time.Until(ends) + 50*time.Millisecond)
			x.clock.advance(25 * time.Hour)
			if tc.query != "" {
				mustExec(t, f.rig.db, tc.query, f.a.HumanUserID)
			}
			f.a.RunID = a.RunID
			request := x.request()
			x.tx(t, func(tx *sql.Tx) {
				if _, err := x.store.Check(request, tx, mandate, x.key, "write"); (err != nil) != tc.ends {
					t.Errorf("write: %v", err)
				}
			})
		})
	}
}

// A task that waited a day for its agent still starts.
func TestCollaborationAgentTaskMayWait(t *testing.T) {
	f, source := originalSessionFixture(t)
	ends := time.Now().Add(2 * time.Second).UTC()
	source.ExpiresAt = ends.Format(time.RFC3339Nano)
	x := newCollaborationAgentTestFixtureForPrincipal(t, f, source)
	var err error
	if x.store, err = newCollaborationAgentMandateStore(f.pages, true, x.fence, x.clock, collaborationAgentTaskLimit, 4); err != nil {
		t.Fatal(err)
	}
	_, d, _, _, _, a := collaborationRuntimeFixtureFor(t, x)
	time.Sleep(time.Until(ends) + 50*time.Millisecond)
	x.clock.advance(25 * time.Hour)
	if got, err := d.Authorize(t.Context(), a); err != nil {
		t.Errorf("the waiting task may not start: %v %v", got, err)
	}
	mustExec(t, f.rig.db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE user_id=?`, f.a.HumanUserID)
	if _, err := d.Authorize(t.Context(), a); err == nil {
		t.Error("the task started after signing out")
	}
}

// Finished tasks, and those nobody can continue, give their room back at the
// next task. Those waiting or working keep it.
func TestCollaborationAgentTaskRoom(t *testing.T) {
	for state, over := range map[work.State]bool{
		work.StateQueued: false, work.StateRetryWait: false, work.StateStarting: false, work.StateRunning: false, work.StateWaiting: false,
		work.StateSucceeded: true, work.StateFailed: true, work.StateExpired: true, work.StateCancelled: true, work.StateNeedsReconciliation: true,
	} {
		for capacity, name := range map[int]string{1: "full", 4: "room left"} {
			t.Run(string(state)+" "+name, func(t *testing.T) {
				x := newCollaborationAgentTestFixture(t)
				var err error
				if x.store, err = newCollaborationAgentMandateStore(x.f.pages, true, x.fence, x.clock, collaborationAgentTaskLimit, capacity); err != nil {
					t.Fatal(err)
				}
				d, err := newCollaborationAgentTaskDispatcher(x.store)
				if err != nil {
					t.Fatal(err)
				}
				first, err := d.Produce(x.human, x.key, "task", x.f.a.MessageID, x.f.receipt)
				if err != nil {
					t.Fatal(err)
				}
				mustExec(t, x.f.rig.db, `UPDATE work_items SET state=? WHERE id=?`, string(state), first.WorkID)
				mustExec(t, x.f.rig.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,author_user_id) VALUES('second-message',?,?,'user','Go on',?)`, x.f.a.ChatID, x.f.a.AgentID, x.f.a.HumanUserID)
				if _, err = d.Produce(x.human, x.key, "task", "second-message", x.f.receipt); (err == nil) != (over || capacity > 1) {
					t.Errorf("the next task: %v", err)
				}
				if _, kept := d.entries[first.WorkID]; kept == over {
					t.Errorf("the first task is kept: %t", kept)
				}
			})
		}
	}
}

// A waiting task whose session has run out does not start, and does not hold
// its room for ever.
func TestCollaborationAgentTaskWaitsPastItsSession(t *testing.T) {
	f, source := originalSessionFixture(t)
	ends := time.Now().Add(2 * time.Second).UTC()
	source.ExpiresAt = ends.Format(time.RFC3339Nano)
	mustExec(t, f.rig.db, `UPDATE user_sessions SET expires_at=? WHERE id=?`, source.ExpiresAt, source.ID)
	if err := f.rig.db.QueryRow(`SELECT CAST(authority_revision AS TEXT) FROM users WHERE id=?`, source.UserID).Scan(&source.UserAuthorityRevision); err != nil {
		t.Fatal(err)
	}
	x := newCollaborationAgentTestFixtureForPrincipal(t, f, source)
	var err error
	if x.store, err = newCollaborationAgentMandateStore(f.pages, true, x.fence, x.clock, collaborationAgentTaskLimit, 4); err != nil {
		t.Fatal(err)
	}
	_, d, _, _, _, a := collaborationRuntimeFixtureFor(t, x)
	time.Sleep(time.Until(ends) + 50*time.Millisecond)
	if _, err := d.Authorize(t.Context(), a); err == nil {
		t.Fatal("the task started after its session had run out")
	}
	// What the dispatcher does with work it may not start.
	if err := work.NewStore(f.rig.db).Transition(t.Context(), work.TransitionRequest{WorkID: a.Item.ID, RunID: a.RunID, Generation: a.Generation, To: work.StateNeedsReconciliation, Reason: "authorization could not be checked at dispatch"}); err != nil {
		t.Fatal(err)
	}
	x.tx(t, func(tx *sql.Tx) {
		x.store.mu.Lock()
		defer x.store.mu.Unlock()
		x.store.makeRoomLocked(t.Context(), tx)
		if len(x.store.pending) != 0 {
			t.Error("the task still holds its room")
		}
	})
}
