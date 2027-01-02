package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// taskWord is a small WordCraft: replace_text over the document's bytes.
type taskWord struct{ craftAgentStubWord }

func (taskWord) EngineTools(context.Context, craftagent.Document) ([]craftagent.EngineTool, error) {
	p, _ := craftagent.PolicyFor("wordcraft")
	var out []craftagent.EngineTool
	for _, t := range p.Tools {
		out = append(out, craftagent.EngineTool{Name: t.EngineName(), Description: t.Name + ".", InputSchema: json.RawMessage(`{"type":"object"}`)})
	}
	return out, nil
}
func (taskWord) Read(_ context.Context, _ craftagent.Document, _ craftagent.Call, current []byte) (json.RawMessage, error) {
	return json.Marshal(map[string]string{"text": string(current)})
}
func (taskWord) Write(_ context.Context, _ craftagent.Document, call craftagent.Call, base []byte) (craftagent.Candidate, error) {
	var p struct{ Find, Replace string }
	if json.Unmarshal(call.Params, &p) != nil || !bytes.Contains(base, []byte(p.Find)) {
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonInvalid, nil)
	}
	return craftagent.Candidate{Bytes: bytes.ReplaceAll(base, []byte(p.Find), []byte(p.Replace)), Changes: []craftagent.Change{{Kind: "text", Count: 1}}}, nil
}

type taskPDF struct{ taskWord }

func (taskPDF) App() string { return "pdfcraft" }

type taskWordEngine struct{ craftengine.Engine }

func (taskWordEngine) Application() string { return "wordcraft" }

type craftTaskRig struct {
	f     *artifactPrincipalFixture
	m     *craftNativeAgentManager
	human context.Context
	e     *craftNativeAgentEntry
	token string
}

