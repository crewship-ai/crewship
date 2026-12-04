package api

// Chat v5 "Remember from this chat": the card's save, Undo and list, end to
// end against a migrated SQLite database and a temporary host tree.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/memory"
)

const memSaveChat = "chat-remember-1"

func (f *memMutFixture) serveChatMemory(caller memEntryCaller) *httptest.Server {
	h := NewMemoryMutationHandler(f.db, f.storage, f.blobs, newTestLogger(), memMutMaster)
	as := func(next http.HandlerFunc) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next(w, r.WithContext(withWorkspace(withUser(r.Context(), &AuthUser{ID: caller.userID}), memMutWS, caller.role)))
		})
	}
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/agents/{agentId}/chats/{chatId}/memory-saves", as(h.ListChatMemorySaves))
	mux.Handle("POST /api/v1/agents/{agentId}/chats/{chatId}/memory-saves", as(h.SaveChatMemory))
	mux.Handle("DELETE /api/v1/agents/{agentId}/chats/{chatId}/memory-saves/{saveId}", as(h.UndoChatMemorySave))
	srv := httptest.NewServer(mux)
	f.t.Cleanup(srv.Close)
	return srv
}

func (f *memMutFixture) seedChat(id, owner, visibility string) {
	f.t.Helper()
	execOrFatal(f.t, f.db, `INSERT INTO chats (id, agent_id, workspace_id, created_by, visibility) VALUES (?, ?, ?, ?, ?)`,
		id, memMutAgent, memMutWS, owner, visibility)
}

func (f *memMutFixture) peerCard(userID string) string {
	f.t.Helper()
	root, err := memory.HostAgentMemoryRoot(f.storage, memMutCrew, memMutSlug)
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := os.ReadFile(memory.PeerPaths{AgentDir: root}.CardPath(memory.UserSlug(userID, memMutWS)))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *memMutFixture) crewMemory() string {
	f.t.Helper()
	root, err := memory.HostCrewMemoryRoot(f.storage, memMutCrew)
	if err != nil {
		f.t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "CREW.md"))
	return string(b)
}

func (f *memMutFixture) agentMemory() string {
	f.t.Helper()
	b, _ := os.ReadFile(f.agentFile("AGENT.md"))
	return string(b)
}

func chatMemoryCall(t *testing.T, srv *httptest.Server, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, srv.URL+"/api/v1/agents/"+memMutAgent+"/chats/"+path, reader)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func threeLines() map[string]any {
	return map[string]any{"operation_id": "mp_1", "items": []map[string]any{
		{"text": "The weekly report goes out on Mondays at 8:00.", "destination": "agent"},
		{"text": "Pavel prefers tables over prose.", "destination": "you"},
		{"text": "Tomáš Krejčí calls the SME loans.", "destination": "crew"},
	}}
}

