package chatbridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

// attachmentBridge is a bridge over a chat with one stored upload,
// attachments/<chat>/att-1/screen.png, and the attachment lookup enabled.
func attachmentBridge(t *testing.T) (*Bridge, *conversation.Store) {
	t.Helper()
	b, conv, _ := attachmentBridgeDB(t)
	return b, conv
}

// attachmentBridgeDB is attachmentBridge that also returns its database.
func attachmentBridgeDB(t *testing.T) (*Bridge, *conversation.Store, *sql.DB) {
	t.Helper()
	d := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO users(id,email) VALUES ('user-1','u1@t.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws','Test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew-1','ws','Crew','test-crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent-1','ws','crew-1','Agent','test-agent')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('` + queueChat + `','ws','agent-1','user-1','CHAT','UI')`,
		`INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, created_at)
		 VALUES ('att-1','ws','chat','` + queueChat + `','screen.png','image/png',1234,'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','crew-1/test-agent/attachments/` + queueChat + `/att-1/screen.png','stored',datetime('now'))`,
	} {
		if _, err := d.Exec(statement); err != nil {
			t.Fatalf("seed %s: %v", statement, err)
		}
	}
	dir := t.TempDir()
	logger := slog.Default()
	conv := conversation.NewStore(dir, logger)
	info := queueChatInfo()
	info.WorkspaceID = "ws"
	resolver := &queueResolver{countingResolver: countingResolver{mockResolver: mockResolver{info: info}}}
	ctr := &countingFailContainer{}
	b := New(orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, logger), ctr, conv, logcollector.NewWriter(dir, logger), resolver, BridgeConfig{}, logger)
	b.SetChatQueue(chatqueue.NewStore(d.DB), nil)
	b.SetAttachmentLookup(chatqueue.NewAttachmentLookup(d.DB))
	return b, conv, d.DB
}

func savedUserMetadata(t *testing.T, conv *conversation.Store) map[string]any {
	t.Helper()
	msgs, err := conv.Read(context.Background(), queueChat, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Role == conversation.RoleUser {
			raw, _ := json.Marshal(m.Metadata)
			var out map[string]any
			_ = json.Unmarshal(raw, &out)
			return out
		}
	}
	t.Fatal("no user message saved")
	return nil
}

const attachedTurn = "what is on this screen?\n\nI've attached a file to this message. The path is relative to your working directory:\n\n- attachments/" + queueChat + "/att-1/screen.png"

// V15: with the Chat v5 opt-in the saved message records its files, so a
// reload can show them again without reading the message text.
func TestMessageAttachments_SavedWithMessage(t *testing.T) {
	b, conv := attachmentBridge(t)
	_ = b.HandleChatMessage(context.Background(), "user-1", queueChat, attachedTurn, func(ws.ChatEvent) {}, ws.ChatMessageOption{NativeAttachments: true})
	meta := savedUserMetadata(t, conv)
	list, _ := meta["attachments"].([]any)
	if len(list) != 1 {
		t.Fatalf("attachments metadata %v", meta)
	}
	a := list[0].(map[string]any)
	want := map[string]any{
		"id": "att-1", "filename": "screen.png", "content_type": "image/png", "size_bytes": float64(1234),
		"path":        "attachments/" + queueChat + "/att-1/screen.png",
		"preview_url": "/api/v1/agents/agent-1/chats/" + queueChat + "/attachments/att-1?workspace_id=ws",
	}
	for k, v := range want {
		if a[k] != v {
			t.Fatalf("%s = %v, want %v (%v)", k, a[k], v, a)
		}
	}
}

// A classic send (no opt-in) is saved exactly as before: no attachment record.
func TestMessageAttachments_FlagOffUnchanged(t *testing.T) {
	b, conv := attachmentBridge(t)
	_ = b.HandleChatMessage(context.Background(), "user-1", queueChat, attachedTurn, func(ws.ChatEvent) {})
	if meta := savedUserMetadata(t, conv); meta != nil {
		if _, ok := meta["attachments"]; ok {
			t.Fatalf("classic send gained attachment metadata: %v", meta)
		}
	}
}

// A path that is not a stored upload of this chat is not recorded.
func TestMessageAttachments_UnknownPathNotRecorded(t *testing.T) {
	b, conv := attachmentBridge(t)
	turn := "look\n\nI've attached a file to this message. The path is relative to your working directory:\n\n- attachments/" + queueChat + "/att-9/other.png"
	_ = b.HandleChatMessage(context.Background(), "user-1", queueChat, turn, func(ws.ChatEvent) {}, ws.ChatMessageOption{NativeAttachments: true})
	if meta := savedUserMetadata(t, conv); meta != nil {
		if _, ok := meta["attachments"]; ok {
			t.Fatalf("unknown path recorded: %v", meta)
		}
	}
}
