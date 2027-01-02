package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/journal"
)

// seedStepWork stores what an agent of a routine step handed on: the chat of
// the step, the rows of the work and the entries of the agent that took it.
func seedStepWork(t *testing.T, rig *runAudienceRig, id, run string) {
	t.Helper()
	db, chat := rig.h.db, "chat-"+id
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,status) VALUES(?,?,?,?,?,'IDLE') ON CONFLICT DO NOTHING`, "sw-worker", rig.workspace, rig.crew, "Worker", "sw-worker")
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,origin,pipeline_run_id,pipeline_step_id) VALUES(?,?,?,'ROUTINE',?,'step')`, chat, rig.workspace, rig.agent, run)
	execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES(?,?,?,?,'sw-worker',?,'COMPLETED')`, "as-"+id, rig.workspace, chat, rig.agent, "zebra-"+id)
	execOrFatal(t, db, `INSERT INTO peer_conversations(id,workspace_id,crew_id,chat_id,from_agent_id,to_agent_id,question,status,created_at) VALUES(?,?,?,?,?,'sw-worker',?,'COMPLETED','2099-01-01T00:00:00Z')`, "pc-"+id, rig.workspace, rig.crew, chat, rig.agent, "zebra-"+id)
	execOrFatal(t, db, `INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,type,created_at) VALUES(?,?,?,?,?,?,'TEXT','2099-01-01T00:00:00Z')`, "es-"+id, rig.workspace, rig.crew, chat, rig.agent, "zebra-"+id)
	for kind, payload := range map[string]string{
		"assignment.created": `{}`, "peer.conversation": `{}`, "peer.escalation": `{}`, "chat.agent_response": `{}`, "exec.output_chunk": `{}`, "summary.generated": `{}`,
	} {
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,entry_type,actor_type,summary,payload,refs) VALUES(?,?,?,'sw-worker',?,'agent',?,?,json_object('chat_id',?))`,
			"je-"+kind+id, rig.workspace, rig.crew, kind, "zebra-"+id, payload, chat)
	}
	execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,entry_type,actor_type,summary,payload,refs) VALUES(?,?,?,'sw-worker','run.failed','agent','run failed',json_object('error_message',?),json_object('chat_id',?))`,
		"je-failed"+id, rig.workspace, rig.crew, "zebra-"+id, chat)
}

// Work a step hands on belongs to the run of the step. The step has a chat of
// its own that no person opened, so the run decides who reads it.
func TestDelegatedWorkOfARunFollowsItsAudience(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	rig.addRun(t, "ra-schedule", "schedule", "some-schedule", "")
	seedStepWork(t, rig, "private", rig.run)
	seedStepWork(t, rig, "open", "ra-schedule")
	db := rig.h.db
	jh := NewJournalHandler(db, newTestLogger(), noopEmitter{})
	qh := NewQueryHandler(db, nil, nil, hybridTestMaster, newTestLogger())
	ah := &AssignmentHandler{db: db, logger: newTestLogger()}
	roles := map[string]string{"author": "MEMBER", "ra-participant": "MEMBER", "ra-owner": "OWNER", "ra-admin": "ADMIN", "ra-manager": "MANAGER", "ra-member": "MEMBER", "ra-viewer": "VIEWER"}
	for name, role := range roles {
		user := name
		if name == "author" {
			user = rig.user
		}
		reads := slices.Contains(runAudienceReaders, name)
		for where, serve := range map[string]http.HandlerFunc{"assignments": ah.List, "peer conversations": qh.ListPeerConversations, "standup": qh.Standup, "journal": jh.List} {
			req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/?limit=100", nil), user, rig.workspace, role)
			req.SetPathValue("crewId", rig.crew)
			rr := httptest.NewRecorder()
			serve(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s %s: %d %s", name, where, rr.Code, rr.Body)
			}
			if got := strings.Contains(rr.Body.String(), "zebra-private"); got != reads {
				t.Errorf("%s on %s sees the work of a private run: %v, want %v", name, where, got, reads)
			}
			if !strings.Contains(rr.Body.String(), "zebra-open") {
				t.Errorf("%s on %s lost the work of a scheduled run", name, where)
			}
		}
	}
	for id, want := range map[string]bool{"private": false, "open": true} {
		for _, kind := range []string{"assignment.created", "peer.conversation", "chat.agent_response"} {
			open, err := (chataudience.JournalText{WorkspaceID: rig.workspace, EntryType: kind, Refs: map[string]any{"chat_id": "chat-" + id}}).IsWorkspaceWide(t.Context(), db)
			if err != nil || open != want {
				t.Errorf("%s of the %s run may be broadcast: %v %v, want %v", kind, id, open, err, want)
			}
		}
	}
}

// Retention deletes the run, so an entry names the chat behind it when written.
func TestDelegatedWorkRecordsTheOriginOfItsRun(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.addRun(t, "ra-schedule", "schedule", "some-schedule", "")
	seedStepWork(t, rig, "private", rig.run)
	seedStepWork(t, rig, "open", "ra-schedule")
	db := rig.h.db
	var slug string
	if err := db.QueryRow(`SELECT slug FROM agents WHERE id=?`, rig.agent).Scan(&slug); err != nil {
		t.Fatal(err)
	}
	em := journal.NewWriter(db, newTestLogger(), journal.WriterOptions{})
	t.Cleanup(func() { _ = em.Close() })
	assign := NewAssignmentHandler(db, nil, nil, "host", newTestLogger())
	assign.SetJournal(em)
	lock := chatbridge.NewAgentRunLock()
	assign.SetAgentRunLock(lock)
	t.Cleanup(assign.WaitDispatches)
	query := NewQueryHandler(db, nil, nil, "host", newTestLogger())
	query.SetJournal(em)
	for id, stamped := range map[string]bool{"private": true, "open": false} {
		body := map[string]any{"workspace_id": rig.workspace, "crew_id": rig.crew, "chat_id": "chat-" + id, "from_slug": slug, "target_slug": "sw-worker",
			"task": "task " + id, "question": "question " + id, "reason": "reason " + id}
		for name, serve := range map[string]http.HandlerFunc{"assignment": assign.Create, "query": query.Create, "escalation": query.CreateEscalation} {
			rr := httptest.NewRecorder()
			serve(rr, httptest.NewRequest(http.MethodPost, "/", jsonBody(body)))
			if rr.Code >= 400 && name != "query" { // no orchestrator answers the query
				t.Fatalf("%s: %d %s", name, rr.Code, rr.Body)
			}
		}
		assign.WaitDispatches()
		var assignment string
		if err := db.QueryRow(`SELECT id FROM assignments WHERE task=?`, "task "+id).Scan(&assignment); err != nil {
			t.Fatal(err)
		}
		// A run finished by the recovery has no request behind it.
		execOrFatal(t, db, `DELETE FROM work_items WHERE domain_id=?`, assignment)
		assign.finishAssignment(context.Background(), assignment, "run-"+id, "chat-"+id, "sw-worker", rig.workspace, "", "failed "+id, nil)
		if err := em.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query(`SELECT entry_type,COALESCE(json_extract(payload,'$.routine_chat_id'),'') FROM journal_entries
			WHERE id NOT LIKE 'je-%' AND entry_type IN ('assignment.created','assignment.failed','peer.conversation','peer.escalation','run.failed')
			AND (json_extract(refs,'$.chat_id')=? OR trace_id=? )`, "chat-"+id, "run-"+id)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for rows.Next() {
			var kind, origin string
			if err := rows.Scan(&kind, &origin); err != nil {
				t.Fatal(err)
			}
			seen[kind] = true
			if (origin != "") != stamped {
				t.Errorf("%s of the %s run names the chat %q", kind, id, origin)
			}
		}
		_ = rows.Close()
		if len(seen) != 5 {
			t.Errorf("%s: only %v were recorded", id, seen)
		}
	}
	// Without its run a step's chat no longer proves who may read the rows.
	execOrFatal(t, db, `DELETE FROM pipeline_runs WHERE id=?`, rig.run)
	for user, role := range map[string]string{"ra-admin": "ADMIN", "ra-manager": "MANAGER", "ra-member": "MEMBER"} {
		for where, serve := range map[string]http.HandlerFunc{"assignments": (&AssignmentHandler{db: db, logger: newTestLogger()}).List, "journal": NewJournalHandler(db, newTestLogger(), noopEmitter{}).List} {
			req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/?limit=100&entry_type=assignment.created", nil), user, rig.workspace, role)
			req.SetPathValue("crewId", rig.crew)
			rr := httptest.NewRecorder()
			serve(rr, req)
			if got := strings.Contains(rr.Body.String(), "task private"); got != (role != "MEMBER") {
				t.Errorf("%s sees the work after its run was deleted on %s: %v", user, where, got)
			}
		}
	}
}
