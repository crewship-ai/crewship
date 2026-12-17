package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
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

// content is read against the whole-file route.
func (d chatAttachmentDoor) content(t *testing.T, id string) *httptest.ResponseRecorder {
	t.Helper()
	q := "workspace_id=" + d.queryWS + "&agent_id=" + d.queryAgent + "&run_id=" + d.qRun
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/agent-attachments/"+id+"/content?"+q, nil)
	req.SetPathValue("attachmentId", id)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Internal-Token", d.internalTok)
	req.Header.Set("X-Crewship-Run-Token", d.runTok)
	rr := httptest.NewRecorder()
	d.host.requireInternal(withHostChatOrigin(http.HandlerFunc(d.door.Content))).ServeHTTP(rr, req)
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
	if cond, args := chatAttachmentRunAudience(runauthority.Authority{ChatID: "chat", AgentID: "agent", ChatOriginID: "origin"}); cond != "0" || args != nil {
		t.Errorf("a run started from the chat: %q %v", cond, args)
	}
	// The door applies the shared rule, mapped from the run's authority.
	cond, args := chatAttachmentRunAudience(runauthority.Authority{ChatID: "chat", AgentID: "agent", HumanAuthority: &chataudience.Receipt{UserID: "user"}})
	wantCond, wantArgs := chatqueue.RunFileAudience(chatqueue.RunFileReader{ChatID: "chat", AgentID: "agent", PersonID: "user"})
	if cond != wantCond || fmt.Sprint(args) != fmt.Sprint(wantArgs) {
		t.Errorf("chat run: %q %v", cond, args)
	}
	// Without a person, the private-chat branches bind an empty person and
	// admit nothing of a private chat someone created.
	if _, args := chatAttachmentRunAudience(runauthority.Authority{ChatID: "chat", AgentID: "agent"}); len(args) != 5 || args[2] != "" || args[4] != "" {
		t.Errorf("no person: %v", args)
	}
}

// A run started FROM a chat — an assignment, a mission or a pipeline — carries
// the chat as its origin, with the person's live authority, but it is not a
// turn of the chat. It reads none of the chat's attachments: neither another
// agent's run (whose agent the chat is not with) nor the chat's own agent's
// derived run.
func TestInternalChatAttachmentRead_RunsStartedFromTheChat(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "origin-chat", "origin-run", "read my file")
	seedBlobChatAttachment(t, door, ws, own.chat, "att-origin", "o.txt", "ORIGIN CONTENT", attachmentStateStored)
	if rr := newChatAttachmentDoor(own, door).read(t, "att-origin"); rr.Code != http.StatusOK {
		t.Fatalf("the chat's own turn: %d %s", rr.Code, rr.Body.String())
	}

	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := runauthority.CaptureOrigin(t.Context(), tx, own.run, lead, ws)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	host := NewInternalHandler(db, inboxTestMaster, newTestLogger())
	wireTestJournalForHandler(t, db, host)
	for _, tc := range []struct{ name, agent, run string }{
		{"another agent's assignment", "agent-worker", "origin-child-worker"},
		{"the chat agent's own assignment", lead, "origin-child-lead"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			host.CreateRun(rr, httptest.NewRequest(http.MethodPost, "/", jsonBody(map[string]any{"id": tc.run, "workspace_id": ws, "agent_id": tc.agent, "trigger_type": "ASSIGNMENT", "chat_origin_id": origin.ID})))
			if rr.Code != http.StatusCreated {
				t.Fatalf("admit %s: %d %s", tc.run, rr.Code, rr.Body.String())
			}
			a, err := runauthority.Resolve(t.Context(), db, tc.run, tc.agent, ws)
			if err != nil || a.ChatID != own.chat || a.HumanAuthority == nil {
				t.Fatalf("the derived run must carry the chat and live authority for this to test anything: %+v %v", a, err)
			}
			d := newChatAttachmentDoor(humanInboxFixture{h: own.h, ws: ws, crew: crew, agent: tc.agent, run: tc.run}, door)
			if rr := d.read(t, "att-origin"); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "CONTENT") {
				t.Fatalf("served to a run started from the chat: %d %s", rr.Code, rr.Body.String())
			}
		})
	}
}

