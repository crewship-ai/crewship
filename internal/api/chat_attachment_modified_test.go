package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/ws"
)

// listChatDocAttachments is the chat's Files list as its person reads it.
func (g *crewDocRig) listChatDocAttachments(t *testing.T) []chatAttachmentResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/agent-doc/chats/chat-doc/attachments", nil).WithContext(g.upload)
	req.SetPathValue("agentId", "agent-doc")
	req.SetPathValue("chatId", "chat-doc")
	w := httptest.NewRecorder()
	g.d.sharedFiles.ListAgentChatAttachments(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var rows []chatAttachmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "att-doc" {
		t.Fatalf("rows: %+v", rows)
	}
	return rows
}

// openChatDocPage opens att-doc in its Craft application and returns the Page.
func (g *crewDocRig) openChatDocPage(t *testing.T) string {
	t.Helper()
	w := g.openInChat(g.upload, "att-doc")
	var got craftNativeInitializeResponse
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.PageID == "" {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	return got.PageID
}

// saveChatDocVersion appends a version to the chat file's document as actor,
// through a store carrying published as its Published hook.
func (g *crewDocRig) saveChatDocVersion(t *testing.T, pageID, actor string, base int64, entry string, content []byte, published func(context.Context, artifacts.VersionKey, artifacts.VersionReceipt)) {
	t.Helper()
	v := artifacts.NewVersionStore(g.f.db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft", Published: published})
	_, err := v.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: g.f.wsID, PageID: pageID},
		artifacts.VersionRequest{BaseVersion: base, EntryPoint: entry, Files: map[string]artifacts.VersionFile{entry: {Content: content, MediaType: "application/octet-stream"}}},
		func(context.Context, *sql.Tx) (string, error) { return actor, nil })
	if err != nil {
		t.Fatalf("save as %s: %v", actor, err)
	}
}

// The Files list keeps describing the upload until the file is saved in its
// Craft application; then it also says when, by whom and how large the saved
// file is. A person's save and an agent's save both count, and a document
// kept as the application's own model (Word) has no file size to report.
func TestChatAttachmentListShowsTheLatestSave(t *testing.T) {
	g := newCrewDocRig(t)
	mustExec(t, g.f.db, `UPDATE users SET full_name = 'Ann Owner' WHERE id = ?`, g.f.userID)
	pageID := g.openChatDocPage(t)

	row := g.listChatDocAttachments(t)[0]
	if row.ModifiedAt != nil || row.ModifiedByName != nil || row.CurrentSizeBytes != nil {
		t.Fatalf("version 1 is the upload, not an edit: %+v", row)
	}
	uploaded, uploadedAt := row.SizeBytes, row.CreatedAt

	saved := make([]byte, 4321)
	g.saveChatDocVersion(t, pageID, "user:"+g.f.userID, 1, "workbook.xlsx", saved, nil)
	row = g.listChatDocAttachments(t)[0]
	if row.ModifiedAt == nil || *row.ModifiedAt == "" || row.ModifiedByName == nil || *row.ModifiedByName != "Ann Owner" || row.CurrentSizeBytes == nil || *row.CurrentSizeBytes != 4321 {
		t.Fatalf("after a person's save: %+v", row)
	}
	if row.SizeBytes != uploaded || row.CreatedAt != uploadedAt {
		t.Fatalf("the upload's own size and time changed: %+v", row)
	}
	var latest string
	if err := g.f.db.QueryRow(`SELECT created_at FROM artifact_versions WHERE page_id = ? AND version = 2`, pageID).Scan(&latest); err != nil || *row.ModifiedAt != latest {
		t.Fatalf("modified_at %q is not the saved version's time %q (%v)", *row.ModifiedAt, latest, err)
	}

	g.saveChatDocVersion(t, pageID, "agent:agent-doc", 2, "workbook.xlsx", make([]byte, 99), nil)
	row = g.listChatDocAttachments(t)[0]
	if row.ModifiedByName == nil || *row.ModifiedByName != "Alex" || row.CurrentSizeBytes == nil || *row.CurrentSizeBytes != 99 {
		t.Fatalf("after an agent's save: %+v", row)
	}

	g.saveChatDocVersion(t, pageID, "user:"+g.f.userID, 3, "document.json", []byte(`{"native":true}`), nil)
	row = g.listChatDocAttachments(t)[0]
	if row.ModifiedAt == nil || row.CurrentSizeBytes != nil {
		t.Fatalf("a native model has a time but no file size: %+v", row)
	}
}

