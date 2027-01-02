package backup

import (
	"context"
	"testing"

	"github.com/crewship-ai/crewship/internal/files/authz"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// A forked restore gives the crew a new id. The crew file grants, trash and
// activity rows must name the restored crew's tree, or the files
// authorization classifies every key as outside the crew: a grant stops
// applying and a trashed item can no longer be restored.
func TestRemapIDs_RewritesCrewFileKeys(t *testing.T) {
	db := testutil.MigratedSQLDB(t)
	dump := chatAttachmentDump()
	const ws, crew, chat = "ws-src", "crew-src", "chat-src"
	dump.Tables["crew_file_grants"] = []map[string]any{
		{"id": "g-shared", "workspace_id": ws, "crew_id": crew, "user_id": "u1", "storage_key": "crews/" + crew + "/shared/report", "level": "editor"},
		{"id": "g-home", "workspace_id": ws, "crew_id": crew, "user_id": "u1", "storage_key": crew + "/morgan/notes", "level": "viewer"},
		{"id": "g-root", "workspace_id": ws, "crew_id": crew, "user_id": "u1", "storage_key": crew, "level": "viewer"},
		{"id": "g-attachment", "workspace_id": ws, "crew_id": crew, "user_id": "u1", "storage_key": crew + "/morgan/attachments/" + chat + "/att-current", "level": "viewer"},
		// Names another crew: it was never usable and must stay as it was.
		{"id": "g-foreign", "workspace_id": ws, "crew_id": crew, "user_id": "u1", "storage_key": "crew-other/morgan/notes", "level": "viewer"},
	}
	dump.Tables["crew_file_trash"] = []map[string]any{
		{"id": "t1", "workspace_id": ws, "crew_id": crew, "original_path": crew + "/morgan/old.txt", "trash_path": crew + "/.trash/t1/old.txt", "name": "old.txt", "is_dir": 0},
		{"id": "t2", "workspace_id": ws, "crew_id": crew, "original_path": "crews/" + crew + "/shared/draft", "trash_path": "crews/" + crew + "/shared/.trash/t2/draft", "name": "draft", "is_dir": 1},
	}
	dump.Tables["crew_file_events"] = []map[string]any{
		{"id": "e1", "workspace_id": ws, "crew_id": crew, "action": "move", "path": crew + "/morgan/a.txt", "to_path": "crews/" + crew + "/shared/a.txt", "source": "web"},
		{"id": "e2", "workspace_id": ws, "crew_id": crew, "action": "mkdir", "path": crew + "/morgan/dir", "to_path": nil, "source": "web"},
	}

	if err := RemapIDs(context.Background(), db, dump); err != nil {
		t.Fatalf("RemapIDs: %v", err)
	}
	nc := rowString(dump.Tables["crews"][0], "id")
	newChat := rowString(dump.Tables["chats"][0], "id")
	newAttachment := rowString(dump.Tables["attachments"][0], "id")
	if nc == crew || newChat == chat {
		t.Fatalf("ids were not remapped: crew %s chat %s", nc, newChat)
	}

	grants := dump.Tables["crew_file_grants"]
	want := []string{
		"crews/" + nc + "/shared/report",
		nc + "/morgan/notes",
		nc,
		nc + "/morgan/attachments/" + newChat + "/" + newAttachment,
	}
	for i, w := range want {
		g := grants[i]
		if rowString(g, "crew_id") != nc {
			t.Fatalf("grant %d crew_id %q, want %q", i, rowString(g, "crew_id"), nc)
		}
		key := rowString(g, "storage_key")
		if key != w {
			t.Errorf("grant %d storage_key %q, want %q", i, key, w)
		}
		if authz.Classify(nc, key).Kind == authz.Outside {
			t.Errorf("grant %d key %q is outside the restored crew %s", i, key, nc)
		}
	}
	if got := rowString(grants[4], "storage_key"); got != "crew-other/morgan/notes" {
		t.Errorf("a key naming another crew changed to %q", got)
	}

	trash := dump.Tables["crew_file_trash"]
	// The trash id segment stays: the bytes sit under the bundle's trash id
	// and the server reads trash_path as stored.
	if got, w := rowString(trash[0], "original_path"), nc+"/morgan/old.txt"; got != w {
		t.Errorf("trash original_path %q, want %q", got, w)
	}
	if got, w := rowString(trash[0], "trash_path"), nc+"/.trash/t1/old.txt"; got != w {
		t.Errorf("trash trash_path %q, want %q", got, w)
	}
	if got, w := rowString(trash[1], "original_path"), "crews/"+nc+"/shared/draft"; got != w {
		t.Errorf("shared trash original_path %q, want %q", got, w)
	}
	if got, w := rowString(trash[1], "trash_path"), "crews/"+nc+"/shared/.trash/t2/draft"; got != w {
		t.Errorf("shared trash trash_path %q, want %q", got, w)
	}
	for i, it := range trash {
		if authz.Classify(nc, rowString(it, "original_path")).Kind == authz.Outside {
			t.Errorf("trash %d original_path %q is outside the restored crew", i, rowString(it, "original_path"))
		}
	}

	events := dump.Tables["crew_file_events"]
	if got, w := rowString(events[0], "path"), nc+"/morgan/a.txt"; got != w {
		t.Errorf("event path %q, want %q", got, w)
	}
	if got, w := rowString(events[0], "to_path"), "crews/"+nc+"/shared/a.txt"; got != w {
		t.Errorf("event to_path %q, want %q", got, w)
	}
	if got, w := rowString(events[1], "path"), nc+"/morgan/dir"; got != w {
		t.Errorf("event path %q, want %q", got, w)
	}
	if events[1]["to_path"] != nil {
		t.Errorf("a missing to_path became %v", events[1]["to_path"])
	}
}
