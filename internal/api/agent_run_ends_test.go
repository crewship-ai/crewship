package api

import (
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A run lasts to the end recorded when it started, not to its agent's limit
// counted from the moment it was queued.
func TestPagesRunLastsToItsRecordedEnd(t *testing.T) {
	f := newLiveRunFixture(t)
	mustExec(t, f.h.db, `UPDATE agents SET timeout_seconds=0 WHERE id=?`, f.agent)
	f.step(t, "long", "routine", "insider")
	started := func(ago time.Duration) {
		mustExec(t, f.h.db, `UPDATE journal_entries SET ts=? WHERE trace_id='long'`, tsformat.Format(time.Now().Add(-ago)))
	}
	ends := func(in time.Duration) {
		if err := RecordAgentRunEnd(t.Context(), f.h.db, f.ws, f.agent, "long", time.Now().Add(in)); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(when string, live bool) {
		t.Helper()
		mustExec(t, f.h.db, `DELETE FROM page_panel_data`)
		for _, run := range []string{"", "long"} {
			mustExec(t, f.h.db, `DELETE FROM page_panel_data`)
			push := f.containerCall(f.h.PushDataInternal, "health", run, livePushBody)
			read := f.containerCall(f.h.InternalProject, "", run, `"operation":"read","slug":"health"`)
			if (push.Code == 200) != live || (read.Code == 200) != live {
				t.Errorf("%s, token %q: push %d %s, read %d %s, want live %v", when, run, push.Code, push.Body, read.Code, read.Body, live)
			}
		}
	}
	started(44 * time.Minute)
	expect("no record, within the agent's limit", true)
	started(3 * time.Hour)
	expect("no record, past the agent's limit", false)
	ends(time.Hour)
	expect("a longer step", true)
	started(time.Minute)
	ends(-time.Second)
	expect("a shorter step that is over", false)
	ends(time.Hour)
	f.end(t, "long")
	expect("ended early", false)
}

// Records of runs that are long over do not pile up.
func TestRecordAgentRunEndDropsOldRecords(t *testing.T) {
	f := newLiveRunFixture(t)
	for run, in := range map[string]time.Duration{"old": -25 * time.Hour, "recent": -time.Hour, "now": time.Hour} {
		if err := RecordAgentRunEnd(t.Context(), f.h.db, f.ws, f.agent, run, time.Now().Add(in)); err != nil {
			t.Fatal(err)
		}
	}
	if err := RecordAgentRunEnd(t.Context(), f.h.db, f.ws, f.agent, "now", time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := pageAuthorityCount(t, f.h.db, `SELECT COUNT(*) FROM agent_run_ends`); n != 2 {
		t.Fatalf("%d records, want 2", n)
	}
}

// A question holds the page for a run that lasts longer than its agent's limit.
func TestAskInChat_HoldLastsToTheRecordedEnd(t *testing.T) {
	f := newHandOnFixture(t)
	f.question(t, "a", f.pageID)
	f.handOn(t, "a", "chat-a", "first", f.agent, "lead-pages", "b")
	f.as("first").end(t, "a")
	mustExec(t, f.h.db, `UPDATE journal_entries SET ts=? WHERE trace_id='b'`, tsformat.Format(time.Now().Add(-3*time.Hour)))
	if f.questionHeld(t, "health") {
		t.Fatal("held without a live run")
	}
	if err := RecordAgentRunEnd(t.Context(), f.h.db, f.ws, f.agent, "b", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !f.questionHeld(t, "health") {
		t.Fatal("not held while the run lasts")
	}
}

// Looking for the agent's live runs reads that agent's recent entries and the
// runs with a recorded end, never the whole journal.
func TestPagesLiveRunLookupPlan(t *testing.T) {
	f := newLiveRunFixture(t)
	rows, err := f.h.db.Query(`EXPLAIN QUERY PLAN `+projectAgentRunSQL, f.agent, f.ws, "2026", "", "2026")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	text := ""
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		text += detail + "\n"
	}
	for _, step := range []string{
		"SEARCH s USING INDEX idx_journal_agent_ts (agent_id=? AND ts>?)",
		"SEARCH n USING INDEX idx_agent_run_ends_agent (agent_id=? AND ends_at>?)",
		"SEARCH j USING INDEX idx_journal_ws_trace (workspace_id=? AND trace_id=?)",
	} {
		if !strings.Contains(text, step) {
			t.Errorf("step %q is missing:\n%s", step, text)
		}
	}
	if strings.Contains(text, "SCAN ") {
		t.Errorf("reads a whole table:\n%s", text)
	}
}

// A run without a time limit is live until its end is on record, also a day
// later, and its record goes once the run has ended and another one starts.
func TestPagesRunWithoutALimitStaysLive(t *testing.T) {
	f := newLiveRunFixture(t)
	mustExec(t, f.h.db, `UPDATE agents SET timeout_seconds=0 WHERE id=?`, f.agent)
	f.step(t, "endless", "routine", "insider")
	never := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	if err := RecordAgentRunEnd(t.Context(), f.h.db, f.ws, f.agent, "endless", never); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.h.db, `UPDATE journal_entries SET ts=? WHERE trace_id='endless'`, tsformat.Format(time.Now().Add(-25*time.Hour)))
	live := func() bool {
		mustExec(t, f.h.db, `DELETE FROM page_panel_data`)
		return f.containerCall(f.h.PushDataInternal, "health", "endless", livePushBody).Code == 200
	}
	if !live() {
		t.Error("a run without a limit lost its access after a day")
	}
	f.end(t, "endless")
	if live() {
		t.Error("the run kept its access after its end")
	}
	if err := RecordAgentRunEnd(t.Context(), f.h.db, f.ws, f.agent, "next", never); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := f.h.db.QueryRow(`SELECT COUNT(*) FROM agent_run_ends WHERE run_id='endless'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d records of an ended run left, %v", left, err)
	}
}
