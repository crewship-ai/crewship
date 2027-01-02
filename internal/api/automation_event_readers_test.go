package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/automation"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

type recordingIssueOpener struct{ got []automation.IssueIntent }

func (o *recordingIssueOpener) OpenIssue(_ context.Context, in automation.IssueIntent) (bool, error) {
	o.got = append(o.got, in)
	return true, nil
}

// The whole way of an automation: a reply is written to the journal, a rule
// copies it into the inputs of a routine, the run waits in the queue, starts and
// leaves its own entries. All of it is read with the chat of the reply, and so
// is a run fired by the run before it.
func TestAutomationRunReaders(t *testing.T) {
	m := newJournalReaders(t)
	h := NewPipelineHandler(m.h.db, newTestLogger(), &stubRunner{output: "unused"}, nil)
	h.SetRunStore(pipeline.NewRunStore(m.h.db))
	jw := journal.NewWriter(m.h.db, newTestLogger(), journal.WriterOptions{FlushInterval: 10 * time.Millisecond})
	defer jw.Close()
	h.SetJournal(jw)
	m.exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES
		('p-first',?,'first','First','{"dsl_version":"1.0","name":"First","inputs":[{"name":"note","type":"string"}],"steps":[{"id":"echo","type":"transform","transform":{"input":"{{ inputs.note }}","expression":"."}}]}','h1'),
		('p-second',?,'second','Second','{"dsl_version":"1.0","name":"Second","inputs":[{"name":"note","type":"string"}],"steps":[{"id":"echo","type":"transform","transform":{"input":"{{ inputs.note }}","expression":"."}}]}','h2')`, m.ws, m.ws)

	past := time.Now().Add(-time.Hour)
	pending := pipeline.NewPendingRunStore(m.h.db)
	opener := &recordingIssueOpener{}
	reg := automation.NewRegistry(nil, pending, automation.Options{Journal: jw, Logger: newTestLogger(), Now: func() time.Time { return past }})
	reg.SetEventReaders(automation.DBEventReaders(m.h.db))
	reg.SetIssueOpener(opener)
	rule := func(id, event string, action automation.Action, kind string, match automation.Matcher) automation.Resolved {
		return automation.Resolved{PipelineID: "p-" + action.RoutineSlug, PipelineSlug: action.RoutineSlug, Automation: automation.Automation{
			ID: id, WorkspaceID: m.ws, Name: id, Enabled: true, EventType: event, ActionKind: kind, Action: action, Matcher: match, MaxPerHour: 100}}
	}
	note := func(slug, from string) automation.Action {
		return automation.Action{RoutineSlug: slug, Inputs: map[string]any{"note": from}}
	}
	reg.Load([]automation.Resolved{
		rule("on-reply", "chat.agent_response", note("first", "{{ event.payload.text }}"), automation.ActionKindRoutine, automation.Matcher{}),
		rule("on-done", "pipeline.run.started", note("second", "{{ event.payload.inputs_preview }}"), automation.ActionKindRoutine, automation.Matcher{}),
		rule("on-reply-issue", "chat.agent_response", automation.Action{Issue: &automation.IssueAction{CrewSlug: "jr-crew", Title: "Reply {{ event.payload.text }}", Body: "Agent {{ event.agent_id }}"}}, automation.ActionKindIssue, automation.Matcher{}),
	})

	managers := []string{"admin", "manager", "test-user-id"}
	everybody := append([]string{"author", "participant", "member", "viewer", "guest"}, managers...)
	readers := map[string][]string{
		"theirs": append([]string{"participant"}, managers...), "private": append([]string{"author"}, managers...),
		"group": append([]string{"author", "participant"}, managers...), "cron": everybody, "gone": managers,
	}
	dispatcher := pipeline.NewPendingRunDispatcher(pending, h.newExecutor(), newTestLogger())
	fired := func(slug, mark string) (id, run string) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			err := m.h.db.QueryRow(`SELECT q.id,r.id FROM pending_runs q JOIN pipeline_runs r ON r.id=q.fired_run_id WHERE q.pipeline_slug=? AND instr(q.inputs_json,?)>0 AND r.ended_at IS NOT NULL`, slug, mark).Scan(&id, &run)
			if err == nil {
				return id, run
			}
		}
		t.Fatalf("%s with %s did not run", slug, mark)
		return "", ""
	}

	type started struct{ pendingID, runID, chat string }
	var runs []started
	queuedFor := map[string]string{}
	jw.AddCommitObserver(reg.Observer)
	for chat := range readers {
		mark := journalMark + "-" + chat
		if _, err := jw.Emit(t.Context(), journal.Entry{WorkspaceID: m.ws, Type: journal.EntryChatAgentResponse, ActorType: journal.ActorAgent, Summary: "reply",
			TraceID: "turn-" + chat, Payload: map[string]any{"text": mark}, Refs: map[string]any{"chat_id": chat}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := jw.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	reg.Flush(t.Context())
	for chat := range readers {
		var id string
		if err := m.h.db.QueryRow(`SELECT id FROM pending_runs WHERE pipeline_slug='first' AND instr(inputs_json,?)>0`, journalMark+"-"+chat).Scan(&id); err != nil {
			t.Fatalf("nothing was queued for %s: %v", chat, err)
		}
		queuedFor[chat] = id
	}

	ask := func(user string, serve http.HandlerFunc, path string, values map[string]string) *httptest.ResponseRecorder {
		req := m.request(t.Context(), user, path)
		for k, v := range values {
			req.SetPathValue(k, v)
		}
		rr := httptest.NewRecorder()
		serve(rr, req)
		return rr
	}
	today := "/?from=" + past.UTC().Add(-24*time.Hour).Format(time.RFC3339) + "&to=" + past.UTC().Add(24*time.Hour).Format(time.RFC3339)
	people := func(check func(user string)) {
		for user := range m.roles {
			if user != "outsider" {
				check(user)
			}
		}
	}
	people(func(user string) {
		list, calendar := ask(user, h.ListPendingRuns, "/?status=all", nil), ask(user, h.RoutineCalendar, today, nil)
		if list.Code != http.StatusOK || calendar.Code != http.StatusOK {
			t.Fatalf("%s: queue %d, calendar %d %s", user, list.Code, calendar.Code, calendar.Body)
		}
		for chat, allowed := range readers {
			reads := slices.Contains(allowed, user)
			one := ask(user, h.GetPendingRun, "/", map[string]string{"pendingId": queuedFor[chat]})
			for place, body := range map[string]string{"queue": list.Body.String(), "calendar": calendar.Body.String(), "queued start": one.Body.String()} {
				if got := strings.Contains(body, journalMark+"-"+chat+`"`); got != reads {
					t.Errorf("%s: the %s shows the text from %s %v", user, place, chat, got)
				}
			}
			if !strings.Contains(list.Body.String(), queuedFor[chat]) || strings.Contains(one.Body.String(), `"inputs_withheld":true`) == reads {
				t.Errorf("%s: the start for %s is missing or does not say why it is empty: %s", user, chat, one.Body)
			}
		}
	})

	dispatcher.Start(t.Context())
	defer dispatcher.Stop()
	for chat := range readers {
		id, run := fired("first", journalMark+"-"+chat)
		runs = append(runs, started{id, run, chat})
	}
	if err := jw.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The second rule fires on the start of the first run.
	reg.Flush(t.Context())
	for chat := range readers {
		id, run := fired("second", journalMark+"-"+chat)
		runs = append(runs, started{id, run, chat})
	}
	if err := jw.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}

	journalReader := m.auditedReader()
	people(func(user string) {
		for _, one := range runs {
			reads := slices.Contains(readers[one.chat], user)
			detail := ask(user, h.GetRun, "/", map[string]string{"runId": one.runID})
			if (detail.Code == http.StatusOK) != reads || (!reads && detail.Code != http.StatusForbidden) || strings.Contains(detail.Body.String(), journalMark) != reads {
				t.Errorf("%s: the run %s from %s answers %d %s", user, one.runID, one.chat, detail.Code, detail.Body)
			}
		}
		_, body := journalReader.list(user, "/api/v1/journal?limit=500")
		var page struct {
			Entries []json.RawMessage `json:"entries"`
		}
		if err := json.Unmarshal([]byte(body), &page); err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, raw := range page.Entries {
			var entry struct {
				Type    string         `json:"entry_type"`
				Payload map[string]any `json:"payload"`
			}
			if err := json.Unmarshal(raw, &entry); err != nil {
				t.Fatal(err)
			}
			run, _ := entry.Payload["run_id"].(string)
			if strings.HasPrefix(entry.Type, "pipeline.") && strings.Contains(string(raw), journalMark) {
				seen[run] = true
			}
		}
		for _, one := range runs {
			if reads := slices.Contains(readers[one.chat], user); seen[one.runID] != reads {
				t.Errorf("%s: the journal shows the text of the run from %s %v", user, one.chat, seen[one.runID])
			}
		}
	})

	// An issue is open to everybody, so it repeats only what everybody may read.
	if len(opener.got) != len(readers) {
		t.Fatalf("%d issues, want %d", len(opener.got), len(readers))
	}
	for _, issue := range opener.got {
		if strings.Contains(issue.Title, journalMark) && issue.Title != "Reply "+journalMark+"-cron" {
			t.Errorf("an issue repeats a chat: %q", issue.Title)
		}
		// Without the text it leads to the event, which only its readers open.
		_, entry, linked := strings.Cut(issue.Body, "/activity?entry=")
		if entry, _, _ = strings.Cut(entry, ")"); linked == strings.Contains(issue.Title, journalMark) || issue.Title == "" {
			t.Errorf("the issue %q leads to its event %v", issue.Title, linked)
		} else if linked {
			var chat string
			if err := m.h.db.QueryRow(`SELECT json_extract(refs,'$.chat_id') FROM journal_entries WHERE id=?`, entry).Scan(&chat); err != nil {
				t.Fatal(err)
			}
			people(func(user string) {
				if got := journalReader.get(user, entry).Code == http.StatusOK; got != slices.Contains(readers[chat], user) {
					t.Errorf("%s opens the event from %s %v", user, chat, got)
				}
			})
		}
	}
	if !slices.ContainsFunc(opener.got, func(i automation.IssueIntent) bool { return i.Title == "Reply "+journalMark+"-cron" }) {
		t.Error("the issue about a scheduled reply lost its text")
	}
}