// A run that names another agent's chat as its own is refused by the host,
// and so reads nothing of that chat.
func TestInternalChatAttachmentRead_AnotherAgentNamingTheChat(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "named-chat", "named-run", "read my file")
	seedBlobChatAttachment(t, door, ws, own.chat, "att-named", "n.txt", "NAMED CONTENT", attachmentStateStored)
	receipt, err := chataudience.CaptureTrusted(t.Context(), db, own.chat, user, nil)
	if err != nil || receipt == nil {
		t.Fatalf("capture: %+v %v", receipt, err)
	}
	host := NewInternalHandler(db, inboxTestMaster, newTestLogger())
	wireTestJournalForHandler(t, db, host)
	rr := httptest.NewRecorder()
	host.CreateRun(rr, httptest.NewRequest(http.MethodPost, "/", jsonBody(map[string]any{"id": "named-worker-run", "workspace_id": ws, "agent_id": "agent-worker", "chat_id": own.chat, "human_authority": receipt, "trigger_message_id": "trigger-named-run", "trigger_type": "USER"})))
	// The host refuses a run naming a chat that is not its agent's; the read's
	// own c.agent_id condition is a second layer behind it.
	if rr.Code == http.StatusCreated {
		t.Fatalf("the host admitted another agent's run of the chat: %s", rr.Body.String())
	}
	d := newChatAttachmentDoor(humanInboxFixture{h: own.h, ws: ws, crew: crew, agent: "agent-worker", run: "named-worker-run"}, door)
	if rr := d.read(t, "att-named"); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "CONTENT") {
		t.Fatalf("a refused run read the chat's attachment: %d %s", rr.Code, rr.Body.String())
	}
}

// The whole-file route streams the exact bytes of a file far over the read
// budget, with the size and digest the CLI checks, to the run of the chat
// that holds it — and to nobody else, under the same 404 as the read.
func TestInternalChatAttachmentContent_WholeFileForOwnChatOnly(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())

	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "cnt-chat-a", "cnt-run-a", "read my workbook")
	sameAgent := seedInboxPrivateRun(t, db, ws, crew, lead, user, "cnt-chat-b", "cnt-run-b", "another chat")
	otherAgent := seedInboxPrivateRun(t, db, ws, crew, "agent-worker", user, "cnt-chat-c", "cnt-run-c", "worker chat")

	// 2 735 965 bytes, the size of the pilot workbook the read cut to 512 KiB.
	big := strings.Repeat("PK\x03\x04", 2735965/4) + "END"
	big = big[:2735962] + "END"
	seedBlobChatAttachment(t, door, ws, own.chat, "cnt-own", "book.xlsx", big, attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, sameAgent.chat, "cnt-b", "b.xlsx", "CHAT B", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, own.chat, "cnt-pending", "half.xlsx", "HALF", attachmentStatePending)

	ownDoor := newChatAttachmentDoor(own, door)
	rr := ownDoor.content(t, "cnt-own")
	if rr.Code != http.StatusOK {
		t.Fatalf("own chat: %d %s", rr.Code, rr.Body.String())
	}
	if rr.Body.String() != big {
		t.Fatalf("streamed %d bytes, want the attachment's %d unchanged", rr.Body.Len(), len(big))
	}
	if got := rr.Header().Get(agentAttachmentSizeHeader); got != "2735965" {
		t.Errorf("size header = %q", got)
	}
	if got := rr.Header().Get(agentAttachmentSHA256Header); got != attachmentDigest([]byte(big)) {
		t.Errorf("sha256 header = %q", got)
	}
	if !strings.Contains(rr.Header().Get("Cache-Control"), "no-store") {
		t.Errorf("Cache-Control = %q", rr.Header().Get("Cache-Control"))
	}

	// The read of the same file still answers the budgeted prefix, flagged.
	if rr := ownDoor.read(t, "cnt-own"); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"truncated":true`) {
		t.Fatalf("budgeted read: %d %s", rr.Code, rr.Body.String())
	}

	for _, tc := range []struct {
		name string
		d    chatAttachmentDoor
		id   string
	}{
		{"another chat of the same agent", ownDoor, "cnt-b"},
		{"the same agent's run of another chat", newChatAttachmentDoor(sameAgent, door), "cnt-own"},
		{"another agent's run in the same crew", newChatAttachmentDoor(otherAgent, door), "cnt-own"},
		{"an attachment still pending", ownDoor, "cnt-pending"},
		{"an unknown attachment", ownDoor, "cnt-nope"},
	} {
		if rr := tc.d.content(t, tc.id); rr.Code != http.StatusNotFound || rr.Body.Len() > 200 {
			t.Errorf("%s: %d %q", tc.name, rr.Code, rr.Body.String())
		}
	}

	// A run token for another run does not open it either.
	forged := ownDoor
	forged.runTok = newChatAttachmentDoor(sameAgent, door).runTok
	if rr := forged.content(t, "cnt-own"); rr.Code != http.StatusNotFound {
		t.Errorf("another run's token: %d", rr.Code)
	}

	// A blob whose length differs from its row is not served.
	execOrFatal(t, db, `UPDATE attachments SET size_bytes = size_bytes + 1 WHERE id = 'cnt-own'`)
	if rr := ownDoor.content(t, "cnt-own"); rr.Code != http.StatusNotFound {
		t.Errorf("size mismatch served: %d", rr.Code)
	}
}
