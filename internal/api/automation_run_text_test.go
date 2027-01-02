package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/automation"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

type queuedRuns struct{ inputs, metadata []string }

func (q *queuedRuns) Enqueue(_ context.Context, pr pipeline.PendingRun) (string, bool, error) {
	q.inputs, q.metadata = append(q.inputs, pr.InputsJSON), append(q.metadata, pr.MetadataJSON)
	return pr.ID, false, nil
}

// fireOn returns the inputs of the routine an automation starts for e, or ""
// when the rule does not fire, and whether everybody may read that run.
func fireOn(t *testing.T, m automation.EventReaders, e journal.Entry, equals map[string]any) (string, bool) {
	t.Helper()
	queue := &queuedRuns{}
	reg := automation.NewRegistry(nil, queue, automation.Options{})
	reg.SetEventReaders(m)
	inputs := map[string]any{"run": "{{ event.run_id }}"}
	for _, key := range []string{"run_id", "status", "exit_code", "error_message", "error_message_preview", "inputs_preview", "output_preview", "command", "metadata"} {
		inputs[key] = "{{ event.payload." + key + " }}"
	}
	reg.Load([]automation.Resolved{{
		Automation: automation.Automation{ID: "a", WorkspaceID: e.WorkspaceID, EventType: string(e.Type), Enabled: true, MaxPerHour: 10,
			Matcher: automation.Matcher{PayloadEquals: equals}, Action: automation.Action{Inputs: inputs}},
		PipelineID: "p", PipelineSlug: "p",
	}})
	reg.Observer([]journal.Entry{e})
	reg.Flush(context.Background())
	if len(queue.inputs) == 0 {
		return "", false
	}
	return queue.inputs[0], strings.Contains(queue.metadata[0], `"open":true`)
}

