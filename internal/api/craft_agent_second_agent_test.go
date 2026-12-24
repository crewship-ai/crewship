package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// seatAgent adds an agent the person has a private chat with. Its crew may
// create documents too, so nothing but a document's own rights stands between
// the agent and the document. Agents are seated before the first run starts:
// a new crew membership ends what a running agent was allowed.
func seatAgent(t *testing.T, f *artifactPrincipalFixture, name, crew string) {
	t.Helper()
	ws, person := f.a.WorkspaceID, f.a.HumanUserID
	if crew != f.a.CrewID {
		f.rig.seedCrew(t, crew, crew, crew)
		f.rig.seedCrewMember(t, crew, person)
		mustExec(t, f.rig.db, `INSERT INTO workspace_artifact_creation_crews(workspace_id,crew_id) VALUES(?,?)`, ws, crew)
	}
	seedAgentRow(t, f.rig.db, name, ws, crew, name, name, "AGENT")
	mustExec(t, f.rig.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES(?,?,?,?,'private')`, name+"-chat", ws, name, person)
}

// secondAgent is a run of a seated agent for the person's message.
func (r *craftCreateRig) secondAgent(t *testing.T, name, crew, message string) *craftCreateRig {
	t.Helper()
	person := r.a.HumanUserID
	receipt, err := NewInternalHandler(r.db, "synthetic-chatrun-master", newTestLogger()).originalHumanChatReceipt(t.Context(), name+"-chat", person, nil, r.source)
	if err != nil || receipt == nil {
		t.Fatalf("receipt: %v", err)
	}
	fixture, rig, other := *r.f, *r.chatRunSheetRig, *r
	fixture.receipt = receipt
	fixture.a.AgentID, fixture.a.CrewID, fixture.a.ChatID, fixture.a.RunID, fixture.a.MessageID = name, crew, name+"-chat", name+"-run", name+"-message"
	a := fixture.a
	rig.f, rig.a = &fixture, &a
	other.chatRunSheetRig = &rig
	mustExec(t, r.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,author_user_id) VALUES(?,?,?,'user',?,?)`, a.MessageID, a.ChatID, a.AgentID, message, person)
	if code := artifactRefsStartRun(t, &fixture, a.RunID, a.MessageID); code != 201 {
		t.Fatalf("run of the second agent: %d", code)
	}
	return &other
}

// A document one agent made stays that agent's and its person's. Another agent
// of the same person, in the same crew or another one, neither finds, reads
// nor changes it, not even when it knows its id or the message names it.
func TestCraftAgentDocumentIsClosedToASecondAgent(t *testing.T) {
	for app, tool := range map[string]string{"word": "insert_paragraph", "sheet": "set_cells", "cad": "move", "pdf": "page_rotate", "figcraft": "text.set", "presentation": "text.set"} {
		t.Run(app, func(t *testing.T) {
			crews := map[string]string{"colleague": "principal-crew", "outsider": "other-crew"}
			r := newCraftCreateRig(t, func(f *artifactPrincipalFixture) {
				for name, crew := range crews {
					seatAgent(t, f, name, crew)
				}
				source := f.receipt.OriginalCredential()
				receipt, err := NewInternalHandler(f.rig.db, "synthetic-chatrun-master", newTestLogger()).originalHumanChatReceipt(t.Context(), f.a.ChatID, f.a.HumanUserID, nil, &source)
				if err != nil || receipt == nil {
					t.Fatalf("receipt: %v", err)
				}
				f.receipt = receipt
			})
			known, ok := craftapps.ByAlias(app)
			if !ok {
				t.Fatal("unknown application")
			}
			if known.Format == craftapps.FormatFile {
				r.fileApp(t, craftCreateFileApp{app: known.ID, tool: tool})
			}
			made := r.create(t, app, "Zahrada", "", "one")
			head := func() int {
				return r.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, made.PageID)
			}
			if list := r.tools(r.a.RunID, map[string]any{"op": "documents"}); !strings.Contains(list.Body.String(), made.PageID) || !strings.Contains(list.Body.String(), `"write":true`) {
				t.Fatalf("the agent that made it: %s", list.Body)
			}
			for name, crew := range crews {
				other := r.secondAgent(t, name, crew, "Change Zahrada, @"+made.PageID)
				ask := func(op string, extra map[string]any) *httptest.ResponseRecorder {
					body := map[string]any{"op": op, "doc": made.PageID}
					for k, v := range extra {
						body[k] = v
					}
					return other.tools(other.a.RunID, body)
				}
				closed := func(when string) {
					t.Helper()
					for _, body := range []map[string]any{{"op": "documents"}, {"op": "documents", "doc": made.PageID}} {
						if list := other.tools(other.a.RunID, body); list.Code != 200 || strings.Contains(list.Body.String(), made.PageID) || strings.Contains(list.Body.String(), "Zahrada") {
							t.Fatalf("%s, %s: the document is listed: %d %s", name, when, list.Code, list.Body)
						}
					}
					other.refused(t, ask("tools", nil), craftagent.ReasonNotBound, "")
					other.refused(t, ask("call", map[string]any{"tool": "inspect", "params": map[string]any{}}), craftagent.ReasonNotBound, "")
					other.refused(t, ask("call", map[string]any{"tool": tool, "params": map[string]any{}, "base_version": 1, "request_id": when + "-write"}), craftagent.ReasonNotBound, "")
					other.refused(t, ask("undo", map[string]any{"request_id": when + "-undo"}), craftagent.ReasonNotBound, "")
				}
				closed("alone")
				// A document of its own opens no other one.
				own := other.create(t, app, "Vlastní", "", name+"-own")
				closed("with its own document")
				if n := r.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, own.PageID); n != 1 {
					t.Fatalf("%s: a change of the other document landed in its own: version %d", name, n)
				}
			}
			if n := head(); n != 1 {
				t.Fatalf("a second agent changed the document: version %d", n)
			}
			if n := r.count(t, `SELECT count(*) FROM craft_agent_requests WHERE page_id=?`, made.PageID); n != 0 {
				t.Fatalf("%d requests of a second agent were kept", n)
			}
			// The rights of the agent that made it are untouched.
			if known.ID != craftapps.Sheet {
				if w := r.tools(r.a.RunID, map[string]any{"op": "call", "doc": made.PageID, "tool": tool, "params": map[string]any{"text": "x"}, "base_version": 1, "request_id": "fill"}); w.Code != 200 || !strings.Contains(w.Body.String(), `"saved"`) || head() != 2 {
					t.Fatalf("the agent that made it: %d %s", w.Code, w.Body)
				}
			}
		})
	}
}

