package api

// Tests for dispatchQueuedFollowUpsForSession (issue_session_followups.go),
// the other half of B3's answer to "consumed at the next step boundary via
// the existing steering queue" (PRD-ISSUES-AND-ROUTINES-2026 §9.4/§17,
// #2339) — the half that replaced sessionBusyErrorFor's task-append after
// review on #2342 found it could never reach a RUNNING or freshly-PENDING
// winner.
//
// Initial terminal winners and pending deliveries are deterministic fixtures.
// Newly accepted follow-ups run through the real shared dispatcher, authorizer,
// AssignmentRuntime and durable projection before consumption is asserted.
// The fixture has no orchestrator, so each new attempt fails before process
// creation while retaining the production settlement and delivery lifecycle.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/dispatch"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/work"
)

// seedFollowUpFixture seeds one session with a TERMINAL "winner" run (the
// run whose completion is what frees the session's slot and triggers
// dispatchQueuedFollowUpsForSession in production) and n 'pending'
// deliveries behind it, each with its own real mission_comments row so the
// author-name join has something to find.
func seedFollowUpFixture(t *testing.T, f *mentionFixture, sessionID, winnerID, winnerStatus string, n int) []string {
	t.Helper()
	execOrFatal(t, f.db, `
		INSERT INTO issue_agent_sessions (id, workspace_id, mission_id, agent_id, state, last_consumed_seq, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'pending', 0, datetime('now'), datetime('now'))`,
		sessionID, f.wsID, f.missionID, f.target)
	execOrFatal(t, f.db, `
		INSERT INTO assignments (id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status, depth, created_at, mission_id, session_id)
		VALUES (?, ?, ?, ?, ?, 'winning run', ?, 1, datetime('now'), ?, ?)`,
		winnerID, f.wsID, f.missionID, f.target, f.target, winnerStatus, f.missionID, sessionID)

	var deliveryIDs []string
	for i := 0; i < n; i++ {
		commentID := fmt.Sprintf("cmt_fu_%s_%d", sessionID, i)
		deliveryID := fmt.Sprintf("mcm_fu_%s_%d", sessionID, i)
		body := fmt.Sprintf("follow-up comment number %d", i)
		execOrFatal(t, f.db, `
			INSERT INTO mission_comments (id, mission_id, author_type, author_id, body)
			VALUES (?, ?, 'user', ?, ?)`,
			commentID, f.missionID, f.userID, body)
		execOrFatal(t, f.db, `
			INSERT INTO mission_comment_mentions
			    (id, workspace_id, mission_id, comment_id, agent_id, position, state, dispatch_state, created_at)
			VALUES (?, ?, ?, ?, ?, ?, 'pending', 'queued', datetime('now'))`,
			deliveryID, f.wsID, f.missionID, commentID, f.target, i)
		deliveryIDs = append(deliveryIDs, deliveryID)
	}
	return deliveryIDs
}

// TestDispatchQueuedFollowUps_OneRunCarriesTheFollowUpText is test (a) from
// review: winner terminal (simulating "just finished"), one pending
// delivery behind it → exactly one new run for the session, the delivery
// claimed by it, and — the user-observable half — the new run's task
// actually contains the queued comment's text.
func TestDispatchQueuedFollowUps_OneRunCarriesTheFollowUpText(t *testing.T) {
	f := setupMentionFixture(t)
	ctx := context.Background()
	if err := ensureMissionChat(ctx, f.db, f.missionID, f.wsID, f.target, "Test issue"); err != nil {
		t.Fatalf("ensureMissionChat: %v", err)
	}

	deliveryIDs := seedFollowUpFixture(t, f, "sess_fu_a", "asg_fu_a_winner", "COMPLETED", 1)

	f.assign.dispatchQueuedFollowUpsForSession(ctx, "asg_fu_a_winner", f.wsID)
	drainMentionWork(t, f)

	newRunID := onlyNewRunForSession(t, f, "sess_fu_a", "asg_fu_a_winner")

	var task string
	if err := f.db.QueryRow(`SELECT task FROM assignments WHERE id = ?`, newRunID).Scan(&task); err != nil {
		t.Fatalf("read follow-up run's task: %v", err)
	}
	if !strings.Contains(task, "follow-up comment number 0") {
		t.Errorf("follow-up run's task does not contain the queued comment's text: %q", task)
	}

	// Canonical terminal projection consumes exactly the delivery this run
	// claimed; assert final state after the dispatcher drain.

	var state, claimedBy string
	if err := f.db.QueryRow(`SELECT state, COALESCE(claimed_by_run_id,'') FROM mission_comment_mentions WHERE id = ?`,
		deliveryIDs[0]).Scan(&state, &claimedBy); err != nil {
		t.Fatalf("read delivery: %v", err)
	}
	if state != "consumed" {
		t.Errorf("delivery state = %q, want consumed — B3's accept line (\"two consumed deliveries\") "+
			"holds transitively for a folded-in follow-up too, not just the direct-attach shape", state)
	}
	if claimedBy != newRunID {
		t.Errorf("delivery claimed_by_run_id = %q, want the follow-up run %q", claimedBy, newRunID)
	}
}

