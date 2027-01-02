package api

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

// lastActorEdit reads the newest stored record of this kind: whether it says
// the actor gave themselves Edit, and through what.
func lastActorEdit(t *testing.T, h *PageHandler, entryType journal.EntryType, actor string) (bool, string) {
	t.Helper()
	var gains bool
	var via string
	if err := h.db.QueryRow(`SELECT COALESCE(json_extract(payload,'$.actor_gains_edit'),0),COALESCE(json_extract(payload,'$.actor_edit_via'),'') FROM journal_entries WHERE entry_type=? AND actor_id=? ORDER BY seq DESC LIMIT 1`, entryType, actor).Scan(&gains, &via); err != nil {
		t.Fatal(err)
	}
	return gains, via
}

// An administrator who gives themselves Edit is named as such in the record,
// whichever way they take: by name, through a crew, for everyone, or a folder.
func TestAdministratorTakingEditIsMarkedInTheAudit(t *testing.T) {
	edits := func(f *foldersFixture) bool {
		rec, err := f.h.loadPage(t.Context(), f.wsID, "fleet-201")
		if err != nil {
			t.Fatal(err)
		}
		return f.h.mayEditSpec(t.Context(), f.wsID, "erin", "ADMIN", rec)
	}
	for _, tc := range []struct {
		name, subject, id, level string
		gains                    bool
		via                      string
	}{
		{"self", "user", "erin", "write", true, "user"},
		{"own crew", "crew", "engine", "write", true, "crew"},
		{"everyone", "workspace", "", "write", true, "workspace"},
		{"self, read only", "user", "erin", "read", false, ""},
		{"another person", "user", "dave", "write", false, ""},
		{"another crew", "crew", "lookout", "write", false, ""},
	} {
		t.Run("grant/"+tc.name, func(t *testing.T) {
			f := newFoldersFixture(t)
			pagesJoinCrew(t, f.h, "erin", "crew-engine")
			if edits(f) {
				t.Fatal("the role alone edits")
			}
			body := fmt.Sprintf(`{"subject_type":%q,"subject":%q,"level":%q}`, tc.subject, tc.id, tc.level)
			if rr := pagesGrantCall(t, f.h, "PUT", "/api/v1/pages/fleet-201/grants", f.wsID, "erin", "ADMIN", "fleet-201", body); rr.Code != http.StatusOK {
				t.Fatalf("grant: %d %s", rr.Code, rr.Body)
			}
			if gains, via := lastActorEdit(t, f.h, journal.EntryPageGrantAdded, "erin"); gains != tc.gains || via != tc.via {
				t.Errorf("recorded %v via %q, want %v via %q", gains, via, tc.gains, tc.via)
			}
			if edits(f) != tc.gains {
				t.Errorf("edits = %v, want %v", edits(f), tc.gains)
			}
		})
	}
	for _, tc := range []struct {
		name, subject, id string
		write             bool
		via               string
	}{
		{"self", "user", "erin", true, "user"},
		{"own crew", "crew", "engine", true, "crew"},
		{"everyone", "workspace", "", true, "workspace"},
		{"self, view only", "user", "erin", false, ""},
		{"another person", "user", "dave", true, ""},
	} {
		t.Run("folder permission/"+tc.name, func(t *testing.T) {
			f := newFoldersFixture(t)
			pagesJoinCrew(t, f.h, "erin", "crew-engine")
			f.createFolder(t, "engine-ops", "Engine ops", "crew/engine")
			body := fmt.Sprintf(`{"subject_type":%q,"subject_id":%q,"can_write":%v}`, tc.subject, tc.id, tc.write)
			if rr := f.call(t, "PUT", "/api/v1/page-folders/engine-ops/acl", "erin", "ADMIN", body); rr.Code != http.StatusOK {
				t.Fatalf("folder permission: %d %s", rr.Code, rr.Body)
			}
			if gains, via := lastActorEdit(t, f.h, entryPageFolderACLChanged, "erin"); gains != (tc.via != "") || via != tc.via {
				t.Errorf("recorded %v via %q, want via %q", gains, via, tc.via)
			}
		})
	}
	for _, way := range []string{"single", "batch"} {
		for _, shared := range []bool{true, false} {
			t.Run(fmt.Sprintf("move/%s/folder shared with the mover=%v", way, shared), func(t *testing.T) {
				f := newFoldersFixture(t)
				f.createFolder(t, "engine-ops", "Engine ops", "crew/engine")
				f.share(t, "engine-ops", "user", "erin", shared)
				path, body := "/api/v1/page-folders/engine-ops/pages", f.moveBody(t, "engine-ops", "fleet-201")
				if way == "batch" {
					path, body = path+":batch", fmt.Sprintf(`{"pages":[{"page":"fleet-201","pages_version":%d}],"acl_version":%d}`, f.pagesVersion(t, "fleet-201"), f.aclVersion(t, "engine-ops"))
				}
				if rr := f.call(t, "POST", path, "erin", "ADMIN", body); rr.Code != http.StatusOK {
					t.Fatalf("move: %d %s", rr.Code, rr.Body)
				}
				want := ""
				if shared {
					want = "folder"
				}
				if gains, via := lastActorEdit(t, f.h, entryPageFolderMembershipChanged, "erin"); gains != shared || via != want || edits(f) != shared {
					t.Errorf("recorded %v via %q, edits %v, want %v", gains, via, edits(f), shared)
				}
			})
		}
	}
}

// Without its record a page does not move, whichever way it is asked for.
func TestFolderMoveWithoutItsAuditMovesNothing(t *testing.T) {
	for _, way := range []string{"single", "batch", "remove"} {
		t.Run(way, func(t *testing.T) {
			f := newFoldersFixture(t)
			f.createFolder(t, "engine-ops", "Engine ops", "crew/engine")
			if way == "remove" {
				f.file(t, "engine-ops", "fleet-201")
			}
			folder, version := f.folderOf(t, "fleet-201"), f.pagesVersion(t, "fleet-201")
			method, path, body := "POST", "/api/v1/page-folders/engine-ops/pages", f.moveBody(t, "engine-ops", "fleet-201")
			switch way {
			case "batch":
				path, body = path+":batch", fmt.Sprintf(`{"pages":[{"page":"fleet-201","pages_version":%d}],"acl_version":%d}`, version, f.aclVersion(t, "engine-ops"))
			case "remove":
				method, path, body = "DELETE", path+"/fleet-201", fmt.Sprintf(`{"pages_version":%d}`, version)
			}
			mustExec(t, f.h.db, `CREATE TRIGGER deny_move_audit BEFORE INSERT ON journal_entries WHEN NEW.entry_type='page.folder_membership_changed' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
			if rr := f.call(t, method, path, "erin", "ADMIN", body); rr.Code != http.StatusInternalServerError {
				t.Fatalf("%d %s, want 500", rr.Code, rr.Body)
			}
			if f.folderOf(t, "fleet-201") != folder || f.pagesVersion(t, "fleet-201") != version {
				t.Error("the page moved without its record")
			}
		})
	}
}