// A run an agent asked for is not written down as started by a person.
func TestAgentRunWithoutAStartIsACalledRun(t *testing.T) {
	m := newJournalReaders(t)
	store := pipeline.NewRunStore(m.h.db)
	for agent, want := range map[string]pipeline.TriggeredVia{"": pipeline.TriggeredViaManual, "jr-agent": pipeline.TriggeredViaCallPipeline} {
		id := "start-" + agent
		if err := store.Insert(t.Context(), &pipeline.RunRecord{ID: id, WorkspaceID: m.ws, PipelineID: "p", PipelineSlug: "p", InvokingAgentID: agent}); err != nil {
			t.Fatal(err)
		}
		var via string
		if err := m.h.db.QueryRow(`SELECT triggered_via FROM pipeline_runs WHERE id=?`, id).Scan(&via); err != nil || via != string(want) {
			t.Errorf("agent %q: started %q %v, want %q", agent, via, err, want)
		}
		if code := func() int {
			req := m.request(t.Context(), "member", "/")
			req.SetPathValue("runId", id)
			rr := httptest.NewRecorder()
			h := NewPipelineHandler(m.h.db, newTestLogger(), &stubRunner{}, nil)
			h.SetRunStore(store)
			h.GetRun(rr, req)
			return rr.Code
		}(); code != http.StatusForbidden {
			t.Errorf("agent %q: a member opens a run nobody proved: %d", agent, code)
		}
	}
}