// TestDispatchQueuedFollowUps_TenFollowUpsProduceOneRun is test (b) from
// review: ten comments queued behind one winner → one follow-up run
// claiming all ten, not ten follow-up runs.
func TestDispatchQueuedFollowUps_TenFollowUpsProduceOneRun(t *testing.T) {
	f := setupMentionFixture(t)
	ctx := context.Background()
	if err := ensureMissionChat(ctx, f.db, f.missionID, f.wsID, f.target, "Test issue"); err != nil {
		t.Fatalf("ensureMissionChat: %v", err)
	}

	const n = 10
	deliveryIDs := seedFollowUpFixture(t, f, "sess_fu_b", "asg_fu_b_winner", "COMPLETED", n)

	f.assign.dispatchQueuedFollowUpsForSession(ctx, "asg_fu_b_winner", f.wsID)
	drainMentionWork(t, f)

	newRunID := onlyNewRunForSession(t, f, "sess_fu_b", "asg_fu_b_winner")

	var task string
	if err := f.db.QueryRow(`SELECT task FROM assignments WHERE id = ?`, newRunID).Scan(&task); err != nil {
		t.Fatalf("read follow-up run's task: %v", err)
	}
	for i := 0; i < n; i++ {
		want := fmt.Sprintf("follow-up comment number %d", i)
		if !strings.Contains(task, want) {
			t.Errorf("follow-up run's task is missing comment %d's text", i)
		}
	}

	// Both execution settlement and domain projection completed in the
	// drain, so all ten claimed deliveries must now be consumed.

	var consumed int
	if err := f.db.QueryRow(
		`SELECT COUNT(*) FROM mission_comment_mentions WHERE state = 'consumed' AND claimed_by_run_id = ?`,
		newRunID).Scan(&consumed); err != nil {
		t.Fatalf("count consumed deliveries: %v", err)
	}
	if consumed != n {
		t.Fatalf("deliveries consumed via the one follow-up run = %d, want %d", consumed, n)
	}
	_ = deliveryIDs
}

