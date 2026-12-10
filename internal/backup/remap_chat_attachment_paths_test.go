package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

func chatAttachmentDump() *DBDump {
	const ws, crew, agent, chat = "ws-src", "crew-src", "agent-src", "chat-src"
	return &DBDump{
		WorkspaceID: ws,
		Tables: map[string][]map[string]any{
			"workspaces": {{"id": ws, "name": "Src", "slug": "src"}},
			"crews": {{"id": crew, "workspace_id": ws, "name": "Ops", "slug": "ops"},
				{"id": "crew-other", "workspace_id": ws, "name": "Other", "slug": "other"}},
			"agents": {{"id": agent, "workspace_id": ws, "crew_id": crew, "name": "Morgan", "slug": "morgan", "status": "IDLE"}},
			"chats":  {{"id": chat, "workspace_id": ws, "agent_id": agent}},
			"attachments": {
				{"id": "att-current", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "output", "state": "stored", "sha256": "aa", "filename": "a.xlsx",
					"storage_key": crew + "/morgan/attachments/" + chat + "/att-current/a.xlsx"},
				{"id": "att-legacy", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "output", "state": "stored", "sha256": "bb", "filename": "b.txt",
					"storage_key": crew + "/morgan/attachments/" + chat + "/b.txt"},
				{"id": "att-foreign-chat", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "output", "state": "stored", "sha256": "cc", "filename": "c.txt",
					"storage_key": crew + "/morgan/attachments/other-chat/att-foreign-chat/c.txt"},
				{"id": "att-wrong-id", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "output", "state": "stored", "sha256": "dd", "filename": "d.txt",
					"storage_key": crew + "/morgan/attachments/" + chat + "/att-current/d.txt"},
				{"id": "att-blob", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "blob", "state": "stored", "sha256": "ee", "filename": "e.txt",
					"storage_key": "attachments/" + ws + "/ee/ee"},
				{"id": "att-escape", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "output", "state": "stored", "sha256": "ff", "filename": "f.txt",
					"storage_key": crew + "/morgan/attachments/" + chat + "/../f.txt"},
				{"id": "att-dotdot", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "output", "state": "stored", "sha256": "11", "filename": "..",
					"storage_key": crew + "/morgan/attachments/" + chat + "/.."},
				{"id": "att-blob-shaped", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "blob", "state": "stored", "sha256": "22", "filename": "g.txt",
					"storage_key": crew + "/morgan/attachments/" + chat + "/att-blob-shaped/g.txt"},
				{"id": "att-other-crew", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "output", "state": "stored", "sha256": "33", "filename": "h.txt",
					"storage_key": "crew-other/morgan/attachments/" + chat + "/att-other-crew/h.txt"},
				// Moved to the blob store while the agent was in another crew.
				{"id": "att-moved", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "blob", "state": "stored", "sha256": "44", "filename": "i.txt",
					"storage_key": "attachments/" + ws + "/44/44", "legacy_output_key": "crew-other/morgan/attachments/" + chat + "/att-moved/i.txt"},
				// Its old copy is in a crew this bundle does not carry.
				{"id": "att-moved-gone", "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "storage": "blob", "state": "stored", "sha256": "55", "filename": "j.txt",
					"storage_key": "attachments/" + ws + "/55/55", "legacy_output_key": "crew-absent/morgan/attachments/" + chat + "/att-moved-gone/j.txt"},
			},
		},
	}
}

// A forked restore moves both supported shapes of an output-stored chat
// attachment to the restored crew, chat and attachment ids, and leaves any
// key that does not name the row's own chat and attachment as it was.
func TestRemapIDs_RewritesOutputChatAttachmentKeys(t *testing.T) {
	db := testutil.MigratedSQLDB(t)
	dump := chatAttachmentDump()
	before := map[string]string{}
	for _, r := range dump.Tables["attachments"] {
		before[rowString(r, "id")] = rowString(r, "storage_key")
	}
	if err := RemapIDs(context.Background(), db, dump); err != nil {
		t.Fatalf("RemapIDs: %v", err)
	}
	crew := rowString(dump.Tables["crews"][0], "id")
	chat := rowString(dump.Tables["chats"][0], "id")
	if crew == "crew-src" || chat == "chat-src" {
		t.Fatalf("ids were not remapped: crew %s chat %s", crew, chat)
	}
	got := map[string]string{}
	for i, r := range dump.Tables["attachments"] {
		if rowString(r, "chat_id") != chat {
			t.Fatalf("row %d chat_id %q, want the restored chat %q", i, rowString(r, "chat_id"), chat)
		}
		got[[]string{"current", "legacy", "foreign", "wrong", "blob", "escape", "dotdot", "blobshaped", "othercrew", "moved", "movedgone"}[i]] = rowString(r, "storage_key")
	}
	current := rowString(dump.Tables["attachments"][0], "id")
	if want := crew + "/morgan/attachments/" + chat + "/" + current + "/a.xlsx"; got["current"] != want {
		t.Errorf("current shape: %q, want %q", got["current"], want)
	}
	if want := crew + "/morgan/attachments/" + chat + "/b.txt"; got["legacy"] != want {
		t.Errorf("legacy shape: %q, want %q", got["legacy"], want)
	}
	for name, src := range map[string]string{"foreign": "att-foreign-chat", "wrong": "att-wrong-id", "blob": "att-blob", "escape": "att-escape",
		"dotdot": "att-dotdot", "blobshaped": "att-blob-shaped", "othercrew": "att-other-crew"} {
		if got[name] != before[src] {
			t.Errorf("%s key changed to %q; a key that does not name its own row stays as it was", name, got[name])
		}
	}
	other := rowString(dump.Tables["crews"][1], "id")
	moved := dump.Tables["attachments"][9]
	movedID := rowString(moved, "id")
	if want := other + "/morgan/attachments/" + chat + "/" + movedID + "/i.txt"; rowString(moved, "legacy_output_key") != want {
		t.Errorf("moved row legacy key %q, want %q", rowString(moved, "legacy_output_key"), want)
	}
	if p := dump.chatAttachmentPaths[other]; p == nil || p.Chats["chat-src"] != chat || p.Attachments["att-moved"] != movedID {
		t.Errorf("renames for the moved row's old crew: %+v", p)
	}
	if v := dump.Tables["attachments"][10]["legacy_output_key"]; v != nil {
		t.Errorf("a copy outside the bundle must not be named: %v", v)
	}
	paths := dump.chatAttachmentPaths[crew]
	if paths == nil || paths.Chats["chat-src"] != chat || paths.Attachments["att-current"] != current || len(paths.Attachments) != 1 {
		t.Fatalf("renames for the restored crew: %+v", paths)
	}
}

