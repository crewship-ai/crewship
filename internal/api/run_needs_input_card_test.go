package api

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// The card asks every manager, so what the run said stays with its chat.
func TestRunNeedsInputCardOfAPrivateRunIsNeutral(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.addRun(t, "ra-manual", "manual", "", "")
	store := pipeline.NewRunStore(rig.h.db)
	output := "---CHECKPOINT---\ndone: half\nblockers: MARK-BLOCKER\nnext_step: ask\nconfidence: medium\noutcome: NEEDS_HUMAN\n---END CHECKPOINT---\n"
	for _, tc := range []struct {
		run  string
		text bool
	}{{rig.run, false}, {"ra-manual", true}} {
		execOrFatal(t, rig.h.db, `DELETE FROM inbox_items`)
		execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET status='running' WHERE id=?`, tc.run)
		if err := store.MarkTerminal(t.Context(), pipeline.MarkTerminalInput{RunID: tc.run, Status: pipeline.RunStatusCompleted, Output: output}); err != nil {
			t.Fatal(err)
		}
		var body string
		if err := rig.h.db.QueryRow(`SELECT COALESCE(body_md,'') FROM inbox_items WHERE kind='run_needs_human' AND source_id=?`, tc.run).Scan(&body); err != nil {
			t.Fatalf("%s: %v", tc.run, err)
		}
		if body == "" || strings.Contains(body, "MARK-BLOCKER") != tc.text {
			t.Errorf("card of %s = %q, run text wanted: %v", tc.run, body, tc.text)
		}
	}
}

// So does what an agent said about work it took over from a chat.
func TestHandedWorkNeedsInputCardIsNeutral(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.addRun(t, "ra-schedule", "schedule", "some-schedule", "")
	seedStepWork(t, rig, "private", rig.run)
	seedStepWork(t, rig, "open", "ra-schedule")
	db := rig.h.db
	execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES('as-chat',?,?,?,'sw-worker','task','COMPLETED')`, rig.workspace, rig.chat, rig.agent)
	h := &AssignmentHandler{db: db, logger: newTestLogger()}
	for id, text := range map[string]bool{"as-private": false, "as-chat": false, "as-open": true} {
		for _, result := range []string{
			"---CHECKPOINT---\ndone: half\nblockers: MARK-BLOCKER\nnext_step: ask\nconfidence: medium\noutcome: NEEDS_HUMAN\n---END CHECKPOINT---\n",
			"---HANDOFF---\nsummary: MARK-BLOCKER\nconfidence: medium\nartifacts: none\noutcome: NEEDS_HUMAN\n---END HANDOFF---",
		} {
			execOrFatal(t, db, `DELETE FROM inbox_items`)
			if err := h.createOutcomeInboxItem(t.Context(), id, rig.workspace, "sw-worker", result); err != nil {
				t.Fatal(err)
			}
			var body string
			if err := db.QueryRow(`SELECT COALESCE(body_md,'') FROM inbox_items WHERE kind='run_needs_human' AND source_id=?`, id).Scan(&body); err != nil {
				t.Fatalf("%s: %v", id, err)
			}
			if body == "" || strings.Contains(body, "MARK-BLOCKER") != text {
				t.Errorf("card of %s = %q, text wanted: %v", id, body, text)
			}
		}
	}
}
