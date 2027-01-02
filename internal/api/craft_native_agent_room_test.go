package api

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Finished tasks make room for the next one; a task still waiting, at work or
// with an unknown end never does, and neither does one whose end is not in its
// run yet.
func TestCraftTaskAfterManyFinishedOnes(t *testing.T) {
	for name, tc := range map[string]struct {
		state   string
		pending bool
		starts  bool
	}{
		"finished":            {"succeeded", false, true},
		"failed":              {"failed", false, true},
		"cancelled":           {"cancelled", false, true},
		"waiting":             {"queued", false, false},
		"at work":             {"running", false, false},
		"end unknown":         {"needs_reconciliation", false, false},
		"end not written yet": {"succeeded", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, m, human := nativeAgentAdmissionFixture(t)
			input := craftNativeAgentTaskRequest{f.a.ChatID, f.a.MessageID, true, craftNativeAgentModeApply}
			stamp := time.Now().Add(-48 * time.Hour)
			m.mu.Lock()
			for i := range 128 {
				id, run := fmt.Sprintf("old-task-%03d", i), fmt.Sprintf("old-run-%03d", i)
				at := tsformat.Format(stamp.Add(time.Duration(i) * time.Minute))
				state := tc.state
				mustExec(t, f.rig.db, `INSERT INTO work_items(id,workspace_id,source,source_ref,domain_kind,domain_id,agent_id,crew_id,session_id,class,state,generation,attempts,authorized_by_user_id,authorized_scope,input_json,input_sha256,eligible_at,created_at,updated_at) VALUES(?,?,'chat',?,?,'native-agent-page',?,?,?,'chat',?,1,1,?,'pages:write','{}','x',?,?,?)`, id, f.a.WorkspaceID, id, craftNativeAgentDomain, f.a.AgentID, f.a.CrewID, id, state, f.a.HumanUserID, at, at, at)
				mustExec(t, f.rig.db, `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at) VALUES(?,?,1,1,'fixture',?,?,?)`, run, id, at, at, at)
				if tc.starts || tc.pending {
					mustExec(t, f.rig.db, `UPDATE work_attempts SET ended_at=? WHERE run_id=?`, at, run)
				}
				if tc.pending {
					mustExec(t, f.rig.db, `UPDATE work_attempts SET run_result_json='{}',run_status='COMPLETED' WHERE run_id=?`, run)
				}
				e := &craftNativeAgentEntry{workID: id, seal: m.seal}
				e.attempt.runID = run
				m.entries[id], m.runs[run] = e, e
			}
			m.mu.Unlock()
			accepted, err := m.produceTask(human, "@native-agent-page", input)
			if !tc.starts {
				if !errors.Is(err, errCraftNativeAgentDenied) || craftNativeAgentRefusalReason(err) != craftNativeAgentReasonCapacity || len(m.entries) != 128 || len(m.runs) != 128 {
					t.Fatalf("%v with %d tasks, %d runs", err, len(m.entries), len(m.runs))
				}
				return
			}
			if err != nil || m.entries[accepted.WorkID] == nil {
				t.Fatalf("task 129: %v", err)
			}
			// Only the oldest went: its person may still read the others.
			if len(m.entries) != 128 || len(m.runs) != 127 || m.entries["old-task-000"] != nil || m.runs["old-run-000"] != nil || m.entries["old-task-001"] == nil {
				t.Fatalf("%d tasks, %d runs kept", len(m.entries), len(m.runs))
			}
		})
	}
}
