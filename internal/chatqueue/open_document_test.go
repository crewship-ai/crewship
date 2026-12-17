package chatqueue

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// openDocumentDB is queueTestDB with chat files: a stored blob workbook and a
// drawing in "chat", a pending upload, a legacy output row, a file of
// another chat and a group chat's file.
func openDocumentDB(t *testing.T) *AttachmentLookup {
	t.Helper()
	db := queueTestDB(t)
	sha := blobDigest([]byte("x"))
	if _, err := db.Exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin,visibility) VALUES ('group','ws','agent','alice','CHAT','UI','group')`); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ id, chat, name, state, storage string }{
		{"book", "chat", "sales-2026.xlsx", "stored", "blob"},
		{"plan", "chat", "Floor Plan.DXF", "stored", "blob"},
		{"pend", "chat", "late.docx", "pending", "blob"},
		{"legacy", "chat", "old.pdf", "stored", "output"},
		{"elsewhere", "other", "other.xlsx", "stored", "blob"},
		{"grp", "group", "group.xlsx", "stored", "blob"},
	} {
		if _, err := db.Exec(`INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, storage, created_at)
			VALUES (?,'ws','chat',?,?,'application/octet-stream',1,?,?,?,?,datetime('now'))`, row.id, row.chat, row.name, sha, "k/"+row.id, row.state, row.storage); err != nil {
			t.Fatalf("seed %s: %v", row.id, err)
		}
	}
	return NewAttachmentLookup(db)
}

// withChatDocuments creates the chat's Craft documents table in the shape
// #5909 adds and makes "book" a ready Sheet at version 3 (version 2 kept).
func withChatDocuments(t *testing.T, l *AttachmentLookup) {
	t.Helper()
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS chat_attachment_documents (
			page_id TEXT NOT NULL PRIMARY KEY, workspace_id TEXT NOT NULL, chat_id TEXT NOT NULL,
			attachment_id TEXT UNIQUE, source_sha256 TEXT NOT NULL, application TEXT NOT NULL,
			state TEXT NOT NULL DEFAULT 'preparing', created_by TEXT, created_at TEXT, ready_at TEXT, shared_at TEXT)`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,private_audience,spec_json) VALUES('page-book','ws','page-book','page-book','alice',1,'{}')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,private_audience,spec_json) VALUES('page-plan','ws','page-plan','page-plan','alice',1,'{}')`,
		`INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,attachment_id,source_sha256,application,state) VALUES('page-book','ws','chat','book','` + strings.Repeat("a", 64) + `','gridcraft','ready')`,
		`INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,attachment_id,source_sha256,application,state) VALUES('page-plan','ws','chat','plan','` + strings.Repeat("b", 64) + `','cadcraft','preparing')`,
		`INSERT INTO artifact_version_heads(workspace_id,page_id,content_type,latest_version) VALUES('ws','page-book','gridcraft',3)`,
		`INSERT INTO artifact_versions(workspace_id,page_id,version,manifest_json,actor,created_at) VALUES('ws','page-book',2,'{}','alice','2026-12-16T10:00:00Z')`,
		`INSERT INTO artifact_versions(workspace_id,page_id,version,manifest_json,actor,created_at) VALUES('ws','page-book',3,'{}','alice','2026-12-17T10:00:00Z')`,
	} {
		if _, err := l.db.Exec(s); err != nil {
			t.Fatalf("seed %s: %v", s, err)
		}
	}
}

// A plain chat upload open beside the person's own private chat resolves to
// what the server knows: its name, format and version 1, whatever the client
// said beyond the id.
func TestResolveOpenDocument_PlainUpload(t *testing.T) {
	l := openDocumentDB(t)
	ctx := context.Background()
	doc, err := l.ResolveOpenDocument(ctx, "ws", "chat", "agent", "alice", OpenDocumentRequest{AttachmentID: "plan", Editing: true})
	if err != nil {
		t.Fatal(err)
	}
	want := OpenDocument{AttachmentID: "plan", Name: "Floor Plan.DXF", Format: "dxf", Version: 1, LatestVersion: 1, View: OpenDocumentEditing}
	if doc != want {
		t.Fatalf("got %+v, want %+v", doc, want)
	}
	// Without the documents table no later version exists, nor any page.
	for _, req := range []OpenDocumentRequest{{AttachmentID: "plan", Version: 2}, {PageID: "page-plan"}} {
		if _, err := l.ResolveOpenDocument(ctx, "ws", "chat", "agent", "alice", req); !errors.Is(err, ErrOpenDocumentUnavailable) {
			t.Errorf("%+v: %v", req, err)
		}
	}
}

// Every claim outside the person's own private chat with this agent, or on a
// file the agent's read door does not serve, reads the same: unavailable.
func TestResolveOpenDocument_Refusals(t *testing.T) {
	l := openDocumentDB(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name                  string
		ws, chat, agent, user string
		req                   OpenDocumentRequest
	}{
		{"file of another chat", "ws", "chat", "agent", "alice", OpenDocumentRequest{AttachmentID: "elsewhere"}},
		{"someone else's private chat", "ws", "chat", "agent", "bob", OpenDocumentRequest{AttachmentID: "book"}},
		{"another agent", "ws", "chat", "agent-x", "alice", OpenDocumentRequest{AttachmentID: "book"}},
		{"another workspace", "ws-2", "chat", "agent", "alice", OpenDocumentRequest{AttachmentID: "book"}},
		{"group chat", "ws", "group", "agent", "alice", OpenDocumentRequest{AttachmentID: "grp"}},
		{"upload not finished", "ws", "chat", "agent", "alice", OpenDocumentRequest{AttachmentID: "pend"}},
		{"legacy output row", "ws", "chat", "agent", "alice", OpenDocumentRequest{AttachmentID: "legacy"}},
		{"unknown id", "ws", "chat", "agent", "alice", OpenDocumentRequest{AttachmentID: "nope"}},
		{"no id", "ws", "chat", "agent", "alice", OpenDocumentRequest{}},
		{"negative version", "ws", "chat", "agent", "alice", OpenDocumentRequest{AttachmentID: "book", Version: -1}},
	} {
		if _, err := l.ResolveOpenDocument(ctx, tc.ws, tc.chat, tc.agent, tc.user, tc.req); !errors.Is(err, ErrOpenDocumentUnavailable) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// A chat file open in its Craft application: the page maps to its
// attachment, the version must exist, and a page of another file or a
// document still preparing is refused.
func TestResolveOpenDocument_CraftDocument(t *testing.T) {
	l := openDocumentDB(t)
	withChatDocuments(t, l)
	ctx := context.Background()
	resolve := func(req OpenDocumentRequest) (OpenDocument, error) {
		return l.ResolveOpenDocument(ctx, "ws", "chat", "agent", "alice", req)
	}
	// The Sheet side panel knows only the page.
	doc, err := resolve(OpenDocumentRequest{PageID: "page-book", Version: 2})
	if err != nil {
		t.Fatal(err)
	}
	if doc.AttachmentID != "book" || doc.PageID != "page-book" || doc.Version != 2 || doc.LatestVersion != 3 || doc.Format != "xlsx" || doc.View != OpenDocumentViewing {
		t.Fatalf("page claim: %+v", doc)
	}
	// No version: the latest.
	if doc, err := resolve(OpenDocumentRequest{AttachmentID: "book"}); err != nil || doc.Version != 3 || doc.PageID != "page-book" {
		t.Fatalf("latest: %+v %v", doc, err)
	}
	if doc, err := resolve(OpenDocumentRequest{AttachmentID: "book", PageID: "page-book", Version: 1}); err != nil || doc.Version != 1 {
		t.Fatalf("the upload itself: %+v %v", doc, err)
	}
	for name, req := range map[string]OpenDocumentRequest{
		"version beyond the latest": {AttachmentID: "book", Version: 4},
		"page of another file":      {AttachmentID: "plan", PageID: "page-book"},
		"document still preparing":  {PageID: "page-plan"},
		"unknown page":              {PageID: "page-x"},
	} {
		if _, err := resolve(req); !errors.Is(err, ErrOpenDocumentUnavailable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A version between 1 and the latest that was never kept does not exist.
	if _, err := l.db.Exec(`DELETE FROM artifact_versions WHERE page_id='page-book' AND version=2`); err != nil {
		t.Fatal(err)
	}
	if _, err := resolve(OpenDocumentRequest{AttachmentID: "book", Version: 2}); !errors.Is(err, ErrOpenDocumentUnavailable) {
		t.Errorf("missing version: %v", err)
	}
}

// Resolving reads only: nothing about the document, its versions or its
// consent changes.
func TestResolveOpenDocument_WritesNothing(t *testing.T) {
	l := openDocumentDB(t)
	withChatDocuments(t, l)
	count := func() string {
		var out []string
		for _, table := range []string{"attachments", "chat_attachment_documents", "artifact_versions", "artifact_version_heads"} {
			var n int
			if err := l.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprintf("%s=%d", table, n))
		}
		return strings.Join(out, ",")
	}
	before := count()
	if _, err := l.ResolveOpenDocument(context.Background(), "ws", "chat", "agent", "alice", OpenDocumentRequest{AttachmentID: "book", Editing: true}); err != nil {
		t.Fatal(err)
	}
	if after := count(); after != before {
		t.Fatalf("resolve wrote: %s -> %s", before, after)
	}
}

func TestFileFormat(t *testing.T) {
	for name, want := range map[string]string{
		"a.xlsx": "xlsx", "B.DOCX": "docx", "plan.dxf": "dxf", "x.figcraft": "figcraft", "doc.pdf": "pdf",
		"noext": "", "weird.x y": "", "long.abcdefghijklm": "",
	} {
		if got := fileFormat(name); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
}
