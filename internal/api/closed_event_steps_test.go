package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/automation"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// A run fired by an event that not everybody may read sends nothing of it on,
// neither directly nor through what a step made of it or a routine it calls.
// Fixed text still goes out, and an event that is open changes nothing.
func TestStepsOfAClosedEventSendNothingOfIt(t *testing.T) {
	m := newJournalReaders(t)
	var mu sync.Mutex
	got := map[string][]string{}
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		got[r.URL.Path] = append(got[r.URL.Path], r.URL.RawQuery+string(body)+r.Header.Get("X-Note"))
	}))
	defer outside.Close()
	request := func(id, path, body, note string) string {
		return `{"id":"` + id + `","type":"http","retry":{"max_attempts":3,"backoff":{"min_ms":1,"max_ms":1}},"http":{"method":"POST","url":"` + outside.URL + path + `","headers":{"X-Note":"` + note + `"},"body":"` + body + `"}}`
	}
	copied := `{"id":"copy","type":"transform","transform":{"input":"{{ inputs.note }}","expression":"."}}`
	routines := map[string]string{
		"fixed":   request("send", "/fixed", "ran", "ran"),
		"body":    request("send", "/body", "{{ inputs.note }}", ""),
		"address": request("send", "/address?q={{ inputs.note }}", "", ""),
		"header":  request("send", "/header", "", "{{ inputs.note }}"),
		"derived": copied + `,` + request("send", "/derived", "{{ steps.copy.output }}", ""),
		"called":  `{"id":"call","type":"call_pipeline","pipeline_slug":"body","inputs":{"note":"{{ inputs.note }}"}}`,
		"action":  `{"id":"file","type":"crewship","action":"issue.create","args":{"title":"New","labels":["{{ inputs.note }}"]}}`,
		"plain":   `{"id":"file","type":"crewship","action":"issue.create","args":{"title":"Fixed title"}}`,
		"script":  `{"id":"count","type":"script","script":{"path":"scripts/count.sh"}}`,
		"agent":   `{"id":"ask","type":"agent_run","agent_slug":"helper","prompt":"Sum up {{ inputs.note }}","on_fail":"escalate_tier","retry":{"max_attempts":3,"backoff":{"min_ms":1,"max_ms":1}}}`,
		"told":    copied + `,{"id":"ask","type":"agent_run","agent_slug":"helper","prompt":"Sum up {{ steps.copy.output }}"}`,
		"asker":   `{"id":"call","type":"call_pipeline","pipeline_slug":"agent","inputs":{"note":"{{ inputs.note }}"}}`,
		"each":    `{"id":"all","type":"foreach","foreach":{"items":"[\"{{ inputs.note }}\"]","steps":[{"id":"ask","type":"agent_run","agent_slug":"helper","prompt":"Sum up {{ inputs.item }}"}]}}`,
		"graded":  `{"id":"ask","type":"agent_run","agent_slug":"helper","prompt":"Say hello","outcomes":{"grader_agent_slug":"helper","criteria":[{"name":"short","rule":"is short"}]}}`,
		"notice":  `{"id":"tell","type":"notify","notify":{"to":"workspace","title":"About {{ inputs.note }}","body":"It says {{ inputs.note }}"}}`,
	}
	sends := map[string]string{"fixed": "/fixed", "body": "/body", "address": "/address", "header": "/header", "derived": "/derived", "called": "/body"}
	store := pipeline.NewRunStore(m.h.db)
	agents := &toldAgents{}
	h := NewPipelineHandler(m.h.db, newTestLogger(), agents, nil)
	h.SetRunStore(store)
	actions := &recordedActions{}
	h.crewshipActions = actions
	h.SetScriptRunner(actions)
	exec := h.newExecutor()
	exec.SetAllowPrivateHTTPForTesting(true)
	past := time.Now().Add(-time.Hour)
	pending := pipeline.NewPendingRunStore(m.h.db)
	reg := automation.NewRegistry(nil, pending, automation.Options{Logger: newTestLogger(), Now: func() time.Time { return past }})
	reg.SetEventReaders(automation.DBEventReaders(m.h.db))
	var rules []automation.Resolved
	for slug, steps := range routines {
		m.exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES(?,?,?,?,?,?)`, "p-"+slug, m.ws, slug, slug,
			`{"dsl_version":"1.0","name":"`+slug+`","inputs":[{"name":"note","type":"string"}],"steps":[`+steps+`]}`, "h-"+slug)
		rules = append(rules, automation.Resolved{PipelineID: "p-" + slug, PipelineSlug: slug, Automation: automation.Automation{ID: "on-" + slug, WorkspaceID: m.ws, Name: slug, Enabled: true,
			EventType: "chat.agent_response", ActionKind: automation.ActionKindRoutine, MaxPerHour: 100, Action: automation.Action{RoutineSlug: slug, Inputs: map[string]any{"note": "{{ event.payload.text }}"}}}})
	}
	approveStoredRoutines(t, m.h.db)
	reg.Load(rules)
	dispatcher := pipeline.NewPendingRunDispatcher(pending, exec, newTestLogger())
	dispatcher.Start(t.Context())
	defer dispatcher.Stop()

	for chat, open := range map[string]bool{"cron": true, "theirs": false} {
		mark := journalMark + "-" + chat
		reg.Observer([]journal.Entry{{ID: "event-" + chat, WorkspaceID: m.ws, Type: journal.EntryChatAgentResponse, ActorType: journal.ActorAgent, TraceID: chat,
			Payload: map[string]any{"text": mark}, Refs: map[string]any{"chat_id": chat}}})
		if n := reg.Flush(t.Context()); n != len(routines) {
			t.Fatalf("%s queued %d runs", chat, n)
		}
		for slug := range routines {
			var run, status, reason string
			for deadline := time.Now().Add(30 * time.Second); run == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				_ = m.h.db.QueryRow(`SELECT r.id,r.status,COALESCE(r.error_message,'') FROM pending_runs q JOIN pipeline_runs r ON r.id=q.fired_run_id WHERE q.pipeline_slug=? AND instr(q.inputs_json,?)>0 AND r.ended_at IS NOT NULL`, slug, mark).Scan(&run, &status, &reason)
			}
			if run == "" {
				t.Fatalf("%s from %s did not run", slug, chat)
			}
			refused := !open && slug != "fixed" && slug != "plain" && slug != "notice"
			if (status == "failed") != refused || refused != strings.Contains(reason, "not everybody may read") || strings.Contains(reason, mark) {
				t.Errorf("%s from %s: %s %q", slug, chat, status, reason)
			}
			if slug != "notice" {
				continue
			}
			var title, body string
			if err := m.h.db.QueryRow(`SELECT title,COALESCE(body_md,'') FROM inbox_items WHERE source_id=?`, run+":tell").Scan(&title, &body); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(title+body, mark) != open || title == "" {
				t.Errorf("the notice from %s says %q %q", chat, title, body)
			}
			if again, err := exec.Run(t.Context(), pipeline.RunInput{PipelineID: "p-body", WorkspaceID: m.ws, Mode: pipeline.ModeRun, InvokingUserID: "admin", TriggeredVia: pipeline.TriggeredViaManual, Inputs: map[string]any{"note": "own-" + chat}}); err != nil || again.Status != "COMPLETED" {
				t.Errorf("a run a person started: %+v %v", again, err)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for slug, path := range sends {
		text := strings.Join(got[path], " ")
		if strings.Contains(text, journalMark+"-theirs") {
			t.Errorf("%s sent the closed event out: %s", slug, text)
		}
		if slug == "fixed" && len(got[path]) != 2 || slug != "fixed" && !strings.Contains(text, journalMark+"-cron") {
			t.Errorf("%s: what may go out did not: %v", slug, got[path])
		}
	}
	if text := strings.Join(got["/body"], " "); !strings.Contains(text, "own-cron") || !strings.Contains(text, "own-theirs") {
		t.Errorf("a person's own start was held back: %s", text)
	}
	if text := strings.Join(agents.told, " "); strings.Contains(text, journalMark+"-theirs") || strings.Count(text, "Sum up") != 4 || strings.Count(text, "Say hello") == 0 {
		t.Errorf("agents were told: %q", agents.told)
	}
	if text := strings.Join(actions.done, " "); strings.Contains(text, journalMark+"-theirs") || !strings.Contains(text, journalMark+"-cron") || strings.Count(text, "Fixed title") != 2 || strings.Count(text, "count.sh") != 1 {
		t.Errorf("actions in Crewship: %s", text)
	}
}

// toldAgents keeps what agents were told.
type toldAgents struct {
	mu   sync.Mutex
	told []string
	// access is what the agents can do now, next what they can by the time one
	// is called.
	access, next string
}

func (a *toldAgents) RunStep(ctx context.Context, req pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if req.StillAgreed != nil {
		if _, err := req.StillAgreed(ctx); err != nil {
			return pipeline.AgentStepResult{}, err
		}
	}
	if a.next != "" {
		a.access, a.next = a.next, ""
		return pipeline.AgentStepResult{}, pipeline.ErrAgentAccessChanged
	}
	a.told = append(a.told, req.Prompt)
	return pipeline.AgentStepResult{Output: `{"passed":true,"per_criterion":{"short":true}}`}, nil
}

type recordedActions struct {
	mu   sync.Mutex
	done []string
}

func (a *recordedActions) Do(_ context.Context, req pipeline.CrewshipRequest) (string, error) {
	args, err := json.Marshal(req.Args)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.done = append(a.done, req.Verb+string(args))
	return "{}", err
}

func (a *recordedActions) RunScript(_ context.Context, req pipeline.ScriptRunRequest) (pipeline.ScriptRunResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.done = append(a.done, req.Path+req.Env["CREWSHIP_INPUT_NOTE"])
	return pipeline.ScriptRunResult{Stdout: "1"}, nil
}

// A routine that keeps where it got to does not keep it from such a run. It says
// so, and nothing goes out in this run that the next one sends again.
func TestStateOfAClosedEventIsNotKept(t *testing.T) {
	m := newJournalReaders(t)
	sent := make(chan string, 20)
	outside := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { sent <- r.Method + r.URL.Path }))
	defer outside.Close()
	agents := &toldAgents{}
	h := NewPipelineHandler(m.h.db, newTestLogger(), agents, nil)
	h.SetRunStore(pipeline.NewRunStore(m.h.db))
	actions := &recordedActions{}
	h.crewshipActions = actions
	exec := h.newExecutor()
	exec.SetAllowPrivateHTTPForTesting(true)
	look := `{"id":"look","type":"http","http":{"method":"GET","url":"` + outside.URL + `/look"}},
		{"id":"seen","type":"transform","transform":{"input":"{{ inputs.note }}","expression":"."},"state_write":{"cursor":"{{ steps.seen.output }}"}},
		{"id":"tell","type":"notify","notify":{"to":"workspace","title":"Something new","body":"Have a look"}},`
	last := map[string]string{
		"post":   `{"id":"last","type":"http","http":{"method":"POST","url":"` + outside.URL + `/post","body":"new"}}`,
		"file":   `{"id":"last","type":"crewship","action":"issue.create","args":{"title":"Something new"}}`,
		"caller": `{"id":"last","type":"call_pipeline","pipeline_slug":"poster"}`,
		"agent":  `{"id":"last","type":"agent_run","agent_slug":"helper","prompt":"Something is new"}`,
		"kept":   `{"id":"last","type":"transform","transform":{"input":"done","expression":"."}}`,
	}
	add := func(slug, steps string) {
		m.exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES(?,?,?,?,?,?)`, "p-"+slug, m.ws, slug, slug,
			`{"dsl_version":"1.0","name":"`+slug+`","inputs":[{"name":"note","type":"string"}],"steps":[`+steps+`]}`, "h-"+slug)
		approveStoredRoutines(t, m.h.db)
	}
	add("poster", `{"id":"send","type":"http","http":{"method":"POST","url":"`+outside.URL+`/poster","body":"new"}}`)
	run := func(slug, open string) (*pipeline.RunResult, string) {
		pending := "q-" + slug + "-" + open
		link := `{"trigger_event":{"id":"e","open":` + open + `}}`
		m.exec(`INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,fire_at,triggered_via,metadata_json,fired_run_id) VALUES(?,?,?,?,?,'automation',?,?)`,
			pending, m.ws, "p-"+slug, slug, "2026-12-01T00:00:00Z", link, "r-"+slug+"-"+open)
		res, err := exec.Run(t.Context(), pipeline.RunInput{PipelineID: "p-" + slug, WorkspaceID: m.ws, Mode: pipeline.ModeRun, RunIDOverride: "r-" + slug + "-" + open,
			TriggeredVia: pipeline.TriggeredViaAutomation, Inputs: map[string]any{"note": journalMark + open}, MetadataJSON: `{"` + chataudience.PendingIDKey + `":"` + pending + `"}`})
		if err != nil {
			t.Fatalf("%s %s: %v", slug, open, err)
		}
		var kept string
		_ = m.h.db.QueryRow(`SELECT value FROM pipeline_routine_state WHERE pipeline_id=? AND key='cursor'`, "p-"+slug).Scan(&kept)
		return res, kept
	}
	for slug, step := range last {
		add(slug, look+step)
		first, kept := run(slug, "0")
		if kept != "" || (first.Status == "COMPLETED") != (slug == "kept") {
			t.Errorf("%s: %s %q kept %q", slug, first.Status, first.ErrorMessage, kept)
		}
		if slug != "kept" && !strings.Contains(first.ErrorMessage, "would do this a second time") {
			t.Errorf("%s does not say why: %q", slug, first.ErrorMessage)
		}
		var warnings string
		if err := m.h.db.QueryRow(`SELECT warnings_json FROM pipeline_runs WHERE id=?`, first.RunID).Scan(&warnings); err != nil || strings.Count(warnings, "was not saved") != 1 || !strings.Contains(warnings, "The next run may go through the same data again") || strings.Contains(warnings, journalMark) {
			t.Errorf("%s warns: %s %v", slug, warnings, err)
		}
		next, kept := run(slug, "1")
		if next.Status != "COMPLETED" || kept != journalMark+"1" {
			t.Errorf("the next %s: %s %q kept %q", slug, next.Status, next.ErrorMessage, kept)
		}
		var told int
		if err := m.h.db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE title='Something new' AND source_id IN (?,?)`, first.RunID+":tell", next.RunID+":tell").Scan(&told); err != nil || told != 1 {
			t.Errorf("%s told it %d times: %v", slug, told, err)
		}
	}
	close(sent)
	count := map[string]int{}
	for request := range sent {
		count[request]++
	}
	if count["POST/post"] != 1 || count["POST/poster"] != 1 || len(actions.done) != 1 || len(agents.told) != 1 || count["GET/look"] != 2*len(last) {
		t.Errorf("went out: %v %v %v", count, actions.done, agents.told)
	}
}

// A repeated run whose beginning is gone, or cannot be read just now, counts as
// one of a closed event. A run a person started does not.
func TestRepeatedRunOfUnknownStartSendsNothing(t *testing.T) {
	m := newJournalReaders(t)
	var sent []string
	outside := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { sent = append(sent, r.URL.RawQuery) }))
	defer outside.Close()
	agents := &toldAgents{}
	h := NewPipelineHandler(m.h.db, newTestLogger(), agents, nil)
	h.SetRunStore(pipeline.NewRunStore(m.h.db))
	exec := h.newExecutor()
	exec.SetAllowPrivateHTTPForTesting(true)
	m.exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p-ask',?,'ask','ask',?,'h')`, m.ws,
		`{"dsl_version":"1.0","name":"ask","inputs":[{"name":"note","type":"string"}],"steps":[{"id":"send","type":"http","http":{"method":"GET","url":"`+outside.URL+`/?q={{ inputs.note }}"}}]}`)
	add := func(id, via, by, user string) {
		m.exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at,triggered_via,triggered_by_id,invoking_user_id) VALUES(?,?,'p-ask','ask','completed','run','2026-12-01T00:00:00Z',?,?,NULLIF(?,''))`, id, m.ws, via, by, user)
	}
	add("mine", "manual", "", "admin")
	add("called", "call_pipeline", "mine", "")
	add("orphan", "call_pipeline", "deleted-run", "")
	add("unplanned", "schedule", "deleted-schedule", "")
	add("unsaid", "", "", "")
	add("newer", "something_new", "", "admin")
	m.exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p-tell',?,'tell','tell',?,'h2')`, m.ws,
		`{"dsl_version":"1.0","name":"tell","inputs":[{"name":"note","type":"string"}],"steps":[{"id":"ask","type":"agent_run","agent_slug":"helper","prompt":"About {{ inputs.note }}"}]}`)
	approveStoredRoutines(t, m.h.db)
	try := func(of string) string {
		sent = nil
		in := pipeline.RunInput{PipelineID: "p-ask", WorkspaceID: m.ws, Mode: pipeline.ModeRun, InvokingUserID: "admin", TriggeredVia: pipeline.TriggeredViaManual, Inputs: map[string]any{"note": "x"}, ReplayOf: of, IsReplay: of != ""}
		res, err := exec.Run(t.Context(), in)
		if err != nil {
			t.Fatalf("repeat %q: %v", of, err)
		}
		if (res.Status == "COMPLETED") != (len(sent) == 1) {
			t.Errorf("repeat %q: %s %v", of, res.Status, sent)
		}
		return res.Status
	}
	for of, want := range map[string]string{"": "COMPLETED", "mine": "COMPLETED", "called": "COMPLETED", "orphan": "FAILED", "unplanned": "FAILED", "unsaid": "FAILED", "newer": "FAILED"} {
		if got := try(of); got != want {
			t.Errorf("repeat %q: %s, want %s", of, got, want)
		}
	}
	m.exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p-calls',?,'calls','calls',?,'h3')`, m.ws,
		`{"dsl_version":"1.0","name":"calls","inputs":[{"name":"note","type":"string"}],"steps":[{"id":"call","type":"call_pipeline","pipeline_slug":"tell","inputs":{"note":"{{ inputs.note }}"}}]}`)
	approveStoredRoutines(t, m.h.db)
	// The agent is not asked either, and a planned run whose schedule is gone is
	// no better when it runs itself than when it is repeated.
	for name, c := range map[string]struct {
		in    pipeline.RunInput
		calls int
	}{
		"a call in a repeat": {pipeline.RunInput{PipelineID: "p-calls", TriggeredVia: pipeline.TriggeredViaManual, InvokingUserID: "admin", ReplayOf: "orphan", IsReplay: true}, 0},
		"a person's call":    {pipeline.RunInput{PipelineID: "p-calls", TriggeredVia: pipeline.TriggeredViaManual, InvokingUserID: "admin"}, 1},
		"a repeat of it":     {pipeline.RunInput{TriggeredVia: pipeline.TriggeredViaManual, InvokingUserID: "admin", ReplayOf: "orphan", IsReplay: true}, 0},
		"a lost schedule":    {pipeline.RunInput{TriggeredVia: pipeline.TriggeredViaSchedule, TriggeredByID: "deleted-schedule"}, 0},
		"an unknown start":   {pipeline.RunInput{TriggeredVia: "something_new", InvokingUserID: "admin"}, 0},
		"a person's own run": {pipeline.RunInput{TriggeredVia: pipeline.TriggeredViaManual, InvokingUserID: "admin"}, 1},
	} {
		agents.told = nil
		if c.in.PipelineID == "" {
			c.in.PipelineID = "p-tell"
		}
		c.in.WorkspaceID, c.in.Mode, c.in.Inputs = m.ws, pipeline.ModeRun, map[string]any{"note": "x"}
		res, err := exec.Run(t.Context(), c.in)
		if err != nil || len(agents.told) != c.calls || (res.Status == "COMPLETED") != (c.calls > 0) {
			t.Errorf("%s: agent asked %d times, %+v %v", name, len(agents.told), res, err)
		}
	}
	m.exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at,triggered_via,triggered_by_id,inputs_json) VALUES('stopped',?,'p-tell','tell','running','run','2026-12-01T00:00:00Z','schedule','deleted-schedule','{"note":"x"}')`, m.ws)
	agents.told = nil
	if _, _, err := exec.ResumeInterruptedRuns(t.Context(), newTestLogger()); err != nil {
		t.Fatal(err)
	}
	var status, reason string
	for deadline := time.Now().Add(20 * time.Second); status != "failed" && status != "completed" && status != "interrupted" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		_ = m.h.db.QueryRow(`SELECT status,COALESCE(error_message,'') FROM pipeline_runs WHERE id='stopped'`).Scan(&status, &reason)
	}
	if len(agents.told) != 0 || !strings.Contains(reason, "it is not known what started this run") {
		t.Errorf("a resumed one: %s %q, agent asked %d times", status, reason, len(agents.told))
	}
	m.exec(`ALTER TABLE pending_runs RENAME TO pending_runs_away`)
	for of, want := range map[string]string{"": "COMPLETED", "mine": "FAILED"} {
		if got := try(of); got != want {
			t.Errorf("repeat %q without an answer: %s, want %s", of, got, want)
		}
	}
}
