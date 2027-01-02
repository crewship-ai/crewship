package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// chatRuns starts routines the way an agent does from a chat.
type chatRuns struct {
	*journalReaders
	h       *PipelineHandler
	exec    *pipeline.Executor
	store   *pipeline.SQLWaitpointStore
	actions *recordedActions
	agents  *toldAgents
	url     string
	mu      sync.Mutex
	sent    []string
}

func newChatRuns(t *testing.T) *chatRuns {
	c := &chatRuns{journalReaders: newJournalReaders(t), actions: &recordedActions{}, agents: &toldAgents{}}
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.sent = append(c.sent, r.URL.Path+"?"+r.URL.RawQuery+" "+r.Header.Get("X-Note")+" "+string(body))
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, strings.Replace(c.url, "127.0.0.1", "127.0.0.2", 1)+"/elsewhere", http.StatusTemporaryRedirect)
		case "/moved":
			http.Redirect(w, r, "/elsewhere", http.StatusPermanentRedirect)
		}
	}))
	t.Cleanup(outside.Close)
	c.url = outside.URL
	c.store = pipeline.NewSQLWaitpointStore(c.journalReaders.h.db)
	c.h = NewPipelineHandler(c.journalReaders.h.db, newTestLogger(), c.agents, nil)
	c.h.SetRunStore(pipeline.NewRunStore(c.journalReaders.h.db))
	c.h.SetWaitpointStore(c.store)
	c.h.crewshipActions = c.actions
	c.h.SetScriptRunner(c.actions)
	c.exec = c.h.newExecutor()
	c.exec.SetAllowPrivateHTTPForTesting(true)
	// The network rules of the crew are not what stops anything here.
	c.exec1(`UPDATE crews SET network_mode='restricted',allowed_domains='["127.0.0.1","127.0.0.2"]' WHERE id='jr-crew'`)
	// The manager talks to the agent in a chat of their own, the author in theirs.
	for chat, person := range map[string]string{"managers": "manager", "authors": "author"} {
		c.exec1(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,origin) VALUES(?,?,'jr-agent',?,'private','UI')`, chat, c.ws, person)
		c.ask("asked-in-"+chat, chat, person)
	}
	return c
}

// ask stores that the person asked for something in the chat just now.
func (c *chatRuns) ask(id, chat, person string) string {
	c.Helper()
	live, err := chataudience.CaptureTrustedQuery(c.Context(), c.journalReaders.h.db, chat, person, nil)
	if err != nil || live == nil {
		c.Fatal(chat, live, err)
	}
	receipt, _ := json.Marshal(live)
	c.exec1(`INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES(?,?,?,?,'m',?,'2026-01-01T00:00:00Z')`, id, c.ws, "run-"+id, chat, string(receipt))
	return id
}

func (c *chatRuns) exec1(query string, args ...any) {
	c.Helper()
	c.journalReaders.exec(query, args...)
}

func (c *chatRuns) routine(slug, steps string) {
	c.exec1(`INSERT INTO pipelines(id,author_crew_id,workspace_id,slug,name,definition_json,definition_hash) VALUES(?,'jr-crew',?,?,?,?,?)`, "p-"+slug, c.ws, slug, slug,
		`{"dsl_version":"1.0","name":"`+slug+`","inputs":[{"name":"note","type":"string"}],"steps":[`+steps+`]}`, "h-"+slug)
	approveStoredRoutines(c.T, c.journalReaders.h.db)
}

// start stores the run as the agent route does and runs it.
func (c *chatRuns) start(slug, origin, note string) *pipeline.RunResult {
	c.Helper()
	res, err := c.exec.Run(c.Context(), pipeline.RunInput{PipelineID: "p-" + slug, WorkspaceID: c.ws, Mode: pipeline.ModeRun, InvokingCrewID: "jr-crew", InvokingAgentID: "jr-agent",
		TriggeredVia: pipeline.TriggeredViaCallPipeline, ChatOriginID: origin, Inputs: map[string]any{"note": note}})
	if err != nil {
		c.Fatalf("%s: %v", slug, err)
	}
	return res
}

// card is the open question of a run.
func (c *chatRuns) card(run string) (token, body, user, role string) {
	_ = c.journalReaders.h.db.QueryRow(`SELECT w.token,COALESCE(i.body_md,''),COALESCE(i.target_user_id,''),COALESCE(i.target_role,'') FROM pipeline_waitpoints w JOIN inbox_items i ON i.source_id=w.token WHERE w.pipeline_run_id=? AND w.status='pending'`, run).Scan(&token, &body, &user, &role)
	return
}

// decide answers for the manager and goes on with the executor of the test, which
// may reach a server on this computer.
func (c *chatRuns) decide(run, token string, yes bool) {
	c.Helper()
	if err := c.store.Decide(c.Context(), c.ws, token, yes, pipeline.WaitpointDecider{Kind: pipeline.DeciderUser, ID: "manager"}, ""); err != nil {
		c.Fatal(err)
	}
	c.exec.ResumeAfterApproval(run, newTestLogger())
}

func (c *chatRuns) answer(user, token string, yes bool) int {
	c.Helper()
	body := `{"approved":false}`
	if yes {
		body = `{"approved":true}`
	}
	r := withWorkspaceUser(httptest.NewRequestWithContext(c.Context(), http.MethodPost, "/x", strings.NewReader(body)), user, c.ws, c.roles[user])
	r.SetPathValue("token", token)
	rr := httptest.NewRecorder()
	c.h.ApproveWaitpoint(rr, r)
	return rr.Code
}

// end waits for a parked run to finish or to ask again.
func (c *chatRuns) end(run, answered string) (status, reason string) {
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		_ = c.journalReaders.h.db.QueryRow(`SELECT status,COALESCE(error_message,'') FROM pipeline_runs WHERE id=?`, run).Scan(&status, &reason)
		if status == "completed" || status == "failed" || status == "interrupted" {
			return
		}
		if token, _, _, _ := c.card(run); status == "waiting" && token != "" && token != answered {
			return
		}
	}
	c.Fatalf("%s stays %s", run, status)
	return
}

func (c *chatRuns) went() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.actions.mu.Lock()
	defer c.actions.mu.Unlock()
	return strings.Join(append(append([]string{}, c.sent...), c.actions.done...), "\n")
}

func (c *chatRuns) request(id, path, body, more string) string {
	return `{"id":"` + id + `","type":"http","retry":{"max_attempts":3,"backoff":{"min_ms":1,"max_ms":1}},"http":{"method":"POST","url":"` + c.url + path + `","headers":{"X-Note":"n"},"body":"` + body + `"` + more + `}}`
}

// Text from a chat leaves it only after the person who asked for the run has seen
// where it goes and what it is. The same person is the only one to decide.
func TestTextFromAChatIsSentOnlyWithTheAskersAnswer(t *testing.T) {
	t.Parallel()
	c := newChatRuns(t)
	copied := `{"id":"copy","type":"transform","transform":{"input":"{{ inputs.note }}","expression":"."}}`
	c.routine("post", c.request("send", "/post", "{{ inputs.note }}", ""))
	c.routine("derived", copied+`,`+c.request("send", "/derived?q={{ steps.copy.output }}", "", ""))
	c.routine("file", `{"id":"send","type":"crewship","action":"issue.create","args":{"title":"New","labels":["{{ inputs.note }}"]}}`)
	where := map[string]string{"post": "POST " + c.url + "/post", "derived": "POST " + c.url + "/derived?q=mark-derived", "file": "Crewship, issue.create"}
	for _, slug := range []string{"post", "derived", "file"} {
		mark := "mark-" + slug
		res := c.start(slug, "asked-in-managers", mark)
		token, body, user, role := c.card(res.RunID)
		if token == "" || user != "manager" || role != "" || !strings.Contains(body, where[slug]) || !strings.Contains(body, mark) {
			t.Fatalf("%s asks %q/%q: %q (%s %s)", slug, user, role, body, res.Status, res.ErrorMessage)
		}
		if outside := strings.Contains(body, "outside Crewship"); outside != (slug != "file") || outside == strings.Contains(body, "Everybody in this workspace") {
			t.Errorf("%s says who reads it: %s", slug, body)
		}
		if strings.Contains(c.went(), mark) {
			t.Fatalf("%s sent before the answer", slug)
		}
		// Others may read the run, not what is about to be sent.
		for _, user := range []string{"manager", "admin", "member"} {
			rr := httptest.NewRecorder()
			c.h.ListPendingWaitpoints(rr, c.journalReaders.request(t.Context(), user, "/x"))
			if !strings.Contains(rr.Body.String(), token) || strings.Contains(rr.Body.String(), mark) != (user == "manager") {
				t.Errorf("%s: the list for %s: %s", slug, user, rr.Body.String())
			}
		}
		for _, other := range []string{"admin", "member", "author", "viewer"} {
			if code := c.answer(other, token, true); code != http.StatusForbidden {
				t.Errorf("%s: %s may decide: %d", slug, other, code)
			}
		}
		if slug != "file" {
			c.decide(res.RunID, token, true)
		} else if code := c.answer("manager", token, true); code != http.StatusOK {
			t.Fatalf("the answer through the API: %d", code)
		}
		if status, reason := c.end(res.RunID, token); status != "completed" || strings.Count(c.went(), mark) != 1 {
			t.Errorf("%s: %s %q sent %s", slug, status, reason, c.went())
		}
	}
	// The card goes with the right to decide: a lower role or a chat of somebody
	// else takes it away, each on its own.
	inbox := NewInboxHandler(c.journalReaders.h.db, newTestLogger(), nil)
	for _, lose := range []string{"", `UPDATE workspace_members SET role='MEMBER' WHERE id='m-manager'`, `UPDATE chats SET created_by='author' WHERE id='managers'`} {
		readable := lose == ""
		if !readable {
			c.exec1(lose)
		}
		rr := httptest.NewRecorder()
		inbox.List(rr, c.journalReaders.request(t.Context(), "manager", "/x?state=all"))
		if strings.Contains(rr.Body.String(), "mark-post") != readable {
			t.Errorf("after %q: %s", lose, rr.Body.String())
		}
		c.exec1(`UPDATE workspace_members SET role='MANAGER' WHERE id='m-manager'`)
		c.exec1(`UPDATE chats SET created_by='manager' WHERE id='managers'`)
	}
	res := c.start("post", c.ask("again", "managers", "manager"), "mark-no")
	token, _, _, _ := c.card(res.RunID)
	c.decide(res.RunID, token, false)
	if status, reason := c.end(res.RunID, token); status != "failed" || !strings.Contains(reason, "did not agree") || strings.Contains(c.went(), "mark-no") {
		t.Errorf("a no: %s %q", status, reason)
	}
	// An owner or admin sees nothing of it in their own Inbox.
	var seen int
	if err := c.journalReaders.h.db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE title='Send text from a private chat?' AND (target_user_id IS NOT 'manager' OR COALESCE(target_role,'')<>'')`).Scan(&seen); err != nil || seen != 0 {
		t.Errorf("%d cards for others: %v", seen, err)
	}
}

