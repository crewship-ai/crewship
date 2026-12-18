package chatqueue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func blobDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writeBlob places content where the server's blob store would.
func writeBlob(t *testing.T, root, ws string, content []byte) string {
	t.Helper()
	sha := blobDigest(content)
	dir := filepath.Join(root, "attachments", ws, sha[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, sha), content, 0o600); err != nil {
		t.Fatal(err)
	}
	return sha
}

// A turn's attachment paths resolve to output rows by storage key and to blob
// rows by the id in the reference — and only to rows of THIS chat that
// finished uploading.
func TestStoredChatAttachments_OutputAndBlobRows(t *testing.T) {
	db := queueTestDB(t)
	root := t.TempDir()
	png := []byte("png bytes")
	sha := writeBlob(t, root, "ws", png)
	for _, s := range []string{
		`INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, created_at)
		 VALUES ('att-out','ws','chat','chat','old.txt','text/plain',3,'` + blobDigest([]byte("old")) + `','crew/agent/attachments/chat/att-out/old.txt','stored',datetime('now'))`,
		`INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, storage, created_at)
		 VALUES ('att-blob','ws','chat','chat','screen.png','image/png',9,'` + sha + `','attachments/ws/` + sha[:2] + `/` + sha + `','stored','blob',datetime('now'))`,
		`INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, storage, created_at)
		 VALUES ('att-other','ws','chat','other','x.png','image/png',9,'` + sha + `','attachments/ws/` + sha[:2] + `/` + sha + `','stored','blob',datetime('now'))`,
		`INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, storage, created_at)
		 VALUES ('att-pend','ws','chat','chat','half.png','image/png',9,'` + blobDigest([]byte("half")) + `','attachments/ws/xx/yy','pending','blob',datetime('now'))`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	l := NewAttachmentLookup(db).WithBlobRoot(root)
	got, err := l.StoredChatAttachments(context.Background(), "ws", "chat", "crew", "agent", []string{
		"attachments/chat/att-out/old.txt",
		"attachments/chat/att-blob/screen.png",
		"attachments/chat/att-other/x.png",        // another chat's id under this chat's prefix
		"attachments/other/att-other/x.png",       // another chat's prefix
		"attachments/chat/att-pend/half.png",      // not published
		"attachments/chat/att-blob/renamed.png",   // filename must match the row
		"attachments/chat/att-blob/../../x/y.png", // traversal
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("resolved %d attachments, want 2: %+v", len(got), got)
	}
	if got[0].ID != "att-out" || got[0].Storage != StorageOutput {
		t.Errorf("output row = %+v", got[0])
	}
	b := got[1]
	if b.ID != "att-blob" || b.Storage != StorageBlob || b.SHA256 != sha || b.WorkspaceID != "ws" ||
		b.RelPath != "attachments/chat/att-blob/screen.png" || b.ContentType != "image/png" {
		t.Errorf("blob row = %+v", b)
	}

	data, err := l.ReadBlob(b, 1<<20)
	if err != nil || string(data) != "png bytes" {
		t.Fatalf("ReadBlob = %q, %v", data, err)
	}
	// Over the limit, an output row, a bad digest, a bad workspace, no root:
	// all refused.
	if _, err := l.ReadBlob(b, 3); !errors.Is(err, ErrBlobUnavailable) {
		t.Errorf("over limit: %v", err)
	}
	// Even when a blob with the output row's digest exists, an output row is
	// not read from the blob tree.
	writeBlob(t, root, "ws", []byte("old"))
	if _, err := l.ReadBlob(got[0], 1<<20); !errors.Is(err, ErrBlobUnavailable) {
		t.Errorf("output row read as blob: %v", err)
	}
	bad := b
	bad.SHA256 = "../../etc/passwd"
	if _, err := l.ReadBlob(bad, 1<<20); !errors.Is(err, ErrBlobUnavailable) {
		t.Errorf("bad digest: %v", err)
	}
	bad = b
	bad.WorkspaceID = "../ws"
	if _, err := l.ReadBlob(bad, 1<<20); !errors.Is(err, ErrBlobUnavailable) {
		t.Errorf("bad workspace: %v", err)
	}
	if _, err := NewAttachmentLookup(db).ReadBlob(b, 1<<20); !errors.Is(err, ErrBlobUnavailable) {
		t.Errorf("no root: %v", err)
	}
}

// The prompt hint counts what the agent's list would show: in the sender's
// own private chat every stored file, in someone else's private chat only the
// files the sender uploaded there; nothing of another agent, nothing in a
// group or shared chat, nothing without a blob store.
func TestPrivateChatFileCount(t *testing.T) {
	db := queueTestDB(t)
	sha := blobDigest([]byte("x"))
	for _, s := range []string{
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin,visibility) VALUES ('group','ws','agent','alice','CHAT','UI','group')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin,visibility) VALUES ('mission','ws','agent',NULL,'MISSION','UI','private')`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	for _, row := range []struct{ id, chat, state, storage, by string }{
		{"c1", "chat", "stored", "blob", "alice"}, {"c2", "chat", "stored", "blob", ""},
		{"c-bob", "chat", "stored", "blob", "bob"},
		{"c-pend", "chat", "pending", "blob", "alice"}, {"c-out", "chat", "stored", "output", ""},
		{"o1", "other", "stored", "blob", ""}, {"g1", "group", "stored", "blob", ""}, {"m1", "mission", "stored", "blob", ""},
	} {
		if _, err := db.Exec(`INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, storage, uploaded_by_user_id, created_at)
			VALUES (?,'ws','chat',?,?,'text/plain',1,?,?,?,?,NULLIF(?,''),datetime('now'))`, row.id, row.chat, row.id+".txt", sha, "k/"+row.id, row.state, row.storage, row.by); err != nil {
			t.Fatalf("seed %s: %v", row.id, err)
		}
	}
	l := NewAttachmentLookup(db).WithBlobRoot(t.TempDir())
	for _, tc := range []struct {
		name, chat, agent, user string
		want                    int
	}{
		{"own private chat (the legacy output row counts, the pending one not)", "chat", "agent", "alice", 4},
		{"another chat", "other", "agent", "alice", 1},
		{"someone else's private chat: only the sender's own upload", "chat", "agent", "bob", 1},
		{"someone else's private chat, nothing uploaded", "other", "agent", "bob", 0},
		{"another agent", "chat", "agent-x", "alice", 0},
		{"group chat", "group", "agent", "alice", 0},
		{"shared chat without a creator", "mission", "agent", "alice", 0},
		{"no user", "chat", "agent", "", 0},
	} {
		got, err := l.PrivateChatFileCount(context.Background(), "ws", RunFileReader{ChatID: tc.chat, AgentID: tc.agent, PersonID: tc.user})
		if err != nil || got != tc.want {
			t.Errorf("%s: %d %v, want %d", tc.name, got, err, tc.want)
		}
	}
	if got, _ := l.PrivateChatFileCount(context.Background(), "ws", RunFileReader{ChatID: "chat", AgentID: "agent", PersonID: "alice", Derived: true}); got != 0 {
		t.Errorf("derived run counted %d", got)
	}
	if got, _ := NewAttachmentLookup(db).PrivateChatFileCount(context.Background(), "ws", RunFileReader{ChatID: "chat", AgentID: "agent", PersonID: "alice"}); got != 0 {
		t.Errorf("no blob store: the list answers scope none, but the hint counted %d", got)
	}

	// The same rule, file by file: what a turn may be handed.
	ids := []string{"c1", "c2", "c-bob", "c-out", "o1", "g1", "m1"}
	for _, tc := range []struct {
		name string
		r    RunFileReader
		want string
	}{
		{"creator", RunFileReader{ChatID: "chat", AgentID: "agent", PersonID: "alice"}, "c-bob,c-out,c1,c2"},
		{"colleague in the creator's private chat", RunFileReader{ChatID: "chat", AgentID: "agent", PersonID: "bob"}, "c-bob"},
		{"no person", RunFileReader{ChatID: "chat", AgentID: "agent"}, ""},
		{"derived run", RunFileReader{ChatID: "chat", AgentID: "agent", PersonID: "alice", Derived: true}, ""},
		{"another agent", RunFileReader{ChatID: "chat", AgentID: "agent-x", PersonID: "alice"}, ""},
		{"group chat, any member", RunFileReader{ChatID: "group", AgentID: "agent", PersonID: "bob"}, "g1"},
		{"shared chat without a creator", RunFileReader{ChatID: "mission", AgentID: "agent", PersonID: "bob"}, "m1"},
	} {
		got, err := l.RunReadableAttachments(context.Background(), "ws", tc.r, ids)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var keys []string
		for _, id := range ids {
			if got[id] {
				keys = append(keys, id)
			}
		}
		sort.Strings(keys)
		if s := strings.Join(keys, ","); s != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, s, tc.want)
		}
	}
}