// TestDispatchQueuedFollowUps_FailedDispatchLeavesDeliveriesPending is test
// (c) from review: the follow-up dispatch itself is refused (here: the
// "winner" is left RUNNING, so idx_assignments_one_active_per_session
// refuses the follow-up dispatch too — a real shape, not a synthetic one:
// another mention can race in and take the slot between a run's completion
// UPDATE and this call). No new run, and the deliveries stay 'pending' —
// never marked consumed for a comment nothing has read.
func TestDispatchQueuedFollowUps_FailedDispatchLeavesDeliveriesPending(t *testing.T) {
	f := setupMentionFixture(t)
	ctx := context.Background()
	if err := ensureMissionChat(ctx, f.db, f.missionID, f.wsID, f.target, "Test issue"); err != nil {
		t.Fatalf("ensureMissionChat: %v", err)
	}

	// RUNNING, not COMPLETED: the slot is NOT actually free, so the
	// follow-up dispatch this call attempts collides with the exclusivity
	// index exactly like a fresh mention would.
	deliveryIDs := seedFollowUpFixture(t, f, "sess_fu_c", "asg_fu_c_winner", "RUNNING", 2)

	f.assign.dispatchQueuedFollowUpsForSession(ctx, "asg_fu_c_winner", f.wsID)
	f.assign.WaitDispatches()

	var total int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM assignments WHERE session_id = 'sess_fu_c'`).Scan(&total); err != nil {
		t.Fatalf("count assignments: %v", err)
	}
	if total != 1 {
		t.Fatalf("assignments for the session = %d, want 1 (the still-running winner only — no follow-up run)", total)
	}

	for _, id := range deliveryIDs {
		var state, claimedBy string
		if err := f.db.QueryRow(`SELECT state, COALESCE(claimed_by_run_id,'') FROM mission_comment_mentions WHERE id = ?`,
			id).Scan(&state, &claimedBy); err != nil {
			t.Fatalf("read delivery %s: %v", id, err)
		}
		if state != "pending" {
			t.Errorf("delivery %s state = %q, want pending (nothing consumed it)", id, state)
		}
		if claimedBy != "" {
			t.Errorf("delivery %s claimed_by_run_id = %q, want empty", id, claimedBy)
		}
	}
}

// TestDispatchQueuedFollowUps_OversizedDigestLeavesTheOverflowPending is a
// regression test for a review finding on #2342: an earlier revision
// claimed and later marked 'consumed' EVERY pending delivery regardless of
// whether its comment text actually fit in the follow-up run's brief.
// mentionTaskBrief clips CommentBody to mentionTaskMaxBody (4000 runes) as
// ONE unit, so a big enough burst of queued comments silently lost its
// tail to that clip while dispatchQueuedFollowUpsForSession still recorded
// every one of them as read.
//
// Three comments at ~1800 runes each (~5400 total, comfortably over the
// 4000 budget once the header is subtracted) force an overflow: the first
// two fit, the third does not — on the FIRST fold. The shared dispatcher
// settles that follow-up and its projection accepts the overflow automatically.
// Draining the queue exercises this self-draining chain without manually
// manufacturing a second dispatch round.

func TestDispatchQueuedFollowUps_OversizedDigestLeavesTheOverflowPending(t *testing.T) {
	f := setupMentionFixture(t)
	ctx := context.Background()
	if err := ensureMissionChat(ctx, f.db, f.missionID, f.wsID, f.target, "Test issue"); err != nil {
		t.Fatalf("ensureMissionChat: %v", err)
	}

	const sessionID = "sess_fu_overflow"
	const winnerID = "asg_fu_overflow_winner"
	execOrFatal(t, f.db, `
		INSERT INTO issue_agent_sessions (id, workspace_id, mission_id, agent_id, state, last_consumed_seq, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'pending', 0, datetime('now'), datetime('now'))`,
		sessionID, f.wsID, f.missionID, f.target)
	execOrFatal(t, f.db, `
		INSERT INTO assignments (id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status, depth, created_at, mission_id, session_id)
		VALUES (?, ?, ?, ?, ?, 'winning run', 'COMPLETED', 1, datetime('now'), ?, ?)`,
		winnerID, f.wsID, f.missionID, f.target, f.target, f.missionID, sessionID)

	const n = 3
	bigBody := strings.Repeat("x", 1800)
	deliveryIDs := make([]string, n)
	for i := 0; i < n; i++ {
		commentID := fmt.Sprintf("cmt_fu_overflow_%d", i)
		deliveryID := fmt.Sprintf("mcm_fu_overflow_%d", i)
		execOrFatal(t, f.db, `
			INSERT INTO mission_comments (id, mission_id, author_type, author_id, body)
			VALUES (?, ?, 'user', ?, ?)`,
			commentID, f.missionID, f.userID, fmt.Sprintf("%s (comment %d)", bigBody, i))
		execOrFatal(t, f.db, `
			INSERT INTO mission_comment_mentions
			    (id, workspace_id, mission_id, comment_id, agent_id, position, state, dispatch_state, created_at)
			VALUES (?, ?, ?, ?, ?, ?, 'pending', 'queued', datetime('now'))`,
			deliveryID, f.wsID, f.missionID, commentID, f.target, i)
		deliveryIDs[i] = deliveryID
	}

	f.assign.dispatchQueuedFollowUpsForSession(ctx, winnerID, f.wsID)
	drainMentionWork(t, f)

	// The overflow forced at least a SECOND follow-up run to exist for the
	// session — one digest could not carry all three comments — proving
	// the bound actually bit rather than silently widening to fit
	// everything.
	rows, err := f.db.Query(`SELECT id, task FROM assignments WHERE session_id = ? AND id != ?`, sessionID, winnerID)
	if err != nil {
		t.Fatalf("query follow-up runs: %v", err)
	}
	defer rows.Close()
	var tasks []string
	for rows.Next() {
		var id, task string
		if err := rows.Scan(&id, &task); err != nil {
			t.Fatalf("scan: %v", err)
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(tasks) < 2 {
		t.Fatalf("follow-up runs for the session = %d, want at least 2 — one digest cannot fit all three "+
			"~1800-rune comments under mentionTaskMaxBody, so the overflow must have forced a second run", len(tasks))
	}
	allTasks := strings.Join(tasks, "\n---\n")
	if !strings.Contains(allTasks, "(comment 0)") {
		t.Error("no follow-up run's task contains the first queued comment")
	}
	if !strings.Contains(allTasks, "(comment 2)") {
		t.Error("no follow-up run's task contains the last queued comment — the self-draining chain should " +
			"have picked it up in a later fold")
	}

	// Every delivery ends up 'consumed' — the self-draining chain (each
	// follow-up run's own completion re-triggers dispatchQueuedFollowUpsForSession)
	// keeps folding the backlog in until nothing is left pending, all within
	// the shared dispatcher drain above.
	for _, id := range deliveryIDs {
		var state string
		if err := f.db.QueryRow(`SELECT state FROM mission_comment_mentions WHERE id = ?`, id).Scan(&state); err != nil {
			t.Fatalf("read delivery %s: %v", id, err)
		}
		if state != "consumed" {
			t.Errorf("delivery %s state = %q, want consumed (the self-draining chain should have folded it "+
				"into one of the follow-up runs above)", id, state)
		}
	}
}

// onlyNewRunForSession asserts exactly one assignment exists for sessionID
// besides excludeID (the seeded "winner") and returns its id.
//
// Callers read this AFTER draining the shared dispatcher, so the count is final, not
// eventual: every run the fold dispatched has finished and its own
// re-entry into dispatchQueuedFollowUpsForSession has run to completion
// under followUpMu. More than one row therefore means the fold selected
// the same pending batch twice — the guard 6d8ef23b3 added for #2437 — and
// never "the runner was slow".
func onlyNewRunForSession(t *testing.T, f *mentionFixture, sessionID, excludeID string) string {
	t.Helper()
	rows, err := f.db.Query(`SELECT id FROM assignments WHERE session_id = ? AND id != ?`, sessionID, excludeID)
	if err != nil {
		t.Fatalf("query new runs for session: %v", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("new runs for session %s = %d (%v), want exactly 1 — the shared dispatcher and projection are drained, "+
			"so this is not load: the fold selected the same pending batch twice (followUpMu, #2437)", sessionID, len(ids), ids)
	}
	return ids[0]
}

// Concurrent completion callbacks must not select the same pending batch,
// even when the dispatched run immediately fails in the fixture executor.
func TestDispatchQueuedFollowUps_ConcurrentCallbacksDispatchOnce(t *testing.T) {
	f := setupMentionFixture(t)
	ctx := context.Background()
	if err := ensureMissionChat(ctx, f.db, f.missionID, f.wsID, f.target, "Test issue"); err != nil {
		t.Fatal(err)
	}
	seedFollowUpFixture(t, f, "sess_concurrent", "asg_concurrent_winner", "COMPLETED", 2)
	start := make(chan struct{})
	var callers sync.WaitGroup
	for range 20 {
		callers.Add(1)
		go func() {
			defer callers.Done()
			<-start
			f.assign.dispatchQueuedFollowUpsForSession(ctx, "asg_concurrent_winner", f.wsID)
		}()
	}
	close(start)
	callers.Wait()
	drainMentionWork(t, f)
	onlyNewRunForSession(t, f, "sess_concurrent", "asg_concurrent_winner")
}

// drainMentionWork executes accepted work through the shared dispatcher and
// canonical projection. With no orchestrator this fixture authoritatively
// fails each run before process creation; projection still consumes the exact
// deliveries carried by its brief and accepts any overflow follow-up.
func drainMentionWork(t *testing.T, f *mentionFixture) {
	t.Helper()
	f.assign.WaitDispatches()
	writer := journal.NewWriter(f.db, quietLogger(), journal.WriterOptions{FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	f.assign.SetJournal(writer)
	internal := NewInternalHandler(f.db, "token", quietLogger())
	internal.SetJournal(writer)
	resolver := &outcomeProjectionResolver{handler: internal}
	base := NewWebhookRuntime(NewWebhookHandler(f.db, quietLogger(), resolver, nil, nil, nil, nil))
	runtime := &agentWorkRuntime{WebhookRuntime: base, assignment: &AssignmentRuntime{base: base, h: f.assign}}
	d := dispatch.New(work.NewStore(f.db), runtime, assignmentWorkAuthorizer{h: f.assign}, dispatch.Config{Owner: "mention-fixture", Limits: work.SerialAgentLimits(), Kinds: []work.Kind{{Source: work.SourceAssignment, DomainKind: work.DomainAssignment}}}, quietLogger())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		worked, err := d.RunOne(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = runtime.FlushRunOutcomes(ctx); err != nil {
			t.Fatal(err)
		}
		if !worked {
			break
		}
	}
	var pending int
	if err := f.db.QueryRow(`SELECT count(*) FROM work_items WHERE source='assignment' AND state NOT IN ('succeeded','failed','cancelled','expired')`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("dispatcher did not drain accepted work: pending=%d err=%v", pending, err)
	}
}

// A stop also ends the mentions that waited behind the stopped run. Only a
// comment written after it is a new request.
func TestDispatchQueuedFollowUps_StoppedIssueStartsNothing(t *testing.T) {
	for _, tc := range []struct {
		status string
		late   bool // the last comment was written after the issue was closed
		runs   string
	}{
		{"CANCELLED", false, ""},
		{"DUPLICATE", false, ""},
		{"CANCELLED", true, "follow-up comment number 2"},
		{"IN_PROGRESS", false, "follow-up comment number 0"},
	} {
		t.Run(fmt.Sprintf("%s late=%v", tc.status, tc.late), func(t *testing.T) {
			f := setupMentionFixture(t)
			ctx := t.Context()
			if err := ensureMissionChat(ctx, f.db, f.missionID, f.wsID, f.target, "Test issue"); err != nil {
				t.Fatal(err)
			}
			ids := seedFollowUpFixture(t, f, "sess_stop", "asg_stop_winner", "CANCELLED", 3)
			execOrFatal(t, f.db, `UPDATE mission_comments SET created_at='2026-01-01T10:00:00Z' WHERE mission_id=?`, f.missionID)
			execOrFatal(t, f.db, `UPDATE missions SET status=?1, completed_at=CASE WHEN ?1='IN_PROGRESS' THEN NULL ELSE '2026-01-01T11:00:00Z' END WHERE id=?2`, tc.status, f.missionID)
			if tc.late {
				execOrFatal(t, f.db, `UPDATE mission_comments SET created_at='2026-01-01T12:00:00Z' WHERE id='cmt_fu_sess_stop_2'`)
			}

			if err := f.assign.dispatchQueuedFollowUpsForSession(ctx, "asg_stop_winner", f.wsID); err != nil {
				t.Fatal(err)
			}
			drainMentionWork(t, f)

			if tc.runs == "" {
				var runs int
				if err := f.db.QueryRow(`SELECT COUNT(*) FROM assignments WHERE session_id='sess_stop' AND id<>'asg_stop_winner'`).Scan(&runs); err != nil || runs != 0 {
					t.Errorf("%d new runs on a closed issue (%v), want none", runs, err)
				}
			} else {
				var task string
				if err := f.db.QueryRow(`SELECT task FROM assignments WHERE id=?`, onlyNewRunForSession(t, f, "sess_stop", "asg_stop_winner")).Scan(&task); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(task, tc.runs) || (tc.late && strings.Contains(task, "follow-up comment number 0")) {
					t.Errorf("the new run was given %q", task)
				}
			}
			refused := 0
			for _, id := range ids {
				var state, detail string
				if err := f.db.QueryRow(`SELECT state||'/'||dispatch_state, COALESCE(dispatch_detail,'') FROM mission_comment_mentions WHERE id=?`, id).Scan(&state, &detail); err != nil {
					t.Fatal(err)
				}
				if state == "failed/refused" && strings.Contains(detail, "cancelled or closed as a duplicate") {
					refused++
				}
			}
			want, notices := 3, 1
			if tc.status == "IN_PROGRESS" {
				want, notices = 0, 0
			} else if tc.late {
				want = 2
			}
			var told int
			if err := f.db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE target_user_id=? AND source_id LIKE 'mention_followup_refused_%'`, f.userID).Scan(&told); err != nil {
				t.Fatal(err)
			}
			if refused != want || told != notices {
				t.Errorf("%d mentions closed, %d notices; want %d and %d", refused, told, want, notices)
			}
		})
	}
}