// chatAttachmentHintFrames drains observer up to a sentinel and returns the
// chat.attachments_changed frames it saw.
func chatAttachmentHintFrames(t *testing.T, hub *ws.Hub, observer *ws.Observer, channel string) []ws.ServerMessage {
	t.Helper()
	hub.Broadcast(channel, ws.ServerMessage{Type: "test.sentinel", Channel: channel})
	var frames []ws.ServerMessage
	deadline := time.After(3 * time.Second)
	for {
		select {
		case raw := <-observer.Frames():
			var frame ws.ServerMessage
			if err := json.Unmarshal(raw, &frame); err != nil {
				t.Fatal(err)
			}
			if frame.Type == "test.sentinel" {
				return frames
			}
			if frame.Type == chatAttachmentsChangedEvent {
				frames = append(frames, frame)
			}
		case <-deadline:
			t.Fatal("sentinel missing")
		}
	}
}

// A save of a chat file's document tells exactly the chat's audience: the
// hint goes only to the chat's own session and chat-hints channels, which
// admit the chat's person and refuse a colleague outside the private chat,
// and never to the workspace channel. It names nothing. The server's own
// version 1 and a Page that no chat file owns publish nothing.
func TestChatAttachmentSaveHintReachesOnlyTheChatsAudience(t *testing.T) {
	g := newCrewDocRig(t)
	hub := startedTestHub(t)
	hub.SetChannelAuthorizer(ws.NewDBChannelAuthorizer(g.f.db))
	g.d.human.pages.hub = hub
	published := g.d.human.versionPublished()
	if published == nil {
		t.Fatal("the Craft stores carry no Published hook")
	}
	for _, channel := range []string{"session:chat-doc", "chat-hints:chat-doc"} {
		if ok, err := hub.CanSubscribeChannel(t.Context(), g.f.userID, channel); err != nil || !ok {
			t.Fatalf("the chat's person refused %s: %v", channel, err)
		}
		if ok, _ := hub.CanSubscribeChannel(t.Context(), "doc-colleague", channel); ok {
			t.Fatalf("a colleague outside the private chat may subscribe to %s", channel)
		}
	}
	hints := hub.AddObserver("chat-hints:chat-doc", g.f.userID, 16)
	defer hub.RemoveObserver("chat-hints:chat-doc", hints)
	session := hub.AddObserver("session:chat-doc", g.f.userID, 16)
	defer hub.RemoveObserver("session:chat-doc", session)
	workspace := hub.AddObserver("workspace:"+g.f.wsID, "doc-colleague", 16)
	defer hub.RemoveObserver("workspace:"+g.f.wsID, workspace)

	pageID := g.openChatDocPage(t)
	if n := len(chatAttachmentHintFrames(t, hub, hints, "chat-hints:chat-doc")); n != 0 {
		t.Fatalf("opening the file published %d hints", n)
	}
	// Version 1 through the hook itself publishes nothing either.
	published(t.Context(), artifacts.VersionKey{WorkspaceID: g.f.wsID, PageID: pageID}, artifacts.VersionReceipt{Version: 1})

	g.saveChatDocVersion(t, pageID, "user:"+g.f.userID, 1, "workbook.xlsx", make([]byte, 10), published)
	frames := chatAttachmentHintFrames(t, hub, hints, "chat-hints:chat-doc")
	if len(frames) != 1 {
		t.Fatalf("chat-hints frames: %+v", frames)
	}
	raw, _ := json.Marshal(frames[0].Payload)
	if string(raw) != `{"contract_version":1}` {
		t.Fatalf("the hint carries more than its contract: %s", raw)
	}
	if n := len(chatAttachmentHintFrames(t, hub, session, "session:chat-doc")); n != 1 {
		t.Fatalf("session frames: %d", n)
	}
	if n := len(chatAttachmentHintFrames(t, hub, workspace, "workspace:"+g.f.wsID)); n != 0 {
		t.Fatalf("the workspace channel got %d hints", n)
	}

	// A Page no chat file owns: nothing.
	published(t.Context(), artifacts.VersionKey{WorkspaceID: g.f.wsID, PageID: "not-a-chat-doc"}, artifacts.VersionReceipt{Version: 5})
	if n := len(chatAttachmentHintFrames(t, hub, hints, "chat-hints:chat-doc")); n != 0 {
		t.Fatalf("an unrelated Page published %d hints", n)
	}
}