func TestChatMemorySave_SavesEachLineWhereChosenAndUndoesExactlyThem(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedChat(memSaveChat, "test-user-id", "private")
	srv := f.serveChatMemory(memEntryCaller{userID: "test-user-id", role: "OWNER"})

	status, out := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", threeLines())
	if status != http.StatusCreated || out["state"] != "saved" {
		t.Fatalf("save: %d %v", status, out)
	}
	counts := out["counts"].(map[string]any)
	if counts["agent"] != 1.0 || counts["you"] != 1.0 || counts["crew"] != 1.0 {
		t.Fatalf("counts %v", counts)
	}
	if !strings.Contains(f.agentMemory(), "- The weekly report goes out on Mondays at 8:00.\n") {
		t.Fatalf("AGENT.md = %q", f.agentMemory())
	}
	if !strings.Contains(f.crewMemory(), "- Tomáš Krejčí calls the SME loans.\n") {
		t.Fatalf("CREW.md = %q", f.crewMemory())
	}
	if f.peerCard("test-user-id") != "- Pavel prefers tables over prose.\n" {
		t.Fatalf("peer card = %q", f.peerCard("test-user-id"))
	}
	var indexed int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM peer_cards WHERE agent_id = ? AND user_id = ? AND bytes > 0`, memMutAgent, "test-user-id").Scan(&indexed)
	if indexed != 1 {
		t.Fatalf("the Memory panel lists cards from peer_cards; rows = %d", indexed)
	}

	// A retry answers with the first save and writes nothing again.
	status, again := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", threeLines())
	if status != http.StatusOK || again["idempotent"] != true || again["id"] != out["id"] {
		t.Fatalf("retry: %d %v", status, again)
	}
	if strings.Count(f.agentMemory(), "weekly report") != 1 || strings.Count(f.peerCard("test-user-id"), "tables") != 1 {
		t.Fatal("a retried save wrote twice")
	}

	status, list := chatMemoryCall(t, srv, "GET", memSaveChat+"/memory-saves", nil)
	saves, _ := list["saves"].([]any)
	if status != http.StatusOK || len(saves) != 1 || list["last_saved_at"] == nil {
		t.Fatalf("list: %d %v", status, list)
	}

	status, undone := chatMemoryCall(t, srv, "DELETE", memSaveChat+"/memory-saves/"+out["id"].(string), nil)
	if status != http.StatusOK || undone["state"] != "undone" {
		t.Fatalf("undo: %d %v", status, undone)
	}
	if strings.Contains(f.agentMemory(), "weekly report") || strings.Contains(f.crewMemory(), "SME loans") || strings.Contains(f.peerCard("test-user-id"), "tables") {
		t.Fatalf("undo left lines: agent %q crew %q you %q", f.agentMemory(), f.crewMemory(), f.peerCard("test-user-id"))
	}
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM peer_cards WHERE agent_id = ? AND user_id = ?`, memMutAgent, "test-user-id").Scan(&indexed)
	if indexed != 0 {
		t.Fatalf("an emptied card leaves no index row behind; rows = %d", indexed)
	}
	status, again = chatMemoryCall(t, srv, "DELETE", memSaveChat+"/memory-saves/"+out["id"].(string), nil)
	if status != http.StatusOK || again["idempotent"] != true {
		t.Fatalf("second undo: %d %v", status, again)
	}
	status, list = chatMemoryCall(t, srv, "GET", memSaveChat+"/memory-saves", nil)
	if status != http.StatusOK || list["last_saved_at"] != nil {
		t.Fatalf("an undone save is not the last memory update: %v", list)
	}
}

// Save, Undo, Save again (live on dev3): the undone save never answers as a
// save, and the next save of the same card writes every line again.
func TestChatMemorySave_SavingAgainAfterUndoWritesAgain(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedChat(memSaveChat, "test-user-id", "private")
	srv := f.serveChatMemory(memEntryCaller{userID: "test-user-id", role: "OWNER"})

	status, first := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", threeLines())
	if status != http.StatusCreated {
		t.Fatalf("save: %d %v", status, first)
	}
	if status, _ := chatMemoryCall(t, srv, "DELETE", memSaveChat+"/memory-saves/"+first["id"].(string), nil); status != http.StatusOK {
		t.Fatalf("undo: %d", status)
	}

	status, replay := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", threeLines())
	if status != http.StatusConflict || replay["code"] != "save_undone" {
		t.Fatalf("a replay of the undone save must not report success: %d %v", status, replay)
	}
	if strings.Contains(f.agentMemory(), "weekly report") || strings.Contains(f.peerCard("test-user-id"), "tables") {
		t.Fatal("the refused replay wrote")
	}

	again := threeLines()
	again["operation_id"] = "mp_1~1"
	status, second := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", again)
	if status != http.StatusCreated || second["state"] != "saved" || second["id"] == first["id"] {
		t.Fatalf("save after undo: %d %v", status, second)
	}
	if !strings.Contains(f.agentMemory(), "weekly report") || !strings.Contains(f.crewMemory(), "SME loans") || f.peerCard("test-user-id") != "- Pavel prefers tables over prose.\n" {
		t.Fatalf("save after undo did not write: agent %q crew %q you %q", f.agentMemory(), f.crewMemory(), f.peerCard("test-user-id"))
	}

	// After a reload the card reads the list: the new save is the saved one.
	status, list := chatMemoryCall(t, srv, "GET", memSaveChat+"/memory-saves", nil)
	saves, _ := list["saves"].([]any)
	if status != http.StatusOK || len(saves) != 2 || list["last_saved_at"] == nil {
		t.Fatalf("list: %d %v", status, list)
	}
	states := map[string]string{}
	for _, s := range saves {
		row := s.(map[string]any)
		states[row["operation_id"].(string)] = row["state"].(string)
	}
	if states["mp_1"] != "undone" || states["mp_1~1"] != "saved" {
		t.Fatalf("states %v", states)
	}
}

