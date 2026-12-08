package api

import (
	"context"
	"database/sql"
	"errors"
	"github.com/crewship-ai/crewship/internal/artifacts"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// A crew's shared document, through the native Craft authority: crew members
// read it, members who are not workspace VIEWERs edit it, nobody else gains
// anything, and the access follows live membership, the row's state, the
// Page's audience and the workspace.
func TestCrewSharedDocumentContentAccess(t *testing.T) {
	f, m, _ := nativeAgentAdmissionFixture(t)
	db := f.rig.db
	ws := f.rig.wsID
	const page = "native-agent-page"
	mustExec(t, db, `UPDATE pages SET private_audience=0 WHERE id=?`, page)
	for _, u := range []struct{ id, role string }{
		{"cs-member", "MEMBER"}, {"cs-viewer", "VIEWER"}, {"cs-outsider", "MEMBER"}, {"cs-guest", "MEMBER"},
	} {
		mustExec(t, db, `INSERT INTO users (id, email) VALUES (?, ?)`, u.id, u.id+"@x")
		mustExec(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES (?, ?, ?, ?)`, "m-"+u.id, ws, u.id, u.role)
	}
	mustExec(t, db, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id='cs-guest'`)
	for _, u := range []string{"cs-member", "cs-viewer", "cs-guest"} {
		f.rig.seedCrewMember(t, f.a.CrewID, u)
	}
	digest := "d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1"
	mustExec(t, db, `INSERT INTO crew_shared_documents (page_id, workspace_id, crew_id, source_sha256, application, state, created_by) VALUES (?, ?, ?, ?, 'wordcraft', 'preparing', ?)`, page, ws, f.a.CrewID, digest, f.a.HumanUserID)

	creds := map[string]auth.OriginalCredential{}
	for _, u := range []string{"cs-member", "cs-viewer", "cs-outsider", "cs-guest"} {
		_, creds[u] = nativeAgentStatusFreshHuman(t, f, u, ws)
	}
	may := func(user string, write bool) bool {
		t.Helper()
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		proof, err := m.human.pageAuthority(t.Context(), tx, creds[user], mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: page}, write)
		if err != nil {
			if !errors.Is(err, errCraftNativeAccess) && !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("%s write=%v: unexpected error %v", user, write, err)
			}
			return false
		}
		if !proof.privateRead {
			t.Fatalf("%s write=%v admitted without history", user, write)
		}
		return true
	}
	type want struct{ read, write bool }
	check := func(stage string, cases map[string]want) {
		t.Helper()
		for user, w := range cases {
			if got := may(user, false); got != w.read {
				t.Errorf("%s: %s read=%v, want %v", stage, user, got, w.read)
			}
			if got := may(user, true); got != w.write {
				t.Errorf("%s: %s write=%v, want %v", stage, user, got, w.write)
			}
		}
	}
	none := map[string]want{"cs-member": {}, "cs-viewer": {}, "cs-outsider": {}, "cs-guest": {}}

	// Being made: grants nothing yet.
	check("preparing", none)

	mustExec(t, db, `UPDATE crew_shared_documents SET state='ready' WHERE page_id=?`, page)
	check("ready", map[string]want{
		"cs-member":   {read: true, write: true},
		"cs-viewer":   {read: true, write: false},
		"cs-outsider": {},
		"cs-guest":    {},
	})

	// The page index lists it for the crew, to read; a guest in the crew, the
	// outsider and anyone once it turns private do not see it there.
	listed := func(user string) []string {
		t.Helper()
		role := map[string]string{"cs-member": "MEMBER", "cs-viewer": "VIEWER", "cs-outsider": "MEMBER", "cs-guest": "MEMBER"}[user]
		ctx := context.WithValue(t.Context(), ctxRole, role)
		viewer, err := m.human.pages.loadViewer(ctx, ws, user)
		if err != nil {
			t.Fatal(err)
		}
		index, err := m.human.pages.loadPageIndex(ctx, ws, viewer, pageOnly(page))
		if err != nil {
			t.Fatal(err)
		}
		if len(index.rows) == 0 {
			return nil
		}
		if index.rows[0].canMove || index.rows[0].canRemoveFromFolder {
			t.Fatalf("%s may manage the crew document from the listing", user)
		}
		return index.rows[0].reach
	}
	for user, want := range map[string]bool{"cs-member": true, "cs-viewer": true, "cs-outsider": false, "cs-guest": false} {
		reach := listed(user)
		if got := len(reach) == 1 && reach[0] == pageReachCrewShared; got != want {
			t.Errorf("listing for %s: reach %v", user, reach)
		}
	}
	// Editing keeps an unsaved draft in the browser, sealed with a per-page
	// key: the crew gets one, the outsider and the guest do not.
	draft := func(user string) error {
		t.Helper()
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		ctx := context.WithValue(t.Context(), ctxUser, &AuthUser{ID: user})
		return m.human.pages.localDraftRead(ctx, artifacts.VersionKey{WorkspaceID: ws, PageID: page}, tx)
	}
	for user, want := range map[string]bool{"cs-member": true, "cs-viewer": true, "cs-outsider": false, "cs-guest": false} {
		if err := draft(user); (err == nil) != want || err != nil && !errors.Is(err, errLocalDraftReadDenied) {
			t.Errorf("draft key for %s: %v", user, err)
		}
	}

	// A guest gets nothing through the crew, whatever the caller checks first.
	if read, _, err := crewSharedContentAccess(t.Context(), db, ws, page, "cs-guest", "MEMBER"); err != nil || read {
		t.Fatalf("guest reaches the crew document: %v %v", read, err)
	}

	// A private Page is never crew content.
	mustExec(t, db, `UPDATE pages SET private_audience=1 WHERE id=?`, page)
	check("private page", none)
	mustExec(t, db, `UPDATE pages SET private_audience=0 WHERE id=?`, page)

	// Leaving the crew ends access at the next operation.
	mustExec(t, db, `DELETE FROM crew_members WHERE crew_id=? AND user_id='cs-member'`, f.a.CrewID)
	if may("cs-member", false) || may("cs-member", true) {
		t.Fatal("a removed crew member kept the shared document")
	}
	f.rig.seedCrewMember(t, f.a.CrewID, "cs-member")

	// The uploader leaving the workspace does not take the crew's access.
	mustExec(t, db, `DELETE FROM workspace_members WHERE workspace_id=? AND user_id=?`, ws, f.a.HumanUserID)
	check("uploader left", map[string]want{"cs-member": {read: true, write: true}, "cs-viewer": {read: true}})

	// A guest in any other workspace is a guest here too, as for the
	// content itself (liveContentHumanRole) and the draft key.
	mustExec(t, db, `INSERT INTO users (id, email) VALUES ('cs-guest-elsewhere', 'cs-guest-elsewhere@x')`)
	mustExec(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-cs-ge', ?, 'cs-guest-elsewhere', 'VIEWER')`, ws)
	f.rig.seedCrewMember(t, f.a.CrewID, "cs-guest-elsewhere")
	if read, _, err := crewSharedContentAccess(t.Context(), db, ws, page, "cs-guest-elsewhere", "VIEWER"); err != nil || !read {
		t.Fatalf("precondition: a trusted crew viewer reads the document: %v %v", read, err)
	}
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws-elsewhere', 'Elsewhere', 'elsewhere')`)
	mustExec(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role, access_mode) VALUES ('m-elsewhere', 'ws-elsewhere', 'cs-guest-elsewhere', 'MEMBER', 'restricted')`)
	if read, _, err := crewSharedContentAccess(t.Context(), db, ws, page, "cs-guest-elsewhere", "VIEWER"); err != nil || read {
		t.Fatalf("a guest elsewhere reaches the crew document: %v %v", read, err)
	}

	// A deleted crew keeps its member rows; its documents grant nothing.
	mustExec(t, db, `UPDATE crews SET deleted_at='2026-12-08T00:00:00Z' WHERE id=?`, f.a.CrewID)
	check("crew deleted", none)
	mustExec(t, db, `UPDATE crews SET deleted_at=NULL WHERE id=?`, f.a.CrewID)

	// A row naming another workspace's crew grants nothing here.
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('cs-other-ws','Other','cs-other')`)
	mustExec(t, db, `INSERT INTO crews (id, workspace_id, name, slug, network_mode, allowed_domains) VALUES ('cs-other-crew','cs-other-ws','Other','other','free','[]')`)
	mustExec(t, db, `UPDATE crew_shared_documents SET crew_id='cs-other-crew' WHERE page_id=?`, page)
	mustExec(t, db, `INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-other','cs-other-crew','cs-outsider')`)
	check("foreign crew", none)
}

