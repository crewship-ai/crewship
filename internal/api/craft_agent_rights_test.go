package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// colleague is another agent of the same crew, in its own private chat with
// the same person.
func (r *craftCreateRig) colleague(t *testing.T) *craftCreateRig {
	t.Helper()
	seedAgentRow(t, r.db, "colleague-agent", r.a.WorkspaceID, r.a.CrewID, "Colleague", "colleague-agent", "AGENT")
	mustExec(t, r.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('colleague-chat',?,'colleague-agent',?,'private')`, r.a.WorkspaceID, r.a.HumanUserID)
	source := *r.source
	receipt, err := NewInternalHandler(r.db, "synthetic-chatrun-master", newTestLogger()).originalHumanChatReceipt(t.Context(), "colleague-chat", r.a.HumanUserID, nil, &source)
	if err != nil || receipt == nil {
		t.Fatalf("receipt: %v", err)
	}
	f := *r.f
	f.receipt = receipt
	f.a.AgentID, f.a.ChatID, f.a.RunID, f.a.MessageID = "colleague-agent", "colleague-chat", "", ""
	a := f.a
	return &craftCreateRig{chatRunSheetRig: &chatRunSheetRig{f: &f, m: r.m, a: &a, source: r.source}, db: r.db, files: r.files}
}

// ask is the run of a message; record keeps what the person sent with it.
func (r *craftCreateRig) ask(t *testing.T, run string, record func(ctx context.Context, receipt *chataudience.Receipt, message string) error) {
	t.Helper()
	message := run + "-message"
	mustExec(t, r.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,author_user_id) VALUES(?,?,?,'user','Change it',?)`, message, r.a.ChatID, r.a.AgentID, r.a.HumanUserID)
	if record != nil {
		if err := record(t.Context(), r.f.receipt, message); err != nil {
			t.Fatalf("%s: %v", run, err)
		}
	}
	if code := artifactRefsStartRun(t, r.f, run, message); code != 201 {
		t.Fatalf("run %s: %d", run, code)
	}
}