func TestChatMemorySave_UndoKeepsAnAboutYouLineThatWasThereBefore(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedChat(memSaveChat, "test-user-id", "private")
	srv := f.serveChatMemory(memEntryCaller{userID: "test-user-id", role: "OWNER"})
	first := map[string]any{"operation_id": "mp_a", "items": []map[string]any{{"text": "Pavel prefers tables.", "destination": "you"}}}
	if status, out := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", first); status != http.StatusCreated {
		t.Fatalf("first save: %d %v", status, out)
	}
	second := map[string]any{"operation_id": "mp_b", "items": []map[string]any{{"text": "Pavel prefers tables.", "destination": "you"}}}
	status, out := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", second)
	if status != http.StatusCreated {
		t.Fatalf("second save: %d %v", status, out)
	}
	if status, _ := chatMemoryCall(t, srv, "DELETE", memSaveChat+"/memory-saves/"+out["id"].(string), nil); status != http.StatusOK {
		t.Fatalf("undo: %d", status)
	}
	if f.peerCard("test-user-id") != "- Pavel prefers tables.\n" {
		t.Fatalf("undo removed a line the first save wrote: %q", f.peerCard("test-user-id"))
	}
}

func TestChatMemorySave_RefusesSecretsBeforeWritingAnything(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedChat(memSaveChat, "test-user-id", "private")
	srv := f.serveChatMemory(memEntryCaller{userID: "test-user-id", role: "OWNER"})
	for _, secret := range []string{"VPN password is Kr8-lending-2026", "Deploy with ghp_" + strings.Repeat("a", 36)} {
		body := map[string]any{"operation_id": "mp_s", "items": []map[string]any{
			{"text": "Reports go out on Mondays.", "destination": "agent"},
			{"text": secret, "destination": "you"},
		}}
		status, out := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", body)
		if status != http.StatusUnprocessableEntity || out["kind"] != "scrubber" || out["index"] != 1.0 {
			t.Fatalf("%q: %d %v", secret, status, out)
		}
	}
	if f.agentMemory() != "" || f.peerCard("test-user-id") != "" {
		t.Fatal("a refused save wrote a line")
	}
	var rows int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM chat_memory_saves`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("a refused save left %d rows", rows)
	}
}

// A credential hidden with invisible characters (zero-width, soft hyphen) or
// spelled in full-width forms is refused for every destination before
// anything is written. A line about you goes to the person's card directly,
// so the pre-check is its only guard.
func TestChatMemorySave_RefusesAHiddenCredential(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedChat(memSaveChat, "test-user-id", "private")
	srv := f.serveChatMemory(memEntryCaller{userID: "test-user-id", role: "OWNER"})
	hidden := []string{
		"my pass\u200bword is hunter2",
		"my pass\u00adword is hunter2",
		"Password\uff1a hunter2",
		"\uff4d\uff59 \uff50\uff41\uff53\uff53\uff57\uff4f\uff52\uff44 \uff49\uff53 \uff48\uff55\uff4e\uff54\uff45\uff52\uff12",
		"The key is AKIA\u00adIOSFODNN7EXAMPLE",
	}
	for i, secret := range hidden {
		for _, dest := range []string{"you", "agent", "crew"} {
			body := map[string]any{"operation_id": fmt.Sprintf("mp_h%d_%s", i, dest), "items": []map[string]any{
				{"text": "Reports go out on Mondays.", "destination": "agent"},
				{"text": secret, "destination": dest},
			}}
			status, out := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", body)
			if status != http.StatusUnprocessableEntity || out["kind"] != "scrubber" || out["index"] != 1.0 {
				t.Fatalf("%q to %s: %d %v", secret, dest, status, out)
			}
		}
	}
	if f.agentMemory() != "" || f.crewMemory() != "" || f.peerCard("test-user-id") != "" {
		t.Fatal("a refused save wrote a line")
	}
	// Ordinary text with those characters on purpose still saves.
	body := map[string]any{"operation_id": "mp_plain", "items": []map[string]any{
		{"text": "Calls the project \uff21\uff22\uff23", "destination": "you"},
	}}
	if status, out := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", body); status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("plain line: %d %v", status, out)
	}
}

func TestChatMemorySave_FailedLineRollsBackTheLinesBeforeIt(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedChat(memSaveChat, "test-user-id", "private")
	execOrFatal(t, f.db, `INSERT INTO user_peer_consent (user_id, workspace_id, opted_out) VALUES (?, ?, 1)`, "test-user-id", memMutWS)
	srv := f.serveChatMemory(memEntryCaller{userID: "test-user-id", role: "OWNER"})
	status, out := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", threeLines())
	if status != http.StatusConflict || out["code"] != "personal_memory_off" || out["index"] != 1.0 {
		t.Fatalf("personal memory off: %d %v", status, out)
	}
	if strings.Contains(f.agentMemory(), "weekly report") {
		t.Fatalf("the agent line was not taken back: %q", f.agentMemory())
	}
	var rows int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM chat_memory_saves`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("a failed save left %d rows", rows)
	}
	// The same proposal saves once the line is moved.
	body := threeLines()
	body["items"].([]map[string]any)[1]["destination"] = "agent"
	if status, out := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", body); status != http.StatusCreated {
		t.Fatalf("save after fixing: %d %v", status, out)
	}
	if strings.Count(f.agentMemory(), "weekly report") != 1 {
		t.Fatalf("AGENT.md = %q", f.agentMemory())
	}
}

