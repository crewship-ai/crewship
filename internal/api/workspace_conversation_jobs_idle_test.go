package api

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// Another connection keeps the write lock for the whole pass, so a waiting job
// that writes, or merely opens a transaction, cannot finish.
func TestConversationJobsWaitWithoutTheWriteLock(t *testing.T) {
	h, s, c, u, worker, lead := conversationJobFixture(t)
	if err := s.AddAgent(t.Context(), c.WorkspaceID, u, c.ID, lead); err != nil {
		t.Fatal(err)
	}
	running := enqueueConversationJob(t, h, s, c, u, worker, "running")
	if err := h.ProcessConversationJobs(t.Context()); err != nil {
		t.Fatal(err)
	}
	held := enqueueConversationJob(t, h, s, c, u, lead, "held")
	execOrFatal(t, h.db, `UPDATE agents SET status='PENDING_REVIEW' WHERE id=?`, lead)
	h.orch = new(orchestrator.Orchestrator) // makes the pass consider the crew queue

	writer, err := h.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = h.ProcessConversationJobs(ctx)
	if _, rollbackErr := writer.ExecContext(context.Background(), "ROLLBACK"); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err != nil {
		t.Fatalf("a pass with nothing to do needed the write lock: %v", err)
	}

	// The same jobs still move as soon as there is something to do.
	h.orch = nil
	execOrFatal(t, h.db, `UPDATE agents SET status='IDLE' WHERE id=?`, lead)
	execOrFatal(t, h.db, `UPDATE assignments SET status='COMPLETED',result_summary='done' WHERE id=(SELECT assignment_id FROM workspace_conversation_agent_jobs WHERE id=?)`, running)
	if err := h.ProcessConversationJobs(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantCount(t, h.db, 1, `SELECT COUNT(*) FROM workspace_conversation_agent_jobs WHERE id=? AND state='completed'`, running)
	wantCount(t, h.db, 1, `SELECT COUNT(*) FROM workspace_conversation_agent_jobs WHERE id=? AND state='queued'`, held)
}

// More jobs than one pass looks at, none of which can move, all ahead of one
// that can. Every pass runs on a new handler, as after a restart.
func TestConversationJobsReachWorkBehindAFullBatch(t *testing.T) {
	for _, blocked := range []string{"held", "failing"} {
		t.Run(blocked, func(t *testing.T) {
			h, s, c, u, stuck, ready := conversationJobFixture(t)
			if err := s.AddAgent(t.Context(), c.WorkspaceID, u, c.ID, ready); err != nil {
				t.Fatal(err)
			}
			for i := range 210 {
				enqueueConversationJob(t, h, s, c, u, stuck, fmt.Sprintf("stuck-%d", i))
			}
			last := enqueueConversationJob(t, h, s, c, u, ready, "ready")
			execOrFatal(t, h.db, `UPDATE workspace_conversation_agent_jobs SET updated_at='2020-01-01T00:00:00.000Z' WHERE agent_id=?`, stuck)
			// Ahead of the clock, so the rotation cannot lean on time passing.
			execOrFatal(t, h.db, `UPDATE workspace_conversation_agent_jobs SET updated_at='2099-01-01T00:00:00.000Z' WHERE id=?`, last)
			if blocked == "held" {
				execOrFatal(t, h.db, `UPDATE agents SET status='PENDING_REVIEW' WHERE id=?`, stuck)
			} else {
				execOrFatal(t, h.db, `CREATE TRIGGER stuck_chat BEFORE INSERT ON chats WHEN NEW.agent_id='`+stuck+`' BEGIN SELECT RAISE(ABORT,'stuck'); END`)
			}
			for pass := range 3 {
				restarted := NewAssignmentHandler(h.db, nil, nil, "internal-test-token", newTestLogger())
				err := restarted.ProcessConversationJobs(t.Context())
				if (err != nil) != (blocked == "failing") {
					t.Fatalf("pass %d: %v", pass, err)
				}
			}
			wantCount(t, h.db, 1, `SELECT COUNT(*) FROM workspace_conversation_agent_jobs WHERE id=? AND state='queued'`, last)
			wantCount(t, h.db, 210, `SELECT COUNT(*) FROM workspace_conversation_agent_jobs WHERE agent_id=? AND state='pending'`, stuck)
		})
	}
}