// Each sending is its own question, and a step that is told no value asks none.
func TestEachSendingFromAChatIsAskedAlone(t *testing.T) {
	t.Parallel()
	c := newChatRuns(t)
	c.routine("two", c.request("one", "/one", "{{ inputs.note }}", "")+`,`+c.request("fixed", "/fixed", "ran", "")+`,`+c.request("two", "/two", "{{ inputs.note }}", ""))
	res := c.start("two", "asked-in-managers", "mark")
	first, body, _, _ := c.card(res.RunID)
	if !strings.Contains(body, "/one") {
		t.Fatalf("first card: %q %s", body, res.ErrorMessage)
	}
	c.decide(res.RunID, first, true)
	if status, reason := c.end(res.RunID, first); status != "waiting" {
		t.Fatalf("the second is not asked: %s %s", status, reason)
	}
	second, body, _, _ := c.card(res.RunID)
	if !strings.Contains(body, "/two") || strings.Contains(c.went(), "/two") || !strings.Contains(c.went(), "/fixed") {
		t.Errorf("second card %q, sent %s", body, c.went())
	}
	c.decide(res.RunID, second, true)
	if status, _ := c.end(res.RunID, second); status != "completed" || strings.Count(c.went(), "/one") != 1 || strings.Count(c.went(), "/two") != 1 {
		t.Errorf("%s, sent %s", status, c.went())
	}
}