func TestChatMemorySave_CompensationOutlivesRequest(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedChat(memSaveChat, "test-user-id", "private")
	h := NewMemoryMutationHandler(f.db, f.storage, f.blobs, newTestLogger(), memMutMaster)
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.SetPathValue("agentId", memMutAgent)
	r.SetPathValue("chatId", memSaveChat)
	r = r.WithContext(withWorkspace(withUser(r.Context(), &AuthUser{ID: "test-user-id"}), memMutWS, "OWNER"))
	c, ok := h.resolveChatMemoryChat(httptest.NewRecorder(), r)
	if !ok {
		t.Fatal("could not resolve chat")
	}
	saveID := "save-to-recover"
	execOrFatal(t, f.db, `INSERT INTO chat_memory_saves (id, workspace_id, chat_id, agent_id, user_id, operation_id, created_at)
		VALUES (?, ?, ?, ?, ?, 'mp_retry', '2000-01-01T00:00:00Z')`, saveID, c.wsID, c.chatID, c.agent.agentID, c.userID)
	entry, failure := h.saveChatMemoryItem(r, c, saveID, 0, ChatMemorySaveItem{Text: "Reports go out on Fridays.", Destination: "agent"})
	if failure != nil {
		t.Fatalf("write the first line: %+v", failure)
	}
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	cancelled := r.WithContext(ctx)
	// Model an unavailable write target during compensation by refusing
	// the peer edit until the caller turns personal memory back on.
	peer, failure := h.saveChatMemoryItem(r, c, saveID, 1, ChatMemorySaveItem{Text: "I like tables.", Destination: "you"})
	if failure != nil {
		t.Fatalf("write the peer line: %+v", failure)
	}
	execOrFatal(t, f.db, `INSERT INTO user_peer_consent (user_id, workspace_id, opted_out) VALUES (?, ?, 1)`, c.userID, c.wsID)
	if err := h.rollbackChatMemoryItems(cancelled, c, saveID, []chatMemorySavedItem{entry, peer}); err == nil {
		t.Fatal("compensation should fail while the card cannot be edited")
	}
	receipt, ok, err := h.loadChatMemorySave(r.Context(), c, "id = ?", saveID)
	if err != nil || !ok || !receipt.compensating || len(receipt.Items) != 2 {
		t.Fatalf("lost the pending receipt: %+v, %v, %v", receipt, ok, err)
	}
	if !receipt.Items[0].Compensated || receipt.Items[1].Compensated || strings.Contains(f.agentMemory(), entry.Entry) {
		t.Fatalf("did not preserve partial cleanup progress: %+v", receipt.Items)
	}
	execOrFatal(t, f.db, `DELETE FROM user_peer_consent WHERE user_id = ? AND workspace_id = ?`, c.userID, c.wsID)
	// Retry through the public route. The stale receipt is undone before the
	// same proposal is accepted with a fresh save and fresh per-line IDs.
	srv := f.serveChatMemory(memEntryCaller{userID: c.userID, role: "OWNER"})
	body := map[string]any{"operation_id": "mp_retry", "items": []map[string]string{{"text": "Replacement note.", "destination": "agent"}}}
	status, out := chatMemoryCall(t, srv, http.MethodPost, memSaveChat+"/memory-saves", body)
	if status != http.StatusCreated || out["id"] == saveID {
		t.Fatalf("retry did not complete as a fresh save: %d %v", status, out)
	}
	if strings.Contains(f.agentMemory(), entry.Entry) || f.peerCard(c.userID) != "" || !strings.Contains(f.agentMemory(), "Replacement note.") {
		t.Fatalf("unexpected memory after recovery: agent %q, peer %q", f.agentMemory(), f.peerCard(c.userID))
	}
	if _, found, err := h.loadChatMemorySave(r.Context(), c, "id = ?", saveID); err != nil || found {
		t.Fatalf("completed compensation left a receipt: found %v, error %v", found, err)
	}
}