func TestRenameOutputAttachments(t *testing.T) {
	paths := &ChatAttachmentPaths{
		Chats:       map[string]string{"chat-old": "chat-new"},
		Attachments: map[string]string{"att-old": "att-new"},
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	entries := []struct {
		name string
		dir  bool
		link string
	}{
		{name: "morgan/", dir: true},
		{name: "morgan/attachments/", dir: true},
		{name: "morgan/attachments/chat-old/", dir: true},
		{name: "morgan/attachments/chat-old/att-old/", dir: true},
		{name: "morgan/attachments/chat-old/att-old/a.xlsx"},
		{name: "./morgan/attachments/chat-old/b.txt"},
		{name: "morgan/attachments/chat-old/att-old"},
		{name: "morgan/attachments/chat-other/att-old/c.txt"},
		{name: "morgan/notes/chat-old/att-old/d.txt"},
		{name: "morgan/attachments/chat-old/att-old/e.txt", link: "morgan/attachments/chat-old/att-old/a.xlsx"},
		{name: "morgan/attachments/chat-old/../x.txt"},
		{name: "morgan//attachments/chat-old/y.txt"},
	}
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Typeflag: tar.TypeReg}
		switch {
		case e.dir:
			h.Typeflag, h.Mode = tar.TypeDir, 0o755
		case e.link != "":
			h.Typeflag, h.Linkname = tar.TypeLink, e.link
		default:
			h.Size = int64(len(e.name))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(e.name))
		}
	}
	_ = tw.Close()

	out := renameOutputAttachments(io.NopCloser(bytes.NewReader(buf.Bytes())), paths, context.Background())
	defer out.Close()
	tr := tar.NewReader(out)
	var names, links []string
	bodies := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		if h.Typeflag == tar.TypeLink {
			links = append(links, h.Linkname)
		}
		b, _ := io.ReadAll(tr)
		bodies[h.Name] = string(b)
	}
	want := []string{
		"morgan/",
		"morgan/attachments/",
		"morgan/attachments/chat-new/",
		"morgan/attachments/chat-new/att-new/",
		"morgan/attachments/chat-new/att-new/a.xlsx",
		"./morgan/attachments/chat-new/b.txt",
		// A file directly in the chat directory is the older shape: its
		// name is the user's file name, never an attachment id.
		"morgan/attachments/chat-new/att-old",
		"morgan/attachments/chat-other/att-old/c.txt",
		"morgan/notes/chat-old/att-old/d.txt",
		"morgan/attachments/chat-new/att-new/e.txt",
		// Unclean names are never rewritten.
		"morgan/attachments/chat-old/../x.txt",
		"morgan//attachments/chat-old/y.txt",
	}
	if len(names) != len(want) {
		t.Fatalf("entries %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Errorf("entry %d: %q, want %q", i, names[i], want[i])
		}
	}
	if len(links) != 1 || links[0] != "morgan/attachments/chat-new/att-new/a.xlsx" {
		t.Errorf("hard link target: %v", links)
	}
	if bodies["morgan/attachments/chat-new/att-new/a.xlsx"] != "morgan/attachments/chat-old/att-old/a.xlsx" {
		t.Errorf("content did not travel with the renamed entry")
	}
	if got := renameOutputAttachments(io.NopCloser(bytes.NewReader(nil)), nil); got == nil {
		t.Fatal("nil renames must pass the section through")
	}
}

// A provenance row written before attachment_paths existed still decodes,
// with no renames for its crews.
func TestLookupRestoreOrigin_WithoutAttachmentPaths(t *testing.T) {
	db := testutil.MigratedSQLDB(t)
	if _, err := db.Exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws-old','Old','old')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO backup_restore_origins(workspace_id,bundle_sha256,bundle_path,crew_slug_map,restored_at,restored_by)
		VALUES('ws-old','abc','/b','{"alpha":{"id":"c1","slug":"alpha"}}','2026-12-01T00:00:00.000000000Z','u')`); err != nil {
		t.Fatal(err)
	}
	o, err := LookupRestoreOrigin(context.Background(), db, "ws-old")
	if err != nil || o == nil {
		t.Fatalf("lookup: %v %v", o, err)
	}
	if c := o.CrewsByBundleSlug["alpha"]; c.ID != "c1" || !c.AttachmentPaths.empty() {
		t.Fatalf("old provenance row decoded as %+v", c)
	}
}