// A person who opens the document beside their chat with a second agent shows
// it to that agent for that message: read only. Sent with it closed, the next
// message and its run are without it again.
func TestCraftAgentDocumentIsShownToASecondAgentOnlyWhileOpen(t *testing.T) {
	for app, tool := range map[string]string{"word": "insert_paragraph", "cad": "move", "pdf": "page_rotate", "figcraft": "text.set", "presentation": "text.set"} {
		t.Run(app, func(t *testing.T) {
			r := newCraftCreateRig(t, func(f *artifactPrincipalFixture) { seatAgent(t, f, "colleague", f.a.CrewID) })
			known, _ := craftapps.ByAlias(app)
			if known.Format == craftapps.FormatFile {
				r.fileApp(t, craftCreateFileApp{app: known.ID, tool: tool})
			}
			made := r.create(t, app, "Zahrada", "", "one")
			other := r.secondAgent(t, "colleague", r.a.CrewID, "Hello")
			listed := func(run string) string { return other.tools(run, map[string]any{"op": "documents"}).Body.String() }
			write := func(run string) *httptest.ResponseRecorder {
				return other.tools(run, map[string]any{"op": "call", "doc": made.PageID, "tool": tool, "params": map[string]any{"text": "x"}, "base_version": 1, "request_id": run})
			}

			mustExec(t, r.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,author_user_id) VALUES('message-open',?,?,'user','What is this?',?)`, other.a.ChatID, other.a.AgentID, other.a.HumanUserID)
			doc, err := other.f.pages.OpenCraftPage(t.Context(), other.f.receipt, chatqueue.OpenDocumentRequest{PageID: made.PageID})
			if err != nil {
				t.Fatalf("the open document: %v", err)
			}
			if err = other.f.pages.RecordCraftMessageDocument(t.Context(), other.f.receipt, "message-open", doc.PageID, craftMessageDocumentOpen, doc.Version); err != nil {
				t.Fatal(err)
			}
			if code := artifactRefsStartRun(t, other.f, "run-open", "message-open"); code != 201 {
				t.Fatalf("run: %d", code)
			}
			if list := listed("run-open"); !strings.Contains(list, made.PageID) || !strings.Contains(list, `"source":"open_document","write":false`) {
				t.Fatalf("while open: %s", list)
			}
			other.refused(t, write("run-open"), craftagent.ReasonConsent, "")

			other.next(t, "run-closed", "message-closed")
			if list := listed("run-closed"); strings.Contains(list, made.PageID) || strings.Contains(list, "Zahrada") {
				t.Fatalf("after closing: %s", list)
			}
			other.refused(t, other.tools("run-closed", map[string]any{"op": "tools", "doc": made.PageID}), craftagent.ReasonNotBound, "")
			other.refused(t, other.tools("run-closed", map[string]any{"op": "call", "doc": made.PageID, "tool": "inspect", "params": map[string]any{}}), craftagent.ReasonNotBound, "")
			other.refused(t, write("run-closed"), craftagent.ReasonNotBound, "")
			if n := r.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, made.PageID); n != 1 {
				t.Fatalf("a second agent changed the document: version %d", n)
			}
		})
	}
}