func newCraftTaskRig(t *testing.T, mode string, prepare func(*artifactPrincipalFixture)) *craftTaskRig {
	t.Helper()
	f, m, human, _, _ := nativeAgentToolFixtureFor(t, mode, prepare)
	reg := &craftagent.Registry{}
	if err := reg.Register(taskWord{}); err != nil {
		t.Fatal(err)
	}
	m.config.CraftAgents = reg
	m.documents.profiles["wordcraft"] = CraftNativeDocumentProfile{Application: "wordcraft", Engine: taskWordEngine{}}
	mustExec(t, f.rig.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('ffo_task_word','ff_craft_agent_tools_wordcraft',?,1)`, f.a.WorkspaceID)
	r := &craftTaskRig{f: f, m: m, human: human, e: m.runs[f.a.RunID]}
	r.token = internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(f.pages.artifactMasterToken, f.a.WorkspaceID, f.a.CrewID), f.a.WorkspaceID, f.a.AgentID, f.a.RunID)
	return r
}

func (r *craftTaskRig) tool(t *testing.T, body string) (int, craftagent.Outcome) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/craft-native/agent-tools", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+r.token)
	ctx := context.WithValue(context.WithValue(req.Context(), ctxInternalTokenWS, r.f.a.WorkspaceID), ctxInternalTokenCrew, r.f.a.CrewID)
	w := httptest.NewRecorder()
	r.m.craftAgentTools(w, req.WithContext(ctx))
	var out craftagent.Outcome
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return w.Code, out
}

func (r *craftTaskRig) replace(t *testing.T, base int, request, find, with string) (int, craftagent.Outcome) {
	t.Helper()
	params, _ := json.Marshal(map[string]string{"find": find, "replace": with})
	return r.tool(t, `{"op":"call","tool":"replace_text","base_version":`+strconv.Itoa(base)+`,"request_id":"`+request+`","params":`+string(params)+`}`)
}

func (r *craftTaskRig) head(t *testing.T) (version int, actor string) {
	t.Helper()
	if err := r.f.rig.db.QueryRow(`SELECT version,actor FROM artifact_versions WHERE page_id='native-agent-page' ORDER BY version DESC LIMIT 1`).Scan(&version, &actor); err != nil {
		t.Fatal(err)
	}
	return version, actor
}

func (r *craftTaskRig) status(t *testing.T, as context.Context) (int, craftNativeAgentTaskStatus) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(as)
	req.SetPathValue("slug", "@native-agent-page")
	req.SetPathValue("workID", r.e.workID)
	w := httptest.NewRecorder()
	r.m.taskStatus(w, req)
	var out craftNativeAgentTaskStatus
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, out
}

// A task the person handed over replaces text with the chat's own tool, saves
// under its own name and ends with a receipt.
func TestCraftTaskReplacesTextThroughCraftCall(t *testing.T) {
	r := newCraftTaskRig(t, craftNativeAgentModeApply, nil)
	if code, out := r.tool(t, `{"op":"call","tool":"read_document"}`); code != 200 || out.Status != craftagent.StatusRead || out.Version != 1 {
		t.Fatalf("read %d %+v", code, out)
	}
	code, out := r.replace(t, 1, "swap", "body", "corpus")
	if code != 200 || out.Status != craftagent.StatusSaved || out.Version != 2 {
		t.Fatalf("replace %d %+v %+v", code, out, out.Refusal)
	}
	if version, actor := r.head(t); version != 2 || actor != "agent:"+r.f.a.AgentID {
		t.Fatal(version, actor)
	}
	receipt, uncertain, _ := craftNativeAgentCompletion(r.e)
	if uncertain || receipt == nil || receipt.Version != "2" || receipt.Phase != "committed" || receipt.SessionID != craftNativeAgentPrincipal(r.e).SessionID {
		t.Fatalf("completion %+v %v", receipt, uncertain)
	}
	// The same request answers the same and saves nothing again.
	if code, again := r.replace(t, 1, "swap", "body", "corpus"); code != 200 || !again.Replayed || again.Version != 2 {
		t.Fatalf("replay %d %+v", code, again)
	}
	if code, out := r.replace(t, 1, "late", "corpus", "x"); code != http.StatusConflict || out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonVersionMoved {
		t.Fatalf("a change over an old version: %d %+v", code, out)
	}
	if version, _ := r.head(t); version != 2 {
		t.Fatal("extra version", version)
	}
	var held int
	if err := r.f.rig.db.QueryRow(`SELECT count(*) FROM mooring_edit_leases WHERE page_id='native-agent-page' AND actor_id<>''`).Scan(&held); err != nil || held != 0 {
		t.Fatal("lease left behind", held, err)
	}
	var audited int
	if err := r.m.human.pages.db.QueryRow(`SELECT count(*) FROM artifact_versions WHERE page_id='native-agent-page'`).Scan(&audited); err != nil || audited != 2 {
		t.Fatal(audited, err)
	}
}

// Where only a proposal is allowed, changes add up in one open proposal and
// the document stays as it is until a person decides.
func TestCraftTaskProposesOnASharedDocument(t *testing.T) {
	r := newCraftTaskRig(t, "", nil)
	code, first := r.replace(t, 1, "one", "body", "corpus")
	if code != 200 || first.Status != craftagent.StatusProposed || first.ProposalID == "" {
		t.Fatalf("%d %+v %+v", code, first, first.Refusal)
	}
	if _, read := r.tool(t, `{"op":"call","tool":"read_document"}`); !strings.Contains(string(read.Result), "corpus") || read.Version != 1 {
		t.Fatalf("the next read does not continue from the proposal: %s", read.Result)
	}
	code, second := r.replace(t, 1, "two", "corpus", "corpora")
	if code != 200 || second.Status != craftagent.StatusProposed || second.ProposalID == first.ProposalID {
		t.Fatalf("%d %+v %+v", code, second, second.Refusal)
	}
	if version, _ := r.head(t); version != 1 {
		t.Fatal("a proposal changed the document", version)
	}
	var open int
	var id, content string
	if err := r.f.rig.db.QueryRow(`SELECT count(*),max(id),max(CAST(content AS TEXT)) FROM craft_native_proposals WHERE page_id='native-agent-page' AND state='open'`).Scan(&open, &id, &content); err != nil || open != 1 || id != second.ProposalID || !strings.Contains(content, "corpora") {
		t.Fatal(open, id, content, err)
	}
	var kept int
	if err := r.f.rig.db.QueryRow(`SELECT count(*) FROM craft_native_proposals WHERE page_id='native-agent-page'`).Scan(&kept); err != nil || kept != 1 {
		t.Fatal("the replaced step still takes space", kept, err)
	}
	if proposal, uncertain := craftNativeAgentProposalOutcome(r.e); uncertain || proposal == nil || proposal.ID != second.ProposalID {
		t.Fatalf("%+v %v", proposal, uncertain)
	}
	if code, out := r.tool(t, `{"op":"undo","version":2,"request_id":"u"}`); code == 200 || out.Refusal == nil {
		t.Fatalf("undo on a document it may only propose on: %d %+v", code, out)
	}
}

// A step the person has decided about is not replaced: the next change is a
// proposal of its own over the document as it is.
func TestCraftTaskKeepsADecidedProposal(t *testing.T) {
	r := newCraftTaskRig(t, "", nil)
	_, first := r.replace(t, 1, "one", "body", "corpus")
	mustExec(t, r.f.rig.db, `UPDATE craft_native_proposals SET state='rejected',decided_by='user:x',decided_at='2026-01-01T00:00:00Z' WHERE id=?`, first.ProposalID)
	if _, read := r.tool(t, `{"op":"call","tool":"read_document"}`); strings.Contains(string(read.Result), "corpus") {
		t.Fatalf("a rejected change is still read: %s", read.Result)
	}
	if code, out := r.replace(t, 1, "two", "body", "text"); code != 200 || out.Status != craftagent.StatusProposed {
		t.Fatalf("%d %+v", code, out)
	}
	var kept int
	if err := r.f.rig.db.QueryRow(`SELECT count(*) FROM craft_native_proposals WHERE id=? AND state='rejected'`, first.ProposalID).Scan(&kept); err != nil || kept != 1 {
		t.Fatal("the decision is gone", kept, err)
	}
}

// A task reaches its own document only, creates none, and ends with its grant.
func TestCraftTaskToolsStayWithinTheTask(t *testing.T) {
	r := newCraftTaskRig(t, craftNativeAgentModeApply, nil)
	for _, body := range []string{
		`{"op":"call","tool":"read_document","doc":"another-page"}`,
		`{"op":"create","app":"word","name":"New","request_id":"c"}`,
	} {
		if code, out := r.tool(t, body); code == 200 || out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonNotBound {
			t.Fatalf("%s: %d %+v", body, code, out)
		}
	}
	mustExec(t, r.f.rig.db, `UPDATE feature_flag_overrides SET enabled=0 WHERE id='ffo_task_word'`)
	if code, out := r.replace(t, 1, "off", "body", "x"); code == 200 || out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonFeatureOff {
		t.Fatalf("flag off: %d %+v", code, out)
	}
	mustExec(t, r.f.rig.db, `UPDATE feature_flag_overrides SET enabled=1 WHERE id='ffo_task_word'`)
	r.m.mu.Lock()
	r.e.closed = true
	r.m.mu.Unlock()
	if code, out := r.replace(t, 1, "ended", "body", "x"); code == 200 || out.Refusal == nil {
		t.Fatalf("ended task: %d %+v", code, out)
	}
	if version, _ := r.head(t); version != 1 {
		t.Fatal("refused calls saved a version", version)
	}
}

// The person who started the task reads the agent's answer; nobody else does,
// and it is in no table.
func TestCraftTaskAnswerIsForItsPersonOnly(t *testing.T) {
	r := newCraftTaskRig(t, craftNativeAgentModeApply, nil)
	const secret = "BETA-2 is not in this document."
	if _, got := r.status(t, r.human); got.Reply != "" || got.Failure != "" {
		t.Fatalf("an answer before the end: %+v", got)
	}
	var reply craftAgentReply
	for _, ev := range []orchestrator.AgentEvent{{Type: "text", Content: "Let me look."}, {Type: "tool_call"}, {Type: "text", Content: "BETA-2 is not "}, {Type: "text", Content: "in this document."}, {Type: "result", Content: "ignored"}} {
		reply.observe(ev)
	}
	r.m.mu.Lock()
	r.e.ended, r.e.reply = true, reply.String()
	r.m.mu.Unlock()
	if code, got := r.status(t, r.human); code != 200 || got.Reply != secret || got.Failure != "" {
		t.Fatalf("%d %+v", code, got)
	}
	other := context.WithValue(r.human, ctxUser, &AuthUser{ID: "someone-else"})
	if code, got := r.status(t, other); code == 200 || got.Reply != "" {
		t.Fatalf("someone else reads the answer: %d %+v", code, got)
	}
	r.m.mu.Lock()
	r.e.reply = ""
	r.m.mu.Unlock()
	if _, got := r.status(t, r.human); got.Failure != craftAgentTaskFailure("") {
		t.Fatalf("no reason without an answer: %+v", got)
	}
	if _, out := r.replace(t, 7, "old", "body", "x"); out.Refusal == nil {
		t.Fatal("accepted")
	}
	if _, got := r.status(t, r.human); got.Failure != craftConfirmedMessage(craftagent.ReasonVersionMoved) {
		t.Fatalf("the refusal's reason is missing: %+v", got)
	}
}

func TestCraftAgentReplyIsBounded(t *testing.T) {
	var reply craftAgentReply
	for range 5 {
		reply.observe(orchestrator.AgentEvent{Type: "text", Content: strings.Repeat("ž", 1001)})
	}
	if got := reply.String(); len(got) > craftAgentReplyLimit || !strings.HasPrefix(got, "ž") || strings.Contains(got, "\uFFFD") {
		t.Fatal(len(got))
	}
	var silent craftAgentReply
	silent.observe(orchestrator.AgentEvent{Type: "result", Content: "Only the result."})
	if silent.String() != "Only the result." {
		t.Fatal(silent.String())
	}
}