func TestChatMemorySave_GatesFollowTheEntryRoutes(t *testing.T) {
	f := newMemMutFixture(t)
	seedEntryMember(f, "member-plain", "MEMBER", `["chat"]`)
	f.seedChat("chat-member", "member-plain", "private")
	srv := f.serveChatMemory(memEntryCaller{userID: "member-plain", role: "MEMBER"})

	agentLine := map[string]any{"operation_id": "mp_m1", "items": []map[string]any{{"text": "Reports go out on Mondays.", "destination": "agent"}}}
	if status, out := chatMemoryCall(t, srv, "POST", "chat-member/memory-saves", agentLine); status != http.StatusForbidden || out["index"] != 0.0 {
		t.Fatalf("a member without memory.write may not write the agent's memory: %d %v", status, out)
	}
	ownLine := map[string]any{"operation_id": "mp_m2", "items": []map[string]any{{"text": "I prefer short answers.", "destination": "you"}}}
	if status, out := chatMemoryCall(t, srv, "POST", "chat-member/memory-saves", ownLine); status != http.StatusCreated {
		t.Fatalf("anyone may keep notes about themselves: %d %v", status, out)
	}
	if f.peerCard("member-plain") != "- I prefer short answers.\n" {
		t.Fatalf("peer card = %q", f.peerCard("member-plain"))
	}
}

func TestChatMemorySave_OnlyTheOwnersPrivateChat(t *testing.T) {
	f := newMemMutFixture(t)
	seedEntryMember(f, "other", "MEMBER", `["chat","memory.write"]`)
	f.seedChat("chat-other", "other", "private")
	f.seedChat("chat-group", "test-user-id", "group")
	srv := f.serveChatMemory(memEntryCaller{userID: "test-user-id", role: "OWNER"})
	for _, chat := range []string{"chat-other", "chat-group", "chat-missing"} {
		if status, _ := chatMemoryCall(t, srv, "POST", chat+"/memory-saves", threeLines()); status != http.StatusNotFound {
			t.Fatalf("%s: status %d, want 404", chat, status)
		}
		if status, _ := chatMemoryCall(t, srv, "GET", chat+"/memory-saves", nil); status != http.StatusNotFound {
			t.Fatalf("%s list: status %d, want 404", chat, status)
		}
	}
}

func TestChatMemorySave_ValidatesTheRequest(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedChat(memSaveChat, "test-user-id", "private")
	srv := f.serveChatMemory(memEntryCaller{userID: "test-user-id", role: "OWNER"})
	many := []map[string]any{}
	for i := 0; i < 13; i++ {
		many = append(many, map[string]any{"text": "x", "destination": "agent"})
	}
	for name, body := range map[string]map[string]any{
		"no operation id": {"items": []map[string]any{{"text": "x", "destination": "agent"}}},
		"no items":        {"operation_id": "mp_v"},
		"too many":        {"operation_id": "mp_v", "items": many},
		"bad destination": {"operation_id": "mp_v", "items": []map[string]any{{"text": "x", "destination": "team"}}},
		"empty text":      {"operation_id": "mp_v", "items": []map[string]any{{"text": "  ", "destination": "agent"}}},
		"long text":       {"operation_id": "mp_v", "items": []map[string]any{{"text": strings.Repeat("y", 501), "destination": "agent"}}},
	} {
		if status, out := chatMemoryCall(t, srv, "POST", memSaveChat+"/memory-saves", body); status != http.StatusBadRequest {
			t.Fatalf("%s: %d %v", name, status, out)
		}
	}
}
