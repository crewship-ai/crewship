package api

import (
	"context"
	"sort"
	"time"
)

// craftNativeAgentRoom is how many documents agents may hold at once.
const craftNativeAgentRoom = 128

// craftNativeAgentEntryFinished reports whether the work of a registered entry
// has ended for certain, and when it began. Anything unclear counts as unfinished: a
// task waiting, at work or with an unknown end, and one whose end has not been
// written to its run yet.
func craftNativeAgentEntryFinished(ctx context.Context, q pageAuthQueryer, e *craftNativeAgentEntry) (string, bool) {
	var began string
	var finished bool
	if e.chat != nil {
		err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM journal_entries WHERE workspace_id=? AND agent_id=? AND trace_id=? AND entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop'))`, e.grant.Scope.WorkspaceID, e.grant.AgentID, e.attempt.runID).Scan(&finished)
		return "", err == nil && finished
	}
	err := q.QueryRowContext(ctx, `SELECT w.created_at, w.state IN ('succeeded','failed','expired','cancelled')
 AND NOT EXISTS(SELECT 1 FROM work_attempts a WHERE a.work_id=w.id AND (a.ended_at IS NULL OR a.run_result_json IS NOT NULL AND a.run_status<>'' AND a.run_projected_at IS NULL)) FROM work_items w WHERE w.id=?`, e.workID).Scan(&began, &finished)
	return began, err == nil && finished
}

// makeTaskRoomLocked forgets the oldest finished tasks when agents hold as many
// documents as they may, so that only work in progress can use up the room. A
// finished task is otherwise kept for its person to read. The caller holds m.mu
// and reads through its own transaction.
func (m *craftNativeAgentManager) makeTaskRoomLocked(ctx context.Context, q pageAuthQueryer) {
	if len(m.entries) < craftNativeAgentRoom {
		return
	}
	type finished struct {
		began string
		e     *craftNativeAgentEntry
	}
	var done []finished
	for _, e := range m.entries {
		if e.chat == nil {
			if began, ok := craftNativeAgentEntryFinished(ctx, q, e); ok {
				done = append(done, finished{began, e})
			}
		}
	}
	sort.Slice(done, func(i, j int) bool { return done[i].began < done[j].began })
	for _, d := range done {
		if len(m.entries) < craftNativeAgentRoom {
			return
		}
		if !d.e.callMu.TryLock() { // in the middle of a call
			continue
		}
		d.e.callMu.Unlock()
		d.e.closed = true
		delete(m.entries, d.e.workID)
		if m.runs[d.e.attempt.runID] == d.e {
			delete(m.runs, d.e.attempt.runID)
		}
	}
}

// finishedChatRuns are the registered chat runs that have ended. It reads the
// database, so the caller must not hold m.mu.
func (m *craftNativeAgentManager) finishedChatRuns(ctx context.Context) map[*craftNativeAgentEntry]bool {
	var old []*craftNativeAgentEntry
	m.mu.Lock()
	for _, e := range m.entries {
		if e.chat != nil && !e.closed && time.Since(e.chat.created) > craftNativeChatRunCheckAge {
			old = append(old, e)
		}
	}
	m.mu.Unlock()
	done := make(map[*craftNativeAgentEntry]bool, len(old))
	for _, e := range old {
		if _, ok := craftNativeAgentEntryFinished(ctx, m.human.pages.db, e); ok {
			done[e] = true
		}
	}
	return done
}