// Without a person who may both share the chat and act for the workspace nothing
// is sent, whether that is known at the start or only after the answer.
func TestTextFromAChatStaysWithoutTheRight(t *testing.T) {
	t.Parallel()
	c := newChatRuns(t)
	c.routine("post", c.request("send", "/post", "{{ inputs.note }}", ""))
	c.routine("outer", `{"id":"call","type":"call_pipeline","pipeline_slug":"post","inputs":{"note":"{{ inputs.note }}"}}`)
	for origin, slug := range map[string]string{"asked-in-authors": "outer", "": "post"} {
		res := c.start(slug, origin, "mark")
		why := "nobody who may share that chat"
		if origin == "asked-in-authors" {
			why = "Only an owner, admin or manager can agree"
		}
		if token, _, _, _ := c.card(res.RunID); res.Status != "FAILED" || token != "" || !strings.Contains(res.ErrorMessage, why) {
			t.Errorf("%q: %s %q", origin, res.Status, res.ErrorMessage)
		}
	}
	for name, change := range map[string][2]string{
		"demoted":    {`UPDATE workspace_members SET role='MEMBER' WHERE id='m-manager'`, `UPDATE workspace_members SET role='MANAGER' WHERE id='m-manager'`},
		"suspended":  {`UPDATE users SET suspended_at='2026-01-01T00:00:00Z' WHERE id='manager'`, `UPDATE users SET suspended_at=NULL WHERE id='manager'`},
		"restricted": {`UPDATE workspace_members SET access_mode='restricted' WHERE id='m-manager'`, `UPDATE workspace_members SET access_mode='trusted' WHERE id='m-manager'`},
	} {
		res := c.start("post", c.ask("before-"+name, "managers", "manager"), "mark")
		token, _, _, _ := c.card(res.RunID)
		c.exec1(change[0])
		if code := c.answer("manager", token, true); code != http.StatusForbidden {
			t.Errorf("%s may answer: %d", name, code)
		}
		c.exec1(change[1])
		// The answer was given in time, the right is lost before it is sent.
		if err := c.store.Decide(t.Context(), c.ws, token, true, pipeline.WaitpointDecider{Kind: pipeline.DeciderUser, ID: "manager"}, ""); err != nil {
			t.Fatal(name, err)
		}
		c.exec1(change[0])
		c.exec.ResumeAfterApproval(res.RunID, newTestLogger())
		if status, _ := c.end(res.RunID, token); status == "completed" || status == "waiting" {
			t.Errorf("%s: %s", name, status)
		}
		c.exec1(change[1])
	}
	if got := c.went(); got != "" {
		t.Errorf("sent: %s", got)
	}
}

