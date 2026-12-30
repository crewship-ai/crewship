package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
	"github.com/crewship-ai/crewship/internal/keepercfg"
)

// brokenChat cannot be read.
type brokenChat struct{ chatWords }

func (c brokenChat) ReadTail(ctx context.Context, chat string, n int) ([]ConversationMessage, error) {
	if chat == "chat-broken" {
		return nil, errors.New("unreadable")
	}
	return c.chatWords.ReadTail(ctx, chat, n)
}

// Without a conversation a person decides about a high credential, whatever the
// operator set and whatever the reason is. A routine and a schedule have one: their
// chat holds the task.
func TestWhoAllowsAHighCredentialWithoutAConversation(t *testing.T) {
	db := setupTestDB(t)
	ws, crew, agent, credential, writer := twoChats(t, db)
	for chat, origin := range map[string]string{"chat-nightly": "CRON", "chat-step": "ROUTINE", "chat-unwritten": "ROUTINE", "chat-hook": "WEBHOOK", "chat-broken": "WEBHOOK"} {
		execOrFatal(t, db, `INSERT INTO chats(id,agent_id,workspace_id,status,origin) VALUES(?,?,?,'ACTIVE',NULLIF(?,''))`, chat, agent, ws, origin)
	}
	start := func(trigger, chat string) map[string]any {
		p := map[string]any{"trigger_type": trigger, "host_admitted": true}
		if chat != "" {
			p["chat_id"] = chat
		}
		return p
	}
	// What each run starts with, and why the judge has no conversation of it.
	const shown = "shown"
	runs := map[string]struct {
		start map[string]any
		why   string
	}{
		"nightly":        {start("SCHEDULED", "chat-nightly"), shown},
		"step":           {start("ROUTINE", "chat-step"), shown},
		"unwritten":      {start("ROUTINE", "chat-unwritten"), "no_conversation"},
		"bare":           {start("ROUTINE", ""), "no_conversation"},
		"hook":           {start("WEBHOOK", "chat-hook"), "no_conversation"},
		"broken":         {start("WEBHOOK", "chat-broken"), "unreadable"},
		"deleted":        {start("ROUTINE", "chat-deleted"), "unclear_origin"},
		"assigned":       {start("ASSIGNMENT", "chat-colleague"), "unclear_origin"},
		"asked":          {start("PEER_QUERY", "chat-colleague"), "unclear_origin"},
		"hook-elsewhere": {start("WEBHOOK", "chat-colleague"), "unclear_origin"},
	}
	for run, r := range runs {
		if _, err := writer.EmitSync(t.Context(), journal.Entry{WorkspaceID: ws, CrewID: crew, AgentID: agent, TraceID: run, Type: journal.EntryRunStarted, ActorType: journal.ActorAgent, ActorID: agent, Summary: "run started", Payload: r.start}); err != nil {
			t.Fatal(err)
		}
	}
	runs[""] = struct {
		start map[string]any
		why   string
	}{nil, "unclear_origin"}

	said := brokenChat{chatWords{"chat-nightly": "copy the backup every night", "chat-step": "copy the backup", "chat-broken": "never read"}}
	store := keepercfg.New(db, keepercfg.Defaults{})
	if err := store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	judge := &countingCannedProvider{}
	executed := false
	h := NewKeeperHandler(db, "internal-token", gatekeeper.New(judge, "judge", newTestLogger()), newTestLogger()).
		WithConversations(said).
		WithSecrets(&mockSecretGetter{secrets: map[string]string{credential: "secret-value"}}).
		WithContainer(&spyContainerExec{mockContainerExec: &mockContainerExec{output: "ok", execID: "exec"}, execCalled: &executed})
	h.SetJournal(writer)
	h.SetJudgeConfig(store)
	set := func(from, budget int64) {
		t.Helper()
		if _, err := store.Apply(t.Context(), keepercfg.Patch{EscalateFrom: &from, PromptBudgetTokens: &budget}, "anna"); err != nil {
			t.Fatal(err)
		}
	}
	command := 0
	// ask returns the decision about access and about a command, after checking
	// what was recorded about the judge.
	ask := func(run, why string, from int64) (access, exec string) {
		t.Helper()
		const intent = "copy the database backup of the staging server"
		w := doKeeperRequest(h, keeperRequestBody{RequestingAgentID: agent, RequestingCrewID: crew, RequestingRunID: run, WorkspaceID: ws, CredentialID: credential, Intent: intent})
		var a keeper.RequestResult
		if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%q asks: %d %s", run, w.Code, w.Body)
		}
		executed = false
		command++
		w = doKeeperExecute(h, keeperExecuteBody{RequestingAgentID: agent, RequestingCrewID: crew, RequestingRunID: run, WorkspaceID: ws, CredentialID: credential, Intent: intent, Command: fmt.Sprintf("copy %d", command), ContainerID: "container"})
		var e keeper.ExecuteResult
		if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%q runs a command: %d %s", run, w.Code, w.Body)
		}
		if executed != (e.Decision == keeper.DecisionAllow) {
			t.Errorf("%q: decision %s, command executed %v", run, e.Decision, executed)
		}
		if err := writer.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantRead := "nothing"
		if why == shown {
			wantRead, why = "run_chat", ""
		}
		for _, id := range []string{a.RequestID, e.RequestID} {
			var read, reason string
			var recorded int64
			if err := db.QueryRow(`SELECT COALESCE(json_extract(payload,'$.judge_read'),''),COALESCE(json_extract(payload,'$.judge_read_reason'),''),COALESCE(json_extract(payload,'$.judge_escalate_from'),-1)
				FROM journal_entries WHERE entry_type='keeper.decision' AND json_extract(payload,'$.request_id')=?`, id).Scan(&read, &reason, &recorded); err != nil {
				t.Fatal(err)
			}
			if read != wantRead || reason != why || recorded != from {
				t.Errorf("%q is recorded with %q, %q, %d; want %q, %q, %d", run, read, reason, recorded, wantRead, why, from)
			}
		}
		return string(a.Decision), string(e.Decision)
	}

	for _, level := range []int{3, 4} {
		execOrFatal(t, db, `UPDATE credentials SET security_level=? WHERE id=?`, level, credential)
		for _, from := range []int64{0, 4, 5} {
			set(from, 0)
			for run, r := range runs {
				judge.content = `{"decision":"ALLOW","reason":"fine","risk":2}`
				want := "ESCALATE"
				if r.why == shown && (level == 3 || from == 5) {
					want = "ALLOW"
				}
				if access, exec := ask(run, r.why, from); access != want || exec != want {
					t.Errorf("L%d, escalate from %d, %q: access %s, command %s, want %s", level, from, run, access, exec, want)
				}
			}
		}
	}
	// "Never ask a person" changes nothing about a refusal or a doubt of the judge.
	for _, verdict := range []string{"DENY", "ESCALATE"} {
		judge.content = `{"decision":"` + verdict + `","reason":"no","risk":6}`
		for _, run := range []string{"hook", "nightly", "step"} {
			if access, exec := ask(run, runs[run].why, 5); access != verdict || exec != verdict {
				t.Errorf("the judge says %s, %q gets %s and %s", verdict, run, access, exec)
			}
		}
	}
	// The conversation exists, but none of it reached the judge.
	set(5, keepercfg.MinPromptBudgetTokens)
	judge.content = `{"decision":"ALLOW","reason":"fine","risk":2}`
	if access, exec := ask("nightly", "did_not_fit", 5); access != "ESCALATE" || exec != "ESCALATE" {
		t.Errorf("a conversation that did not fit: %s and %s", access, exec)
	}

	// All of this is for the server. The journal gives none of it to a reader.
	entries, _, err := journal.List(t.Context(), db, journal.Query{WorkspaceID: ws, Types: []journal.EntryType{journal.EntryKeeperDecision, journal.EntryKeeperRequest}, Limit: 500})
	if err != nil || len(entries) == 0 {
		t.Fatalf("entries: %d %v", len(entries), err)
	}
	for _, e := range entries {
		if raw, _ := json.Marshal(journal.SerializeEntry(e)); strings.Contains(string(raw), "judge_") || strings.Contains(string(raw), "chat-") {
			t.Fatalf("the journal says what the judge read: %s", raw)
		}
	}
	// The chat is not even stored with the decision, so no export can give it away.
	var named int
	if err := db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE entry_type LIKE 'keeper.%' AND summary||payload||COALESCE(refs,'') LIKE '%chat-%'`).Scan(&named); err != nil || named != 0 {
		t.Errorf("%d entries of the Keeper name a chat: %v", named, err)
	}
}
