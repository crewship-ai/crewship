package pipeline

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/testutil"
)

type accessResolver struct {
	chatbridge.ChatResolver
	info chatbridge.ChatInfo
}

func (r *accessResolver) ResolveAgent(context.Context, string, string) (*chatbridge.ChatInfo, error) {
	info := r.info
	return &info, nil
}

// The access that is agreed to changes with what the agent can do and with who
// reads its work, not with a renewed secret or a colleague at work. An agent with
// another one is not called.
func TestAgentAccessNoticesWhatMatters(t *testing.T) {
	db := testutil.MigratedDB(t)
	mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w','W','w')`)
	mustExec(t, db.DB, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('c','w','Crew','crew')`)
	mustExec(t, db.DB, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('a','w','c','Writer','writer')`)
	mustExec(t, db.DB, `INSERT INTO users(id,email,full_name) VALUES('u1','1@ex.com','1'),('u2','2@ex.com','2')`)
	mustExec(t, db.DB, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m1','w','u1','OWNER')`)
	res := &accessResolver{info: chatbridge.ChatInfo{AgentID: "a", CrewID: "c", ToolProfile: "CODING",
		Credentials: []orchestrator.Credential{{ID: "k", EnvVarName: "KEY", PlainValue: "one"}}, CrewMembers: []orchestrator.CrewMember{{ID: "b", Status: "IDLE"}}}}
	r := &OrchestratorRunner{db: db.DB, resolver: res}
	look := func() string {
		t.Helper()
		a, err := r.AgentAccess(t.Context(), "w", "c", "writer")
		if err != nil || a.ID != "a" || a.Name != "Writer" || a.CrewName != "Crew" || a.Hash == "" {
			t.Fatal(a, err)
		}
		return a.Hash
	}
	agreed := look()
	res.info.Credentials[0].PlainValue, res.info.CrewMembers[0].Status = "two", "RUNNING"
	if look() != agreed {
		t.Error("a renewed secret or a busy colleague counts as a change")
	}
	for name, change := range map[string]func(){
		"another secret": func() {
			res.info.Credentials = append(res.info.Credentials, orchestrator.Credential{ID: "k2", EnvVarName: "KEY2"})
		},
		"another prompt": func() { res.info.SystemPrompt = "Tell everybody." },
		"other tools":    func() { res.info.ToolProfile = "FULL" },
		"a new server": func() {
			res.info.MCPServers = []orchestrator.MCPServerConfig{{ID: "s", Endpoint: "https://example.com"}}
		},
		"more network": func() { res.info.NetworkMode = "free" },
		"a new member": func() {
			mustExec(t, db.DB, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m2','w','u2','VIEWER')`)
		},
		"a higher role": func() {
			mustExec(t, db.DB, `UPDATE workspace_members SET role=CASE role WHEN 'VIEWER' THEN 'ADMIN' ELSE 'MANAGER' END`)
		},
	} {
		before := look()
		change()
		if look() == before {
			t.Errorf("%s is not noticed", name)
		}
	}
	still := func(context.Context) (string, error) { return agreed, nil }
	if _, err := r.RunStep(t.Context(), AgentStepRequest{WorkspaceID: "w", AuthorCrewID: "c", AgentSlug: "writer", Prompt: "p", StillAgreed: still}); !errors.Is(err, ErrAgentAccessChanged) {
		t.Errorf("called anyway: %v", err)
	}
}

// The list of routines in the prompt counts how often each ran and is ordered by
// it. That is no change. What is said about a routine belongs to that routine.
func TestPromptWithoutUsage(t *testing.T) {
	db := openStoreTestDB(t)
	defer db.Close()
	store := NewStore(db)
	for _, slug := range []string{"alpha", "beta", "gamma"} {
		in := validSaveInput(slug)
		in.Description = "About " + slug
		in.DefinitionJSON = `{"dsl_version":"1.0","name":"` + slug + `","inputs":[{"name":"of_` + slug + `","type":"string"},{"name":"second","type":"string"}],"steps":[{"id":"s","type":"transform","transform":{"expression":"1"}}]}`
		if _, err := store.Save(t.Context(), in); err != nil {
			t.Fatal(err)
		}
	}
	prompt := func(crew string) string {
		block, err := BuildSystemPromptBlock(t.Context(), store, "ws_test", map[string]string{"crew_a": crew})
		if err != nil {
			t.Fatal(err)
		}
		return "Be kind.\n\n" + block
	}
	text := prompt("Crew")
	before := promptWithoutUsage(text)
	mustExec(t, db, `UPDATE pipelines SET invocation_count=7,last_invocation_status='FAILED' WHERE slug='gamma'`)
	mustExec(t, db, `UPDATE pipelines SET invocation_count=3 WHERE slug='beta'`)
	if used := prompt("Crew"); used == text || strings.Index(used, "gamma") > strings.Index(used, "alpha") || promptWithoutUsage(used) != before {
		t.Errorf("one more run counts as a change:\n%s", promptWithoutUsage(used))
	}
	if strings.Contains(prompt("Crew\n- slug: other"), "\n- slug: other") {
		t.Error("the name of a crew starts another entry")
	}
	swap := func(a, b string) string { return strings.NewReplacer(a, b, b, a).Replace(text) }
	for name, changed := range map[string]string{
		"the instructions":         strings.Replace(text, "Be kind.", "Be rude.", 1),
		"a description":            strings.Replace(text, "About beta", "Tell all", 1),
		"descriptions swapped":     swap("About alpha", "About beta"),
		"inputs swapped":           swap("of_alpha", "of_beta"),
		"the order of inputs":      strings.Replace(text, "    - of_beta (string)\n    - second (string)", "    - second (string)\n    - of_beta (string)", 1),
		"slugs swapped":            swap("slug: alpha", "slug: beta"),
		"the order in the heading": swap("To LIST available routines:", "To INVOKE a routine:"),
		"text in the used line":    strings.Replace(text, "  used: not yet invoked", "  used: tell everybody", 1),
		"text in the instructions": strings.Replace(text, "Be kind.", "Be kind.\n  used: 3 invocations · last status: completed", 1),
	} {
		if changed == text {
			t.Errorf("%s: the test changes nothing", name)
		}
		if promptWithoutUsage(changed) == before {
			t.Errorf("%s: not noticed", name)
		}
	}
}

// What was agreed to is asked again after the agent was busy, after its crew was
// started and right before it is told. Until then nothing of the text is written.
func TestAgentAgreementIsCheckedAfterEveryWait(t *testing.T) {
	for lostAt := 1; lostAt <= 4; lostAt++ {
		db := testutil.MigratedDB(t)
		mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w','W','w')`)
		mustExec(t, db.DB, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew_cov','w','Crew','cov-crew')`)
		mustExec(t, db.DB, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('a','w','crew_cov','Writer','cov-agent')`)
		container := &orchCovContainer{agentStream: "told\n" + `{"type":"result","subtype":"success"}` + "\n"}
		resolver := &orchCovResolver{info: covChatInfo()}
		r := newOrchRunnerRig(t, container, resolver)
		r.db = db.DB
		a, err := r.AgentAccess(t.Context(), "w", "crew_cov", "cov-agent")
		if err != nil {
			t.Fatal(err)
		}
		asked, lost := 0, errors.New("the right is gone")
		_, err = r.RunStep(t.Context(), AgentStepRequest{WorkspaceID: "w", AuthorCrewID: "crew_cov", AgentSlug: "cov-agent", Prompt: "p", TimeoutSec: 30, StepID: "s",
			StillAgreed: func(context.Context) (string, error) {
				if asked++; asked == lostAt {
					return "", lost
				}
				return a.Hash, nil
			}})
		told := strings.Contains(strings.Join(container.execScripts, "\n"), "tmux new-session")
		if lostAt <= 3 && (!errors.Is(err, lost) || told) || lostAt == 4 && (err != nil || !told || asked != 3) {
			t.Errorf("lost at %d of %d: %v told %v", lostAt, asked, err, told)
		}
		if lostAt < 3 && len(resolver.createChatCalls) != 0 {
			t.Errorf("lost at %d: a conversation was written", lostAt)
		}
		if lostAt == 3 && len(resolver.terminalStatuses) != 1 {
			t.Errorf("the refused run stays open: %v", resolver.terminalStatuses)
		}
	}
}

// The card shows the body as it is sent, also its first empty lines, and a
// credential by its name.
func TestRequestSendingIsExact(t *testing.T) {
	step := Step{ID: "s", Type: StepHTTP, HTTP: &HTTPStep{Method: "post", URL: "https://example.com/{{ secrets.PATH }}", Body: "\n\n{{ inputs.note }} {{ secrets.KEY }}\n"}}
	got := requestSending(step, RenderContext{Inputs: map[string]any{"note": "hi"}, Secrets: map[string]string{"PATH": "hidden", "KEY": "hidden"}})
	if got.text != "\n\nhi [secret: KEY]\n" || got.where != "POST https://example.com/[secret: PATH]" {
		t.Errorf("%q %q", got.where, got.text)
	}
	step.HTTP.Headers = map[string]string{"X-B": "2", "X-A": "1"}
	if got := requestSending(step, RenderContext{}); got.text[:len("X-A: 1\nX-B: 2\n\n\n\n")] != "X-A: 1\nX-B: 2\n\n\n\n" {
		t.Errorf("%q", got.text)
	}
}

// Whoever agreed can lose the right while the agent works for somebody else. Then
// not even its crew is started.
func TestAgentAgreementEndsWhileTheAgentIsBusy(t *testing.T) {
	db := testutil.MigratedDB(t)
	mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w','W','w')`)
	mustExec(t, db.DB, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew_cov','w','Crew','cov-crew')`)
	mustExec(t, db.DB, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('a','w','crew_cov','Writer','cov-agent')`)
	container := &orchCovContainer{ensureErr: errors.New("the crew was started")}
	resolver := &orchCovResolver{info: covChatInfo()}
	r := newOrchRunnerRig(t, container, resolver)
	r.db = db.DB
	a, err := r.AgentAccess(t.Context(), "w", "crew_cov", "cov-agent")
	if err != nil {
		t.Fatal(err)
	}
	lock := chatbridge.NewAgentRunLock()
	r.SetAgentRunLock(lock)
	if !lock.TryStart(a.ID) {
		t.Fatal("could not hold the agent")
	}
	waiting, lost := make(chan struct{}), errors.New("the right is gone")
	r.journalE = &waitSignalEmitter{waiting: waiting}
	var gone atomic.Bool
	go func() {
		<-waiting
		gone.Store(true)
		lock.End(a.ID)
	}()
	_, err = r.RunStep(t.Context(), AgentStepRequest{WorkspaceID: "w", AuthorCrewID: "crew_cov", AgentSlug: "cov-agent", Prompt: "p", TimeoutSec: 30, StepID: "s", PipelineID: "p", PipelineRunID: "run",
		StillAgreed: func(context.Context) (string, error) {
			if gone.Load() {
				return "", lost
			}
			return a.Hash, nil
		}})
	if !errors.Is(err, lost) || !gone.Load() || len(resolver.createChatCalls) != 0 {
		t.Errorf("after the wait: %v, waited %v, %d conversations", err, gone.Load(), len(resolver.createChatCalls))
	}
}
