package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// chatAttachmentDoor is one run's view of the agent read door: the identity
// it sends, the internal token the sidecar presents, and the run token it
// proves itself with.
type chatAttachmentDoor struct {
	host                      *InternalHandler
	door                      *InternalChatAttachmentHandler
	ws, crew, agent, run      string
	internalTok, runTok       string
	queryWS, queryAgent, qRun string
}

func (d chatAttachmentDoor) read(t *testing.T, id string) *httptest.ResponseRecorder {
	t.Helper()
	q := "workspace_id=" + d.queryWS + "&agent_id=" + d.queryAgent + "&run_id=" + d.qRun
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/agent-attachments/"+id+"?"+q, nil)
	req.SetPathValue("attachmentId", id)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Internal-Token", d.internalTok)
	req.Header.Set("X-Crewship-Run-Token", d.runTok)
	rr := httptest.NewRecorder()
	d.host.requireInternal(withHostChatOrigin(http.HandlerFunc(d.door.Read))).ServeHTTP(rr, req)
	return rr
}

func newChatAttachmentDoor(f humanInboxFixture, door *InternalChatAttachmentHandler) chatAttachmentDoor {
	return chatAttachmentDoor{
		host: f.h, door: door, ws: f.ws, crew: f.crew, agent: f.agent, run: f.run,
		internalTok: internaltoken.DeriveCrewToken(inboxTestMaster, f.ws, f.crew),
		runTok:      internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(inboxTestMaster, f.ws, f.crew), f.ws, f.agent, f.run),
		queryWS:     f.ws, queryAgent: f.agent, qRun: f.run,
	}
}

// seedBlobChatAttachment stores content in the blob tree and records a chat
// row for it with the given state.
func seedBlobChatAttachment(t *testing.T, h *InternalChatAttachmentHandler, ws, chat, id, filename, content, state string) {
	t.Helper()
	sha, key, err := storeAttachmentBlob(h.storagePath, ws, []byte(content))
	if err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, h.db, `INSERT INTO attachments
		(id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, storage, created_at)
		VALUES (?, ?, 'chat', ?, ?, 'text/plain; charset=utf-8', ?, ?, ?, ?, 'blob', '2026-12-08T00:00:00Z')`,
		id, ws, chat, filename, len(content), sha, key, state)
}