// The agreed address is the only one: a redirect elsewhere is not followed. A hook
// cannot ask, a script would get everything, and a routine keeps no such value.
func TestWhatCannotAskSendsNothingFromAChat(t *testing.T) {
	t.Parallel()
	c := newChatRuns(t)
	var res *pipeline.RunResult
	for _, path := range []string{"away", "moved"} {
		c.routine(path, c.request("send", "/"+path, "{{ inputs.note }}", ""))
		res = c.start(path, "asked-in-managers", "mark")
		token, _, _, _ := c.card(res.RunID)
		c.decide(res.RunID, token, true)
		if status, reason := c.end(res.RunID, token); status != "failed" || !strings.Contains(reason, "another address") || strings.Contains(c.went(), "/elsewhere") {
			t.Errorf("a redirect %s: %s %q %s", path, status, reason, c.went())
		}
	}
	c.routine("script", `{"id":"count","type":"script","script":{"path":"scripts/count.sh"}}`)
	if res := c.start("script", "asked-in-managers", "mark"); res.Status != "FAILED" || !strings.Contains(res.ErrorMessage, "this script would get it") || len(c.actions.done) != 0 {
		t.Errorf("a script: %s %q %v", res.Status, res.ErrorMessage, c.actions.done)
	}
	c.routine("hook", `{"id":"copy","type":"transform","transform":{"input":"{{ inputs.note }}","expression":"."},"hooks":{"before":`+c.request("tell", "/hook", "{{ inputs.note }}", "")+`}}`)
	if res := c.start("hook", "asked-in-managers", "mark"); res.Status != "FAILED" || !strings.Contains(res.ErrorMessage, "a hook cannot ask") || strings.Contains(c.went(), "/hook") {
		t.Errorf("a hook: %s %q %s", res.Status, res.ErrorMessage, c.went())
	}
	c.routine("keep", `{"id":"copy","type":"transform","transform":{"input":"{{ inputs.note }}","expression":"."},"state_write":{"cursor":"{{ steps.copy.output }}"}},
		{"id":"tell","type":"notify","notify":{"to":"workspace","title":"About {{ inputs.note }}","body":"It says {{ inputs.note }}"}}`)
	res = c.start("keep", "asked-in-managers", "mark-kept")
	var kept, told int
	var warnings string
	db := c.journalReaders.h.db
	_ = db.QueryRow(`SELECT COUNT(*) FROM pipeline_routine_state WHERE pipeline_id='p-keep'`).Scan(&kept)
	_ = db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE title||COALESCE(body_md,'') LIKE '%mark-kept%'`).Scan(&told)
	_ = db.QueryRow(`SELECT warnings_json FROM pipeline_runs WHERE id=?`, res.RunID).Scan(&warnings)
	if res.Status != "COMPLETED" || kept != 0 || told != 0 || !strings.Contains(warnings, "comes from a chat") {
		t.Errorf("kept %d, told %d, warns %s: %s %q", kept, told, warnings, res.Status, res.ErrorMessage)
	}
}

// AgentAccess makes every agent of the test one that can be looked up, in a crew
// as the server looks it up.
func (a *toldAgents) AgentAccess(_ context.Context, _, crewID, slug string) (pipeline.AgentAccess, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if crewID == "" {
		return pipeline.AgentAccess{}, errors.New("workspace_id + author_crew_id + agent_slug required")
	}
	id := map[string]string{"asked": "jr-agent"}[slug]
	if id == "" {
		id = "id-" + slug
	}
	return pipeline.AgentAccess{ID: id, Name: "Agent " + slug, CrewName: "Crew " + crewID, Hash: slug + a.access}, nil
}

func (a *toldAgents) heard() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.Join(a.told, "\n")
}

func (c *chatRuns) agent(id, slug, prompt, more string) string {
	return `{"id":"` + id + `","type":"agent_run","agent_slug":"` + slug + `","prompt":"` + prompt + `"` + more + `}`
}

// Before the first agent is told, one card names all of them and what they get,
// also the one that was asked in the chat.
func TestAgentsAreToldAfterOneAnswer(t *testing.T) {
	t.Parallel()
	c := newChatRuns(t)
	graded := `,"outcomes":{"grader_agent_slug":"judge","criteria":[{"name":"short","rule":"is short"}]}`
	c.routine("inner", c.agent("deep", "helper", "Deep {{ inputs.note }}", ""))
	c.routine("all", c.agent("own", "asked", "Own {{ inputs.note }}", "")+`,`+c.agent("sum", "writer", "Sum {{ steps.own.output }}", graded)+`,
		{"id":"call","type":"call_pipeline","pipeline_slug":"inner","if":"yes","inputs":{"note":"{{ steps.sum.output }}"}},
		{"id":"each","type":"foreach","foreach":{"items":"[\"{{ inputs.note }}\"]","steps":[`+c.agent("one", "reader", "One {{ inputs.item }}", "")+`]}}`)
	res := c.start("all", "asked-in-managers", "mark")
	token, body, user, _ := c.card(res.RunID)
	if token == "" || user != "manager" {
		t.Fatalf("no card: %s %q", res.Status, res.ErrorMessage)
	}
	for _, want := range []string{"`Agent asked`", "`Agent writer`", "Gets: `result of step own`", "`Agent judge`", "checks the result `sum`. Gets: `input note`, `result of step sum`", "`Agent helper`", "of the routine `inner`", "Only if its condition is met", "`Agent reader`", "Once for each item", "not written yet", "without asking you again", "mark"} {
		if !strings.Contains(body, want) {
			t.Errorf("the card lacks %q", want)
		}
	}
	if c.agents.heard() != "" {
		t.Errorf("before the answer: %q\n%s", c.agents.heard(), body)
	}
	c.decide(res.RunID, token, true)
	if status, reason := c.end(res.RunID, token); status != "completed" {
		t.Fatalf("%s %q", status, reason)
	}
	var cards int
	_ = c.journalReaders.h.db.QueryRow(`SELECT COUNT(*) FROM pipeline_waitpoints WHERE pipeline_run_id=?`, res.RunID).Scan(&cards)
	if heard := c.agents.heard(); cards != 1 || !strings.Contains(heard, "Own mark") || !strings.Contains(heard, "Sum ") || !strings.Contains(heard, "output grader") || !strings.Contains(heard, "Deep ") || !strings.Contains(heard, "One mark") {
		t.Errorf("%d cards, heard %q", cards, heard)
	}
}

// Without the right, or with a no, no agent hears anything. When an agent
// changes after the answer, the person is asked again.
func TestAgentsAreNotToldWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	c := newChatRuns(t)
	c.routine("tell", c.agent("sum", "writer", "Sum {{ inputs.note }}", `,"on_fail":"escalate_tier"`))
	c.routine("own", c.agent("sum", "asked", "Own {{ inputs.note }}", ""))
	c.routine("fixed", c.agent("sum", "writer", "Say hello", ""))
	for _, origin := range []string{"asked-in-authors", ""} {
		if res := c.start("tell", origin, "mark"); res.Status != "FAILED" || c.agents.heard() != "" {
			t.Errorf("%q: %s heard %q", origin, res.Status, c.agents.heard())
		}
	}
	res := c.start("tell", "asked-in-managers", "mark")
	token, _, _, _ := c.card(res.RunID)
	c.decide(res.RunID, token, false)
	if status, _ := c.end(res.RunID, token); status != "failed" || c.agents.heard() != "" {
		t.Errorf("a no: %s heard %q", status, c.agents.heard())
	}
	res = c.start("tell", "asked-in-managers", "mark")
	token, _, _, _ = c.card(res.RunID)
	c.agents.mu.Lock()
	c.agents.access = "-more-tools"
	c.agents.mu.Unlock()
	c.decide(res.RunID, token, true)
	status, _ := c.end(res.RunID, token)
	again, _, _, _ := c.card(res.RunID)
	if status != "waiting" || again == "" || again == token || c.agents.heard() != "" {
		t.Fatalf("a changed agent: %s, asked again %v, heard %q", status, again != token, c.agents.heard())
	}
	// It changes once more, between the answer and the call.
	c.agents.mu.Lock()
	c.agents.next = "-and-more"
	c.agents.mu.Unlock()
	c.decide(res.RunID, again, true)
	status, _ = c.end(res.RunID, again)
	if third, _, _, _ := c.card(res.RunID); status != "waiting" || third == again || c.agents.heard() != "" {
		t.Fatalf("a change at the last moment: %s heard %q", status, c.agents.heard())
	}
	// A member cannot agree, not even about the agent they asked. Fixed text needs
	// no answer.
	if res := c.start("own", "asked-in-authors", "mark"); res.Status != "FAILED" || c.agents.heard() != "" || !strings.Contains(res.ErrorMessage, "Only an owner, admin or manager") {
		t.Errorf("own: %s %q heard %q", res.Status, res.ErrorMessage, c.agents.heard())
	}
	if res := c.start("fixed", "asked-in-authors", "mark"); res.Status != "COMPLETED" || !strings.Contains(c.agents.heard(), "Say hello") {
		t.Errorf("fixed: %s %q heard %q", res.Status, res.ErrorMessage, c.agents.heard())
	}
}

// An agent with fixed text works without being on the card. The one that checks
// its result gets the inputs and is.
func TestOnlyTheCheckerOfFixedTextIsAskedAbout(t *testing.T) {
	t.Parallel()
	c := newChatRuns(t)
	c.routine("fixed", c.agent("sum", "writer", "Say hello", `,"outcomes":{"grader_agent_slug":"judge","criteria":[{"name":"short","rule":"is short"}]}`))
	res := c.start("fixed", "asked-in-managers", "mark")
	token, body, _, _ := c.card(res.RunID)
	if token == "" || strings.Contains(body, "Agent writer") || !strings.Contains(body, "Agent judge") || c.agents.heard() != "" {
		t.Fatalf("%s %q heard %q\n%s", res.Status, res.ErrorMessage, c.agents.heard(), body)
	}
	c.decide(res.RunID, token, true)
	if status, reason := c.end(res.RunID, token); status != "completed" || !strings.Contains(c.agents.heard(), "Say hello") || !strings.Contains(c.agents.heard(), "output grader") {
		t.Errorf("%s %q heard %q", status, reason, c.agents.heard())
	}
}

// The answer is about the called routines as they were. What was agreed to goes on,
// the changed one is another question, and a step of the old one that comes after
// the change stops: it is on no card.
func TestAChangedCalledRoutineIsAskedAboutAgain(t *testing.T) {
	t.Parallel()
	const call = `{"id":"ID","type":"call_pipeline","pipeline_slug":"inner","inputs":{"note":"{{ inputs.note }}"}}`
	for _, twoSteps := range []bool{false, true} {
		c := newChatRuns(t)
		inner, outer := c.agent("deep", "helper", "Deep {{ inputs.note }}", ""), strings.Replace(call, "ID", "one", 1)
		if twoSteps {
			inner += "," + c.agent("then", "helper", "Then {{ inputs.note }}", "")
		} else {
			outer += "," + strings.Replace(call, "ID", "two", 1)
		}
		c.routine("inner", inner)
		c.routine("outer", outer)
		done := make(chan *pipeline.RunResult, 1)
		go func() { done <- c.start("outer", "asked-in-managers", "mark") }()
		decide := func(yes bool) (token string) {
			for deadline := time.Now().Add(20 * time.Second); token == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				_ = c.journalReaders.h.db.QueryRow(`SELECT token FROM pipeline_waitpoints WHERE status='pending' AND instr(step_id,'#send:')>0`).Scan(&token)
			}
			if yes {
				c.exec1(`UPDATE pipelines SET definition_json=replace(definition_json,'Deep ','Deeper ') WHERE id='p-inner'`)
			}
			if err := c.store.Decide(t.Context(), c.ws, token, yes, pipeline.WaitpointDecider{Kind: pipeline.DeciderUser, ID: "manager"}, ""); err != nil {
				t.Error(err)
			}
			return
		}
		decide(true)
		want := "was changed while it runs"
		if !twoSteps {
			decide(false)
			want = "did not agree"
		}
		if res := <-done; res.Status != "FAILED" || !strings.Contains(res.ErrorMessage, want) || c.agents.heard() != "Deep mark" {
			t.Errorf("two steps %v: %s %q heard %q", twoSteps, res.Status, res.ErrorMessage, c.agents.heard())
		}
	}
}

// heldActions waits for the crew's own approval as well.
type heldActions struct {
	recordedActions
}

func (a *heldActions) Do(ctx context.Context, req pipeline.CrewshipRequest) (string, error) {
	if req.ApprovalToken == "" {
		return "", &pipeline.CrewshipApprovalRequired{Verb: req.Verb, Action: "issue_write", Level: "strict", CrewID: req.CrewID, Decision: "inbox_approve"}
	}
	return a.recordedActions.Do(ctx, req)
}

// The right to share the chat is lost while a called routine waits for somebody
// else's approval.
func TestTheAnswerIsCheckedAgainAfterASecondWait(t *testing.T) {
	t.Parallel()
	for _, lost := range []bool{false, true} {
		c := newChatRuns(t)
		var owner string
		for user, role := range c.roles {
			if role == "OWNER" && user != "outsider" {
				owner = user
			}
		}
		held := &heldActions{}
		c.h.crewshipActions = held
		c.exec = c.h.newExecutor()
		c.routine("file", `{"id":"send","type":"crewship","action":"issue.create","args":{"title":"{{ inputs.note }}"}}`)
		c.routine("outer", `{"id":"call","type":"call_pipeline","pipeline_slug":"file","inputs":{"note":"{{ inputs.note }}"}}`)
		// An admin repeats the run of the manager: now they decide, and the proof of
		// what the manager asked for says nothing about them.
		c.exec1(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at,triggered_via,chat_origin_id,invoking_agent_id) VALUES('first',?,'p-outer','outer','failed','run','2026-12-01T00:00:00Z','call_pipeline','asked-in-managers','jr-agent')`, c.ws)
		done := make(chan *pipeline.RunResult, 1)
		go func() {
			res, err := c.exec.Run(c.Context(), pipeline.RunInput{PipelineID: "p-outer", WorkspaceID: c.ws, Mode: pipeline.ModeRun, InvokingUserID: "admin", InvocationAuthority: pipeline.RoutineBatchAuthority,
				TriggeredVia: pipeline.TriggeredViaManual, TriggeredByID: "first", ReplayOf: "first", IsReplay: true, ChatOriginID: "asked-in-managers", Inputs: map[string]any{"note": "mark"}})
			if err != nil {
				t.Error(err)
			}
			done <- res
		}()
		next := func(like string) (token string) {
			for deadline := time.Now().Add(20 * time.Second); token == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				_ = c.journalReaders.h.db.QueryRow(`SELECT token FROM pipeline_waitpoints WHERE status='pending' AND instr(step_id,?)>0`, like).Scan(&token)
			}
			return
		}
		if err := c.store.Decide(t.Context(), c.ws, next("#send:"), true, pipeline.WaitpointDecider{Kind: pipeline.DeciderUser, ID: "admin"}, ""); err != nil {
			t.Fatal(err)
		}
		second := next("#approval:")
		if lost {
			c.exec1(`UPDATE workspace_members SET role='MANAGER' WHERE id='m-admin'`)
		}
		if err := c.store.Decide(t.Context(), c.ws, second, true, pipeline.WaitpointDecider{Kind: pipeline.DeciderUser, ID: owner}, ""); err != nil {
			t.Fatal(err)
		}
		if res := <-done; (res.Status == "COMPLETED") == lost || (len(held.done) == 0) != lost {
			t.Errorf("lost %v: %s %q did %v", lost, res.Status, res.ErrorMessage, held.done)
		}
	}
}