// An agent never writes a crew's shared document directly, not even on the
// owner's explicit apply: the mandate check turns the run into proposals.
func TestCrewSharedDocumentRefusesDirectAgentWrite(t *testing.T) {
	f, m, _, _, _ := nativeAgentToolFixture(t)
	e := m.runs[f.a.RunID]
	if e == nil {
		t.Fatal("fixture admitted no run")
	}
	tx, err := f.rig.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.checkDirectMandate(t.Context(), tx, e); err != nil {
		t.Fatal("calibration: the owner's personal apply should hold", err)
	}
	_ = tx.Rollback()
	mustExec(t, f.rig.db, `INSERT INTO crew_shared_documents (page_id, workspace_id, crew_id, source_sha256, application, state) VALUES ('native-agent-page', ?, ?, ?, 'wordcraft', 'ready')`, f.rig.wsID, f.a.CrewID, "e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2")
	for _, explicit := range []bool{false, true} {
		e.grant.ModeExplicit = explicit
		tx, err := f.rig.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		err = m.checkDirectMandate(t.Context(), tx, e)
		_ = tx.Rollback()
		if !errors.Is(err, errCraftNativeAgentProposalRequired) {
			t.Fatalf("explicit=%v: direct agent write on a crew document: %v", explicit, err)
		}
	}
}