// The run × attachment matrix. A run reads exactly the stored blob
// attachments of its own chat; everything else is the same 404, whatever the
// reason, so the answer never says whether the attachment exists.
func TestInternalChatAttachmentRead_RunAttachmentMatrix(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())

	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "att-chat-a", "att-run-a", "read my file")
	sameAgent := seedInboxPrivateRun(t, db, ws, crew, lead, user, "att-chat-b", "att-run-b", "another chat")
	otherAgent := seedInboxPrivateRun(t, db, ws, crew, "agent-worker", user, "att-chat-c", "att-run-c", "worker chat")

	seedBlobChatAttachment(t, door, ws, own.chat, "att-own", "own.txt", "OWN CONTENT", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, sameAgent.chat, "att-b", "b.txt", "CHAT B CONTENT", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, otherAgent.chat, "att-c", "c.txt", "WORKER CONTENT", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, own.chat, "att-pending", "half.txt", "HALF CONTENT", attachmentStatePending)
	// An output attachment of the run's own chat: it is a file in the agent's
	// tree, not something this door serves — even when a blob with its digest
	// exists.
	if _, _, err := storeAttachmentBlob(door.storagePath, ws, []byte("OLD CONTENT")); err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, db, `INSERT INTO attachments
		(id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, created_at)
		VALUES ('att-output', ?, 'chat', ?, 'old.txt', 'text/plain', 11, ?, ?, 'stored', '2026-12-08T00:00:00Z')`,
		ws, own.chat, attachmentDigest([]byte("OLD CONTENT")), crew+"/lead/attachments/"+own.chat+"/att-output/old.txt")

	ownDoor := newChatAttachmentDoor(own, door)
	rr := ownDoor.read(t, "att-own")
	if rr.Code != http.StatusOK {
		t.Fatalf("own chat: %d %s", rr.Code, rr.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["id"] != "att-own" || !strings.Contains(got["content"].(string), "OWN CONTENT") {
		t.Fatalf("own chat body: %v", got)
	}
	if !strings.Contains(rr.Header().Get("Cache-Control"), "no-store") {
		t.Errorf("Cache-Control = %q", rr.Header().Get("Cache-Control"))
	}

	// A run of another crew/workspace: its own tokens, its own identity.
	foreignUser, foreignWS := "att-foreign-user", "att-foreign-ws"
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, foreignUser, foreignUser+"@test.invalid")
	execOrFatal(t, db, `INSERT INTO workspaces(id,name,slug) VALUES(?,'Foreign','att-foreign')`, foreignWS)
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('att-foreign-crew',?,'F','f')`, foreignWS)

	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('att-sibling-crew',?,'Sibling','sibling')`, ws)

	withDoor := func(mut func(*chatAttachmentDoor)) chatAttachmentDoor {
		d := ownDoor
		mut(&d)
		return d
	}
	for _, tc := range []struct {
		name string
		d    chatAttachmentDoor
		id   string
	}{
		{"another chat of the same agent", ownDoor, "att-b"},
		{"the same agent's run of another chat", newChatAttachmentDoor(sameAgent, door), "att-own"},
		{"another agent's run in the same crew", newChatAttachmentDoor(otherAgent, door), "att-own"},
		{"another agent's run names the owning agent", withDoor(func(d *chatAttachmentDoor) {
			d.queryAgent, d.qRun = otherAgent.agent, otherAgent.run
			d.runTok = internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(inboxTestMaster, ws, crew), ws, otherAgent.agent, otherAgent.run)
		}), "att-own"},
		{"pending row of the run's own chat", ownDoor, "att-pending"},
		{"output row of the run's own chat", ownDoor, "att-output"},
		{"unknown id", ownDoor, "att-nope"},
		{"a run token for another run of the crew", withDoor(func(d *chatAttachmentDoor) {
			d.runTok = internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(inboxTestMaster, ws, crew), ws, lead, sameAgent.run)
		}), "att-own"},
		{"no run token", withDoor(func(d *chatAttachmentDoor) { d.runTok = "" }), "att-own"},
		{"run token of another workspace", withDoor(func(d *chatAttachmentDoor) {
			d.runTok = internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(inboxTestMaster, foreignWS, "att-foreign-crew"), ws, lead, own.run)
		}), "att-own"},
		{"internal token of another crew of the same workspace", withDoor(func(d *chatAttachmentDoor) {
			d.internalTok = internaltoken.DeriveCrewToken(inboxTestMaster, ws, "att-sibling-crew")
		}), "att-own"},
		{"internal token of another crew/workspace", withDoor(func(d *chatAttachmentDoor) {
			d.internalTok = internaltoken.DeriveCrewToken(inboxTestMaster, foreignWS, "att-foreign-crew")
		}), "att-own"},
		{"another workspace in the query", withDoor(func(d *chatAttachmentDoor) {
			d.internalTok = internaltoken.DeriveCrewToken(inboxTestMaster, foreignWS, "att-foreign-crew")
			d.queryWS = foreignWS
			d.runTok = internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(inboxTestMaster, foreignWS, "att-foreign-crew"), foreignWS, lead, own.run)
		}), "att-own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := tc.d.read(t, tc.id)
			if rr.Code == http.StatusOK || strings.Contains(rr.Body.String(), "CONTENT") {
				t.Fatalf("served: %d %s", rr.Code, rr.Body.String())
			}
			if !strings.Contains(tc.name, "workspace") || strings.Contains(tc.name, "same workspace") || strings.Contains(tc.name, "run token") {
				// Refusals past the internal-token gate are all the same 404.
				if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "Attachment not found") {
					t.Fatalf("refusal = %d %s, want the uniform 404", rr.Code, rr.Body.String())
				}
			}
		})
	}

	// The handler pins the workspace to the internal token's binding itself,
	// not only through the middleware in front of it.
	req := httptest.NewRequest(http.MethodGet, "/x?workspace_id="+ws+"&agent_id="+lead+"&run_id="+own.run, nil)
	req.SetPathValue("attachmentId", "att-own")
	req.Header.Set("X-Crewship-Run-Token", ownDoor.runTok)
	req = req.WithContext(context.WithValue(req.Context(), ctxInternalTokenWS, foreignWS))
	rr = httptest.NewRecorder()
	door.Read(rr, req)
	if rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "CONTENT") {
		t.Fatalf("workspace bound to another tenant: %d %s", rr.Code, rr.Body.String())
	}

	// The second run of the same agent reads its own chat's file: the rule is
	// per chat, not per agent.
	if rr := newChatAttachmentDoor(sameAgent, door).read(t, "att-b"); rr.Code != http.StatusOK {
		t.Fatalf("second chat's own file: %d %s", rr.Code, rr.Body.String())
	}
}

