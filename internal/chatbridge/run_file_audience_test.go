package chatbridge

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

const runFileChat = "chat-runfile"

// runFileBridge is user-1's private chat holding two blob images: one user-1
// uploaded, one user-2 (a workspace admin who can write there) uploaded.
func runFileBridge(t *testing.T) (*Bridge, *execRecorder, map[string][]byte) {
	t.Helper()
	d := testutil.MigratedDB(t)
	root := t.TempDir()
	blobs := map[string][]byte{"att-owner": []byte("\x89PNG owner private"), "att-admin": []byte("\x89PNG admin upload")}
	statements := []string{
		`INSERT INTO users(id,email) VALUES ('user-1','u1@t.test'),('user-2','u2@t.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws-1','Test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew-1','ws-1','Crew','ops')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent-1','ws-1','crew-1','Agent','valid-slug')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin,visibility) VALUES ('` + runFileChat + `','ws-1','agent-1','user-1','CHAT','UI','private')`,
	}
	for _, statement := range statements {
		if _, err := d.Exec(statement); err != nil {
			t.Fatalf("seed %s: %v", statement, err)
		}
	}
	for id, by := range map[string]string{"att-owner": "user-1", "att-admin": "user-2"} {
		sha := blobDigestForTest(t, root, "ws-1", blobs[id])
		if _, err := d.Exec(`INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, storage, uploaded_by_user_id, created_at)
			VALUES (?,'ws-1','chat',?,?,'image/png',?,?,?,'stored','blob',?,datetime('now'))`,
			id, runFileChat, id+".png", len(blobs[id]), sha, "attachments/ws-1/"+sha[:2]+"/"+sha, by); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	logger := slog.Default()
	store := conversation.NewStore(dir, logger)
	ctr := &execRecorder{scriptedContainer: scriptedContainer{agentOutput: claudeSuccessOutput(0)}}
	orch := orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, logger)
	orch.SetConversationStore(store)
	info := baseInfo()
	b := New(orch, ctr, store, logcollector.NewWriter(dir, logger), &capResolver{info: info}, BridgeConfig{}, logger)
	b.SetAttachmentLookup(chatqueue.NewAttachmentLookup(d.DB).WithBlobRoot(root))
	return b, ctr, blobs
}

func blobDigestForTest(t *testing.T, root, ws string, content []byte) string {
	t.Helper()
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	dir := filepath.Join(root, "attachments", ws, sha[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, sha), content, 0o600); err != nil {
		t.Fatal(err)
	}
	return sha
}

const runFileTurn = "compare these\n\nI've attached 2 files to this message. The paths are relative to your working directory:\n\n" +
	"- attachments/" + runFileChat + "/att-admin/att-admin.png\n" +
	"- attachments/" + runFileChat + "/att-owner/att-owner.png"

// The bridge applies the server's rule to the turn it starts: a workspace
// admin writing in a colleague's private chat gets their own upload (named by
// id, its bytes sent natively to Claude Code, counted in the files hint), and
// the owner's file named in the same message is only said to be unavailable —
// no id, no save command, no bytes read on the host.
func TestHandleChatMessage_RunFileRuleForAColleague(t *testing.T) {
	b, ctr, blobs := runFileBridge(t)
	_ = b.HandleChatMessage(context.Background(), "user-2", runFileChat, runFileTurn, func(ws.ChatEvent) {}, ws.ChatMessageOption{NativeAttachments: true})
	seen := ctr.text()
	if !strings.Contains(seen, "attachment id att-admin") || !strings.Contains(seen, "crewship agent attachment save att-admin") {
		t.Fatalf("the admin's own upload is not offered:\n%s", about(seen))
	}
	if strings.Contains(seen, "attachment id att-owner") || strings.Contains(seen, "attachment save att-owner") || strings.Contains(seen, "attachment read att-owner") {
		t.Fatalf("the owner's file was offered to the admin's run:\n%s", about(seen))
	}
	if !strings.Contains(seen, "- att-owner.png (not available to this run)") {
		t.Fatalf("the owner's file is not named as unavailable:\n%s", about(seen))
	}
	if strings.Contains(seen, base64.StdEncoding.EncodeToString(blobs["att-owner"])) || strings.Contains(seen, "owner private") {
		t.Fatalf("the owner's bytes reached the run natively")
	}
	if !strings.Contains(seen, base64.StdEncoding.EncodeToString(blobs["att-admin"])) {
		t.Fatalf("the admin's own image was not sent natively:\n%s", about(seen))
	}
	if !strings.Contains(seen, "This chat has 1 file. List it with: crewship agent attachment list") {
		t.Fatalf("the files hint does not count the admin's one readable file:\n%s", about(seen))
	}
}

// The chat's creator gets both files natively and the hint counts both.
func TestHandleChatMessage_RunFileRuleForTheCreator(t *testing.T) {
	b, ctr, blobs := runFileBridge(t)
	_ = b.HandleChatMessage(context.Background(), "user-1", runFileChat, runFileTurn, func(ws.ChatEvent) {}, ws.ChatMessageOption{NativeAttachments: true})
	seen := ctr.text()
	for id, data := range blobs {
		if !strings.Contains(seen, "attachment id "+id) || !strings.Contains(seen, base64.StdEncoding.EncodeToString(data)) {
			t.Fatalf("%s not offered or not sent natively:\n%s", id, about(seen))
		}
	}
	if strings.Contains(seen, "not available to this run") {
		t.Fatalf("the creator's run was refused a file:\n%s", about(seen))
	}
	if !strings.Contains(seen, "This chat has 2 files. List them with: crewship agent attachment list") {
		t.Fatalf("files hint:\n%s", about(seen))
	}
}

// A withheld file is never handed to an adapter, by bytes or by path.
func TestTurnAttachments_SkipsWithheld(t *testing.T) {
	b := &Bridge{logger: slog.Default(), attachmentLookup: chatqueue.NewAttachmentLookup(nil)}
	got := b.turnAttachments(&ChatInfo{CLIAdapter: "CLAUDE_CODE", AgentSlug: "scout"}, []chatqueue.StoredAttachment{
		{ID: "att-out", Storage: chatqueue.StorageOutput, RelPath: "attachments/c/att-out/o.png", Withheld: true},
		{ID: "att-blob", Storage: chatqueue.StorageBlob, RelPath: "attachments/c/att-blob/b.png", Withheld: true},
	})
	if len(got) != 0 {
		t.Fatalf("withheld files reached the adapter: %+v", got)
	}
}