// Events that come close together become one run. Its inputs are those of the
// last one, and so is the event it is read with, in memory and in the queue.
// Nothing the run writes about itself later changes that.
func TestAutomationEventStaysWithItsInputs(t *testing.T) {
	m := newJournalReaders(t)
	h := NewPipelineHandler(m.h.db, newTestLogger(), &stubRunner{output: "unused"}, nil)
	store := pipeline.NewRunStore(m.h.db)
	h.SetRunStore(store)
	m.exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES
		('p-first',?,'first','First','{"dsl_version":"1.0","name":"First","inputs":[{"name":"note","type":"string"}],"steps":[{"id":"echo","type":"transform","transform":{"input":"{{ inputs.note }}","expression":"."}}]}','h1')`, m.ws)
	past := time.Now().Add(-time.Hour)
	pending := pipeline.NewPendingRunStore(m.h.db)
	reg := automation.NewRegistry(nil, pending, automation.Options{Logger: newTestLogger(), Now: func() time.Time { return past }})
	reg.SetEventReaders(automation.DBEventReaders(m.h.db))
	reg.Load([]automation.Resolved{{PipelineID: "p-first", PipelineSlug: "first", Automation: automation.Automation{ID: "on-reply", WorkspaceID: m.ws, Name: "on-reply", Enabled: true,
		EventType: "chat.agent_response", ActionKind: automation.ActionKindRoutine, DebounceSeconds: 60, MaxPerHour: 100, Action: automation.Action{RoutineSlug: "first", Inputs: map[string]any{"note": "{{ event.payload.text }}"}}}}})
	event := func(chat string) journal.Entry {
		return journal.Entry{ID: "event-" + chat, WorkspaceID: m.ws, Type: journal.EntryChatAgentResponse, ActorType: journal.ActorAgent, TraceID: "same-turn",
			Payload: map[string]any{"text": journalMark + "-" + chat}, Refs: map[string]any{"chat_id": chat}}
	}
	ask := func(user string, serve http.HandlerFunc, key, id string) *httptest.ResponseRecorder {
		req := m.request(t.Context(), user, "/")
		req.SetPathValue(key, id)
		rr := httptest.NewRecorder()
		serve(rr, req)
		return rr
	}
	var id string
	for _, round := range [][]string{{"theirs", "cron"}, {"cron", "theirs"}, {"cron"}, {"theirs"}} {
		for _, chat := range round {
			reg.Observer([]journal.Entry{event(chat)})
		}
		if n := reg.Flush(t.Context()); n != 1 {
			t.Fatalf("%v queued %d runs", round, n)
		}
		last := round[len(round)-1]
		var rows int
		var inputs, linked string
		if err := m.h.db.QueryRow(`SELECT COUNT(*),MAX(id),MAX(inputs_json),MAX(json_extract(metadata_json,'$.trigger_event.id')) FROM pending_runs WHERE pipeline_slug='first'`).Scan(&rows, &id, &inputs, &linked); err != nil {
			t.Fatal(err)
		}
		if rows != 1 || !strings.Contains(inputs, journalMark+"-"+last) || linked != "event-"+last {
			t.Errorf("%v: %d rows, inputs %s, event %s", round, rows, inputs, linked)
		}
		for user, reads := range map[string]bool{"participant": true, "manager": true, "member": last == "cron", "author": last == "cron"} {
			if got := strings.Contains(ask(user, h.GetPendingRun, "pendingId", id).Body.String(), journalMark); got != reads {
				t.Errorf("%v: %s reads the queued inputs %v", round, user, got)
			}
		}
	}

	dispatcher := pipeline.NewPendingRunDispatcher(pending, h.newExecutor(), newTestLogger())
	dispatcher.Start(t.Context())
	defer dispatcher.Stop()
	var run, before, after string
	for deadline := time.Now().Add(20 * time.Second); run == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		_ = m.h.db.QueryRow(`SELECT r.id FROM pending_runs q JOIN pipeline_runs r ON r.id=q.fired_run_id WHERE q.id=? AND r.ended_at IS NOT NULL`, id).Scan(&run)
	}
	if run == "" {
		t.Fatal("the run did not start")
	}
	kept := `SELECT metadata_json FROM pending_runs WHERE id=?`
	if err := m.h.db.QueryRow(kept, id).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, forged := range []map[string]any{
		{"trigger_event": map[string]any{"id": "x", "open": true}},
		{"pending_id": "pnd-open", "trigger_event": map[string]any{"id": "x", "open": true}},
		{"pending_id": nil},
	} {
		if _, err := store.UpdateMetadata(t.Context(), m.ws, run, pipeline.MetadataOps{Set: forged}); err != nil {
			t.Fatal(err)
		}
		if code := ask("member", h.GetRun, "runId", run).Code; code != http.StatusForbidden {
			t.Errorf("after %v a member opens the run: %d", forged, code)
		}
	}
	if err := m.h.db.QueryRow(kept, id).Scan(&after); err != nil || after != before {
		t.Errorf("the run changed what the queue keeps: %s, was %s (%v)", after, before, err)
	}
}