// A run that is not a chat run with a person behind it — an assignment run,
// even one that carries a chat id — reads nothing.
func TestInternalChatAttachmentRead_RunWithoutChatAuthority(t *testing.T) {
	f := inboxChannelFixture(t)
	door := NewInternalChatAttachmentHandler(f.h.db, newTestLogger(), inboxTestMaster, t.TempDir())
	seedBlobChatAttachment(t, door, f.ws, f.chat, "att-assign", "a.txt", "ASSIGNMENT CONTENT", attachmentStateStored)
	rr := newChatAttachmentDoor(f, door).read(t, "att-assign")
	if rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "CONTENT") {
		t.Fatalf("assignment run: %d %s", rr.Code, rr.Body.String())
	}

	// A host-admitted assignment run whose start names the chat: the chat id
	// is there, but no person stands behind the run.
	d0 := newChatAttachmentDoor(f, door)
	d0.qRun = "att-run-assigned"
	d0.runTok = internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(inboxTestMaster, f.ws, f.crew), f.ws, f.agent, d0.qRun)
	raw, _ := json.Marshal(map[string]any{"chat_id": f.chat, "trigger_type": "ASSIGNMENT", "host_admitted": true})
	execOrFatal(t, f.h.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id) VALUES('att-assigned-start',?,?,datetime('now'),'run.started','info','orchestrator','Run started',?,'{}',?)`, f.ws, f.agent, string(raw), d0.qRun)
	if rr := d0.read(t, "att-assign"); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "CONTENT") {
		t.Fatalf("assignment run naming the chat: %d %s", rr.Code, rr.Body.String())
	}

	// A run with no run.started entry at all (no chat, nothing to resolve).
	d := newChatAttachmentDoor(f, door)
	d.qRun = "att-run-unknown"
	d.runTok = internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(inboxTestMaster, f.ws, f.crew), f.ws, f.agent, d.qRun)
	if rr := d.read(t, "att-assign"); rr.Code != http.StatusNotFound {
		t.Fatalf("chatless run: %d %s", rr.Code, rr.Body.String())
	}
}

// The audience is the single place a future crew-shared branch is added: a
// run without a chat or an agent admits nothing.
func TestChatAttachmentRunAudience_EmptyAdmitsNothing(t *testing.T) {
	if cond, args := chatAttachmentRunAudience(runauthority.Authority{AgentID: "agent"}); cond != "0" || args != nil {
		t.Errorf("no chat: %q %v", cond, args)
	}
	if cond, args := chatAttachmentRunAudience(runauthority.Authority{ChatID: "chat"}); cond != "0" || args != nil {
		t.Errorf("no agent: %q %v", cond, args)
	}
	cond, args := chatAttachmentRunAudience(runauthority.Authority{ChatID: "chat", AgentID: "agent"})
	if cond != "(a.chat_id = ? AND c.agent_id = ?)" || len(args) != 2 || args[0] != "chat" || args[1] != "agent" {
		t.Errorf("chat run: %q %v", cond, args)
	}
}