// Whatever the application, a document an agent created is changed by that
// agent and by people. Another agent of the same person and crew does not find
// it, only reads it when it is open beside its chat, and changes it once the
// person hands it over with their message.
func TestCraftAgentCreatedDocumentIsClosedToOtherAgents(t *testing.T) {
	for alias, tool := range map[string]string{"word": "insert_paragraph", "sheet": "", "cad": "move", "fig": "text.set", "pdf": "page_rotate", "presentation": "text.set"} {
		t.Run(alias, func(t *testing.T) {
			r := newCraftCreateRig(t, nil)
			known, _ := craftapps.ByAlias(alias)
			if known.Format == craftapps.FormatFile {
				r.fileApp(t, craftCreateFileApp{app: known.ID, tool: tool})
			}
			r.m.config.AgentApply = func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) ([]byte, error) {
				return nil, nil
			}
			r.m.config.AgentInspect = func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) (json.RawMessage, error) {
				return nil, nil
			}
			page := r.create(t, alias, "Zahrada", "", "one").PageID
			// A Sheet is taken for editing before its cells are changed.
			change := func(r *craftCreateRig, run string, base int64) *httptest.ResponseRecorder {
				if tool != "" {
					return r.tools(run, map[string]any{"op": "call", "doc": page, "tool": tool, "params": map[string]any{"text": "x"}, "base_version": base, "request_id": "change-" + run})
				}
				req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/craft-native/chat-run", strings.NewReader(`{"operation":"acquire"}`))
				req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(r.f.pages.artifactMasterToken, r.a.WorkspaceID, r.a.CrewID), r.a.WorkspaceID, r.a.AgentID, run))
				w := httptest.NewRecorder()
				r.m.chatRunTool(w, req.WithContext(context.WithValue(context.WithValue(req.Context(), ctxInternalTokenWS, r.a.WorkspaceID), ctxInternalTokenCrew, r.a.CrewID)))
				return w
			}
			other := r.colleague(t)
			refused := func(run, reason string) {
				t.Helper()
				w := change(other, run, 1)
				if tool == "" && w.Code != 403 && w.Code != 404 || tool != "" && !strings.Contains(w.Body.String(), `"`+reason+`"`) {
					t.Errorf("%s: %d %s, want %s", run, w.Code, w.Body, reason)
				}
				if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=?`, page); n != 1 {
					t.Fatalf("%s: %d versions", run, n)
				}
				if n := r.count(t, `SELECT count(*) FROM mooring_edit_leases WHERE page_id=? AND actor_id<>''`, page); n != 0 {
					t.Fatalf("%s: the other agent holds the document", run)
				}
			}
			other.ask(t, "plain", nil)
			if w := other.tools("plain", map[string]any{"op": "documents"}); strings.Contains(w.Body.String(), page) {
				t.Errorf("the other agent is shown the document: %s", w.Body)
			}
			refused("plain", craftagent.ReasonNotBound)
			other.ask(t, "beside", func(ctx context.Context, receipt *chataudience.Receipt, message string) error {
				return r.f.pages.RecordCraftMessageDocument(ctx, receipt, message, page, craftMessageDocumentOpen, 0)
			})
			if n := r.count(t, `SELECT count(*) FROM craft_agent_message_documents WHERE message_id='beside-message' AND page_id=?`, page); n != 1 {
				t.Fatal("the open document was not recorded, so this proves nothing")
			}
			refused("beside", craftagent.ReasonConsent)

			other.ask(t, "handed", func(ctx context.Context, receipt *chataudience.Receipt, message string) error {
				return r.f.pages.RecordArtifactRefs(ctx, receipt, message, []string{page})
			})
			if w := change(other, "handed", 1); w.Code != 200 {
				t.Errorf("handed over by the person: %d %s", w.Code, w.Body)
			}
			// Only that message: the next one is about nothing again.
			other.ask(t, "later", nil)
			if w := change(other, "later", 2); w.Code != 403 && w.Code != 404 && w.Code != 409 {
				t.Errorf("the message after it: %d %s", w.Code, w.Body)
			}
		})
	}
}

// Once a document has left the person's own space, the agent that created it
// is not told it can still change it.
func TestCraftAgentSharedDocumentIsListedAsNotWritable(t *testing.T) {
	for name, share := range map[string]func(*testing.T, *craftCreateRig, string){
		"with the crew": func(t *testing.T, r *craftCreateRig, page string) {
			mustExec(t, r.db, `INSERT INTO crew_shared_documents(page_id,workspace_id,crew_id,source_sha256,application,state,created_by) VALUES(?,?,?,?,'wordcraft','ready',?)`, page, r.a.WorkspaceID, r.a.CrewID, strings.Repeat("d", 64), r.a.HumanUserID)
		},
		"with the workspace": func(t *testing.T, r *craftCreateRig, page string) {
			mustExec(t, r.db, `UPDATE pages SET private_audience=0 WHERE id=?`, page)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCraftCreateRig(t, nil)
			shared, own := r.create(t, "word", "Sdílený", "", "one").PageID, r.create(t, "word", "Vlastní", "", "two").PageID
			share(t, r, shared)
			created, err := craftCreatedOfRun(t.Context(), r.db, r.a, "")
			if err != nil || len(created) != 2 {
				t.Fatalf("%+v %v", created, err)
			}
			lines, err := r.m.craftAgentCreatedLines(t.Context(), r.a, "")
			if err != nil || len(lines) != 2 {
				t.Fatalf("%+v %v", lines, err)
			}
			for _, line := range lines {
				if line.Write != (line.PageID == own) {
					t.Errorf("%s: write %v", line.Name, line.Write)
				}
			}
			if w := r.write(r.a.RunID, shared, 1, "shared"); w.Code < 400 {
				t.Errorf("changed directly: %d %s", w.Code, w.Body)
			}
			if w := r.write(r.a.RunID, own, 1, "own"); w.Code != 200 {
				t.Errorf("the agent's own document: %d %s", w.Code, w.Body)
			}
		})
	}
}