// What a rule on the end of a run from a person's chat passes on is for the
// readers of that chat, and the rule does not fire because of the error text.
func TestAutomationGetsNoErrorTextOfAChatRun(t *testing.T) {
	const mark = "RUNERROR7731"
	m := newRunReaders(t)
	db := m.f.db
	mustExec(t, db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,visibility,origin) VALUES('auto-cron','sweep-agent',?,NULL,'Nightly','private','CRON')`, rbacWS)
	for run, chat := range map[string]string{"private": "sweep-chat", "cron": "auto-cron", "chatless": "", "deleted": "gone-chat"} {
		started := map[string]string{"trigger_type": "USER"}
		if chat != "" {
			started["chat_id"] = chat
		}
		raw, _ := json.Marshal(started)
		mustExec(t, db, `INSERT INTO journal_entries(id,workspace_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id) VALUES(?,?,'2026-12-24T00:00:00.000Z','run.started','info','system','run',?,'{}',?)`, "auto-start-"+run, rbacWS, string(raw), run)
	}
	for run, open := range map[string]bool{"private": false, "deleted": false, "unknown": false, "cron": true, "chatless": false} {
		for _, kind := range []journal.EntryType{journal.EntryRunFailed, journal.EntryRunTimeout, journal.EntryRunCancelled} {
			e := journal.Entry{WorkspaceID: rbacWS, Type: kind, TraceID: run, Summary: "run ended",
				Payload: map[string]any{"exit_code": 7, "status": "FAILED", "error_message": mark, "metadata": map[string]any{"note": mark}}}
			got, everybody := fireOn(t, automation.DBEventReaders(db), e, nil)
			if everybody != open {
				t.Errorf("%s of a %s run: everybody reads the inputs %t, want %t", kind, run, everybody, open)
			}
			if !strings.Contains(got, `"run":"`+run+`"`) || !strings.Contains(got, "FAILED") || !strings.Contains(got, "7") {
				t.Errorf("%s of a %s run lost its id, status or exit code: %s", kind, run, got)
			}
			// Firing on the text would tell what it says.
			matched, _ := fireOn(t, automation.DBEventReaders(db), e, map[string]any{"error_message": mark})
			if fired := matched != ""; fired != open {
				t.Errorf("%s of a %s run: rule on the text fired %t, want %t", kind, run, fired, open)
			}
			if matched, _ := fireOn(t, automation.DBEventReaders(db), e, map[string]any{"status": "FAILED"}); matched == "" {
				t.Errorf("%s of a %s run: rule on the status does not fire", kind, run)
			}
		}
	}
	for _, kind := range []string{"run.failed", "pipeline.run.failed", "pipeline.step.completed"} {
		if automation.ChatTextNotice(kind) == "" {
			t.Errorf("the author of a rule on %s is not told what is left out", kind)
		}
	}
	if automation.ChatTextNotice("pipeline.schedule.missed_occurrences") != "" {
		t.Error("a schedule event has no chat behind it")
	}
}

// The same for the entries of a routine an agent started from a chat, which
// hold its inputs and outputs. They are the entries a real run writes.
func TestAutomationGetsNoContentOfARoutineFromAChat(t *testing.T) {
	rig := newRunListRig(t)
	entries, _, err := journal.List(context.Background(), rig.h.db, journal.Query{WorkspaceID: rig.workspace, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	private, manual := 0, ""
	for _, e := range entries {
		if !strings.HasPrefix(string(e.Type), "pipeline.") {
			continue
		}
		got, everybody := fireOn(t, automation.DBEventReaders(rig.h.db), e, nil)
		switch e.Payload["run_id"] {
		case rig.caller, rig.replay:
			private++
			if everybody && strings.Contains(got, "MARK-") {
				t.Errorf("%s of a private run is open to everybody: %s", e.Type, got)
			}
			if id, _ := e.Payload["run_id"].(string); !strings.Contains(got, id) {
				t.Errorf("%s of a private run lost its id: %s", e.Type, got)
			}
		case rig.manual:
			manual += got
		}
	}
	if private == 0 || !strings.Contains(manual, "OPEN-INPUT") || !strings.Contains(manual, "MARK-STEP-OUT") {
		t.Fatalf("private entries %d, manual inputs %s", private, manual)
	}
}

// A script step records its command with the inputs filled in, so the entry
// follows the run like its other content.
func TestScriptCommandFollowsTheRunsChat(t *testing.T) {
	rig := newRunListRig(t)
	db := rig.h.db
	for id, run := range map[string]string{"script-private": rig.caller, "script-manual": rig.manual} {
		payload, _ := json.Marshal(map[string]any{"run_id": run, "step_id": "s", "kind": "script", "command": "python3 x.py MARK-ARG", "exit_code": 0})
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id) VALUES(?,?,'2026-12-24T00:00:00.000Z','exec.command','info','system','script step s: MARK-ARG',?,'{}',?)`, id, rig.workspace, string(payload), run)
	}
	for id, open := range map[string]bool{"script-private": false, "script-manual": true} {
		outsider, err := chataudience.CanReadDecisionJournal(context.Background(), db, rig.workspace, id, "nobody")
		if err != nil || outsider != open {
			t.Errorf("%s: a person outside the chat reads %t (%v), want %t", id, outsider, err, open)
		}
		run := rig.caller
		if open {
			run = rig.manual
		}
		payload := map[string]any{"run_id": run, "kind": "script", "command": "python3 x.py MARK-ARG", "exit_code": 0}
		wide, err := chataudience.JournalText{WorkspaceID: rig.workspace, EntryType: "exec.command", TraceID: run, Payload: payload}.IsWorkspaceWide(context.Background(), db)
		if err != nil || wide != open {
			t.Errorf("%s: broadcast %t (%v), want %t", id, wide, err, open)
		}
		_, everybody := fireOn(t, automation.DBEventReaders(db), journal.Entry{WorkspaceID: rig.workspace, Type: journal.EntryExecCommand, TraceID: run, Payload: payload}, nil)
		if everybody != open {
			t.Errorf("%s: everybody reads the automation's inputs %t, want %t", id, everybody, open)
		}
	}
}
