package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/appengine"
	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A named second editor of a published workbook takes part in live editing
// like the owner: it opens its own editor session, edits through it, is
// subscribed to the Page channel and receives workbook.committed, and reads
// the commits feed. The feed starts at the revision the owner published, so
// the private history before publication stays with the owner. Revoking the
// editor ends all of it at the next request.
func TestGridCraftSecondEditorLiveSessionsPushAndFeedFloor(t *testing.T) {
	f := gridcraftInstanceFixture(t)
	hub := ws.NewHub(newTestLogger(), nil, ws.NopValidatorForTests, ws.NopSessionsForTests)
	hub.SetChannelAuthorizer(ws.NewDBChannelAuthorizer(f.db))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go hub.Run(ctx)
	r, err := NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithHub(hub))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	f.r = r
	f.r.RegisterGridCraft(appengine.Options{Enabled: true, Editor: true}, gridcraftCellsEngine{})
	setGridCraftEditorFlag(t, f, "ws-old", true)
	seedInstanceUser(t, f.db, "ann", "ann@ex.com", "ws-old", "MEMBER")
	seedInstanceUser(t, f.db, "bob", "bob@ex.com", "ws-old", "MEMBER")
	ann := mintTokenFor(t, f.db, "ann", "workbookann000000000000000")
	bob := mintTokenFor(t, f.db, "bob", "workbookbob000000000000000")
	q := "?workspace_id=ws-old"
	base := liveWorkbook(t, f, ann, "ann", "live-shared")

	// Private history: the owner edits before publication.
	owner := openEditorSession(t, f, ann, base)
	wantCode(t, f.do(ann, "POST", base+"/edits"+q, cellEdit(owner.SessionID, 1, 1, "B2", "private-draft")), 200, "owner private edit")
	wantCode(t, f.do(bob, "POST", base+"/sessions"+q, ""), 404, "no session before sharing")

	wantCode(t, publishWorkbook(f.do, ann, base+"/editors"+q, `{"editor":"bob@ex.com","publish":true}`), 200, "share with bob")

	// The editor may subscribe to the Page channel the push uses.
	auth := ws.NewDBChannelAuthorizer(f.db)
	if ok, err := auth.CanSubscribe(t.Context(), "bob", "page:live-shared"); err != nil || !ok {
		t.Fatalf("editor cannot subscribe to the workbook channel: %v %v", ok, err)
	}
	observer := hub.AddObserver("page:live-shared", "bob", 16)
	t.Cleanup(func() { hub.RemoveObserver("page:live-shared", observer) })

	editor := openEditorSession(t, f, bob, base)
	if editor.Rev != 2 {
		t.Fatalf("editor session rev %d", editor.Rev)
	}
	wantCode(t, f.do(bob, "POST", base+"/edits"+q, cellEdit(editor.SessionID, 1, 2, "C3", "bob-value")), 200, "editor edit")
	deadline := time.After(5 * time.Second)
	for pushed := false; !pushed; {
		select {
		case raw := <-observer.Frames():
			var frame struct {
				Type    string         `json:"type"`
				Payload map[string]any `json:"payload"`
			}
			if json.Unmarshal(raw, &frame) == nil && frame.Type == "workbook.committed" && frame.Payload["rev"] == float64(3) {
				pushed = true
			}
		case <-deadline:
			t.Fatal("editor's revision was not pushed on the Page channel")
		}
	}
	// The owner's session does not serve the editor.
	wantError(t, f.do(bob, "POST", base+"/edits"+q, cellEdit(owner.SessionID, 9, 3, "D4", "x")), 404, "Workbook not found", "editor using the owner's session")

	// Feed: the editor starts at the published revision; the owner sees all.
	gone := f.do(bob, "GET", base+"/commits"+q+"&since=0", "")
	wantCode(t, gone, 410, "editor below the publication floor")
	if !strings.Contains(gone.Body.String(), `"min_since":2`) || strings.Contains(gone.Body.String(), "private-draft") {
		t.Fatalf("editor floor %s", gone.Body.String())
	}
	feed := f.do(bob, "GET", base+"/commits"+q+"&since=2", "")
	wantCode(t, feed, 200, "editor feed after publication")
	if !strings.Contains(feed.Body.String(), "bob-value") || strings.Contains(feed.Body.String(), "private-draft") {
		t.Fatalf("editor feed %s", feed.Body.String())
	}
	full := f.do(ann, "GET", base+"/commits"+q+"&since=0", "")
	wantCode(t, full, 200, "owner full feed")
	if !strings.Contains(full.Body.String(), "private-draft") || !strings.Contains(full.Body.String(), "bob-value") {
		t.Fatalf("owner feed %s", full.Body.String())
	}

	// Clear notifications sent before the revocation linearization point.
	for draining := true; draining; {
		select {
		case <-observer.Frames():
		default:
			draining = false
		}
	}
	revokedAt := time.Now()
	// Revocation ends the editor's session, edits and feed.
	wantCode(t, f.do(ann, "DELETE", "/api/v1/pages/live-shared/grants"+q+"&subject_type=user&subject=bob@ex.com", ""), 200, "revoke editor")
	var revokedSessionIDs []string
	select {
	case raw := <-observer.Frames():
		var frame ws.ServerMessage
		if json.Unmarshal(raw, &frame) != nil || frame.Type != "session_closed" {
			t.Fatalf("missing terminal workbook control: %s", raw)
		}
		payload, _ := json.Marshal(frame.Payload)
		var target struct {
			Sessions []string `json:"session_ids"`
		}
		if json.Unmarshal(payload, &target) != nil {
			t.Fatal("invalid session targets")
		}
		revokedSessionIDs = target.Sessions
		if len(revokedSessionIDs) != 1 || revokedSessionIDs[0] != editor.SessionID {
			t.Fatalf("wrong revoked sessions: %+v", revokedSessionIDs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("revocation did not close the open workbook within 5s")
	}
	if elapsed := time.Since(revokedAt); elapsed > 5*time.Second {
		t.Fatalf("revocation latency: %v", elapsed)
	}
	var closed bool
	if err := f.db.QueryRow(`SELECT closed_at IS NOT NULL FROM gridcraft_sessions WHERE session_id=?`, editor.SessionID).Scan(&closed); err != nil || !closed {
		t.Fatalf("revoked editor session remains usable: %v %v", closed, err)
	}
	wantCode(t, f.do(bob, "POST", base+"/edits"+q, cellEdit(editor.SessionID, 2, 3, "E5", "late")), 404, "revoked edit")
	wantCode(t, f.do(bob, "POST", base+"/sessions"+q, `{"session_id":"`+editor.SessionID+`"}`), 404, "revoked heartbeat")
	wantCode(t, f.do(bob, "GET", base+"/commits"+q+"&since=2", ""), 404, "revoked feed")
	wantCode(t, f.do(ann, "POST", base+"/editors"+q, `{"editor":"bob@ex.com"}`), 200, "grant restored")
	wantError(t, f.do(bob, "POST", base+"/sessions"+q, `{"session_id":"`+editor.SessionID+`"}`), 409, "editor_session_expired", "old editor ticket cannot revive")
	fresh := openEditorSession(t, f, bob, base)
	for _, old := range revokedSessionIDs {
		if old == fresh.SessionID {
			t.Fatal("late old control targets fresh editor")
		}
	}

	// Session closure is an added write in the grant transaction. Its effects
	// must still be covered by the existing final grant/audit postconditions.
	mustExec(t, f.db, `CREATE TABLE revocation_saved_grant AS SELECT * FROM page_grants WHERE page_id='live-shared' AND subject_id='bob'`)
	mustExec(t, f.db, `CREATE TRIGGER revocation_session_fault AFTER UPDATE OF closed_at ON gridcraft_sessions WHEN NEW.session_id='`+fresh.SessionID+`' BEGIN INSERT INTO page_grants SELECT * FROM revocation_saved_grant; END`)
	wantCode(t, f.do(ann, "DELETE", "/api/v1/pages/live-shared/grants"+q+"&subject_type=user&subject=bob@ex.com", ""), 500, "session trigger cannot invalidate audited grant removal")
	if err := f.db.QueryRow(`SELECT closed_at IS NOT NULL FROM gridcraft_sessions WHERE session_id=?`, fresh.SessionID).Scan(&closed); err != nil || closed {
		t.Fatalf("failed revoke did not roll back session: %v %v", closed, err)
	}
}

// Ownership changes outside the grant handler can remove write while retaining
// workspace OWNER audit/read. A read-only channel check cannot detect this.
func TestGridCraftWriterToAuditorOwnerChangeClosesOnlyAffectedEditor(t *testing.T) {
	f := gridcraftInstanceFixture(t)
	hub := ws.NewHub(newTestLogger(), nil, ws.NopValidatorForTests, ws.NopSessionsForTests)
	hub.SetChannelAuthorizer(ws.NewDBChannelAuthorizer(f.db))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	router, err := NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithHub(hub))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	f.r = router
	f.r.RegisterGridCraft(appengine.Options{Enabled: true, Editor: true}, gridcraftCellsEngine{})
	setGridCraftEditorFlag(t, f, "ws-old", true)
	seedInstanceUser(t, f.db, "ann-audit", "ann-audit@ex.com", "ws-old", "OWNER")
	seedInstanceUser(t, f.db, "bob-successor", "bob-successor@ex.com", "ws-old", "MEMBER")
	ann := mintTokenFor(t, f.db, "ann-audit", "owner-auditor-transition")
	first := liveWorkbook(t, f, ann, "ann-audit", "owner-changing")
	second := liveWorkbook(t, f, ann, "ann-audit", "owner-unchanged")
	affected := openEditorSession(t, f, ann, first)
	unaffected := openEditorSession(t, f, ann, second)
	observer := hub.AddObserver("page:owner-changing", "ann-audit", 16)
	t.Cleanup(func() { hub.RemoveObserver("page:owner-changing", observer) })
	// Start delivery only after the observer is attached. The import queued
	// both revision-one notifications before the ownership change; consume
	// them explicitly so the first closure check cannot race those frames.
	go hub.Run(ctx)
	importDeadline := time.After(5 * time.Second)
	for _, kind := range []string{"workbook.committed", "mooring.committed"} {
		select {
		case raw := <-observer.Frames():
			var frame struct {
				Type    string `json:"type"`
				Channel string `json:"channel"`
				Payload struct {
					Rev int64 `json:"rev"`
				} `json:"payload"`
			}
			if json.Unmarshal(raw, &frame) != nil || frame.Type != kind ||
				frame.Channel != "page:owner-changing" || frame.Payload.Rev != 1 {
				t.Fatalf("want queued %s revision one, got %s", kind, raw)
			}
		case <-importDeadline:
			t.Fatalf("missing queued %s revision one", kind)
		}
	}
	// Simulate the durable ownership boundary without invoking the grant handler.
	start := time.Now()
	mustExec(t, f.db, `UPDATE pages SET owner_user_id='bob-successor' WHERE id='owner-changing'`)
	if allowed, err := ws.NewDBChannelAuthorizer(f.db).CanSubscribe(t.Context(), "ann-audit", "page:owner-changing"); err != nil || !allowed {
		t.Fatalf("read must remain allowed: %v %v", allowed, err)
	}
	select {
	case raw := <-observer.Frames():
		var frame struct {
			Type    string `json:"type"`
			Payload struct {
				ArtifactID string   `json:"artifact_id"`
				SessionIDs []string `json:"session_ids"`
			} `json:"payload"`
		}
		if json.Unmarshal(raw, &frame) != nil || frame.Type != "session_closed" ||
			frame.Payload.ArtifactID != "owner-changing" || len(frame.Payload.SessionIDs) != 1 ||
			frame.Payload.SessionIDs[0] != affected.SessionID {
			t.Fatalf("writer closure control: %s", raw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("writer retained editor because auditor read remained allowed")
	}
	t.Logf("writer-to-auditor closure latency: %v", time.Since(start))
	var closed bool
	if err := f.db.QueryRow(`SELECT closed_at IS NOT NULL FROM gridcraft_sessions WHERE session_id=?`, affected.SessionID).Scan(&closed); err != nil || !closed {
		t.Fatalf("old writer ticket not closed: %v %v", closed, err)
	}
	q := "?workspace_id=ws-old"
	wantCode(t, f.do(ann, "GET", first+q, ""), 200, "auditor retains read")
	wantCode(t, f.do(ann, "POST", first+"/sessions"+q, `{"session_id":"`+affected.SessionID+`"}`), 404, "auditor cannot reuse editor ticket")
	wantCode(t, f.do(ann, "POST", second+"/sessions"+q, `{"session_id":"`+unaffected.SessionID+`"}`), 200, "unrelated editor stays live")
}

// A workbook ticket is opened on a grant, so it ends with that grant (#5069).
// Nothing reads or subscribes between the steps, so only the transaction that
// retires the grant can close the ticket; reissuing must not bring it back.
func TestGridCraftTicketDoesNotReturnWithAReissuedGrant(t *testing.T) {
	for _, test := range []struct {
		name  string
		cycle []string
	}{
		{name: "owner suspended and reactivated", cycle: []string{
			`UPDATE users SET suspended_at='2026-11-06T10:00:00Z' WHERE id='ann'`,
			`UPDATE users SET suspended_at=NULL WHERE id='ann'`,
		}},
		{name: "custody away and back", cycle: []string{
			`UPDATE pages SET owner_user_id='bob' WHERE id='live-shared'`,
			`UPDATE pages SET owner_user_id='ann' WHERE id='live-shared'`,
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := gridcraftInstanceFixture(t)
			f.r.RegisterGridCraft(appengine.Options{Enabled: true, Editor: true}, gridcraftCellsEngine{})
			setGridCraftEditorFlag(t, f, "ws-old", true)
			seedInstanceUser(t, f.db, "ann", "ann@ex.com", "ws-old", "MEMBER")
			seedInstanceUser(t, f.db, "bob", "bob@ex.com", "ws-old", "MEMBER")
			ann := mintTokenFor(t, f.db, "ann", "workbookann000000000000000")
			bob := mintTokenFor(t, f.db, "bob", "workbookbob000000000000000")
			q := "?workspace_id=ws-old"
			base := liveWorkbook(t, f, ann, "ann", "live-shared")
			wantCode(t, publishWorkbook(f.do, ann, base+"/editors"+q, `{"editor":"bob@ex.com","publish":true}`), 200, "share")
			editor := openEditorSession(t, f, bob, base)
			mine := openEditorSession(t, f, ann, base)

			for _, step := range test.cycle {
				mustExec(t, f.db, step)
			}
			var closed int
			if err := f.db.QueryRow(`SELECT count(*) FROM gridcraft_sessions WHERE session_id=? AND closed_at IS NOT NULL`, editor.SessionID).Scan(&closed); err != nil || closed != 1 {
				t.Fatalf("retirement left the editor's ticket open: %d %v", closed, err)
			}
			wantCode(t, f.do(ann, "POST", base+"/editors"+q, `{"editor":"bob@ex.com"}`), 200, "same owner shares again")
			wantError(t, f.do(bob, "POST", base+"/sessions"+q, `{"session_id":"`+editor.SessionID+`"}`), 409, "editor_session_expired", "old ticket after reissue")
			wantCode(t, f.do(bob, "POST", base+"/edits"+q, cellEdit(editor.SessionID, 1, 1, "D4", "old-ticket")), 409, "old ticket cannot edit")
			if fresh := openEditorSession(t, f, bob, base); fresh.SessionID == editor.SessionID {
				t.Fatal("the new grant did not open a new ticket")
			}
			var ownerClosed int
			if err := f.db.QueryRow(`SELECT count(*) FROM gridcraft_sessions WHERE session_id=? AND closed_at IS NOT NULL`, mine.SessionID).Scan(&ownerClosed); err != nil || ownerClosed != 0 {
				t.Fatalf("the owner's own ticket holds no grant, closed=%d %v", ownerClosed, err)
			}
		})
	}
}

// issueWithinOneSecond runs loss and reissue inside one wall-clock second, the
// only window in which a new issuance could take the old one's granted_at. It
// starts on a fresh second and retries if a slow step crossed into the next.
func issueWithinOneSecond(t *testing.T, issue func(), lose func(), reissue func()) {
	t.Helper()
	for attempt := 0; attempt < 5; attempt++ {
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 5*time.Millisecond)))
		start := time.Now().Unix()
		issue()
		lose()
		reissue()
		if time.Now().Unix() == start {
			return
		}
	}
	t.Log("the host never finished the three steps inside one second; the assertions below still hold")
}

// Retirement and a same-owner reissue in one second with the real clock: the
// new grant is a new operation and an unrelated backup must not retire it.
func TestPageGrantReissuedInTheSameSecondSurvivesRestore(t *testing.T) {
	f := gridcraftInstanceFixture(t)
	seedInstanceUser(t, f.db, "bob", "bob@ex.com", "ws-old", "MEMBER")
	wmSeedPage(t, f.db, "ws-old", "same-second", "same-second", "Page", "boss", "")
	q := "?workspace_id=ws-old"
	grants := "/api/v1/pages/same-second/grants" + q
	body := `{"subject_type":"user","subject":"bob@ex.com","level":"read"}`
	var old string
	issueWithinOneSecond(t, func() {
		mustExec(t, f.db, `DELETE FROM page_grants WHERE page_id='same-second'`)
		wantCode(t, f.do(f.wsAdmin, "PUT", grants, body), 200, "issue")
		if err := f.db.QueryRow(`SELECT granted_at FROM page_grants WHERE page_id='same-second'`).Scan(&old); err != nil {
			t.Fatal(err)
		}
	}, func() {
		mustExec(t, f.db, `UPDATE workspace_members SET role='VIEWER' WHERE workspace_id='ws-old' AND user_id='wsadmin'`)
		mustExec(t, f.db, `UPDATE workspace_members SET role='ADMIN' WHERE workspace_id='ws-old' AND user_id='wsadmin'`)
	}, func() {
		wantCode(t, f.do(f.wsAdmin, "PUT", grants, body), 200, "reissue")
	})
	var issued string
	if err := f.db.QueryRow(`SELECT granted_at FROM page_grants WHERE page_id='same-second' AND retired_at IS NULL`).Scan(&issued); err != nil {
		t.Fatal(err)
	}
	if issued == old {
		t.Errorf("the new issuance took the retired one's granted_at %s", issued)
	}
	dump, err := backup.DumpWorkspace(t.Context(), f.db, "ws-old")
	if err != nil {
		t.Fatal(err)
	}
	slug := dump.Tables["workspaces"][0]["slug"].(string)
	if _, err := backup.RestoreDumpTxHooks(t.Context(), f.db, dump, &backup.RestoreDumpHooks{PreInsert: func(ctx context.Context, tx *sql.Tx) error {
		_, err := backup.ReplaceWorkspaceContents(ctx, tx, "ws-old", slug)
		return err
	}}); err != nil {
		t.Fatal(err)
	}
	var live int
	if err := f.db.QueryRow(`SELECT count(*) FROM page_grants WHERE page_id='same-second' AND retired_at IS NULL`).Scan(&live); err != nil || live != 1 {
		t.Fatalf("a replacing restore retired a new issuance that never lost standing: live=%d %v", live, err)
	}
}

// The workbook write path shares the rule: a same-second reissue is not the
// issuance the tombstone remembers.
func TestWorkbookShareInTheSameSecondIsANewIssuance(t *testing.T) {
	f := gridcraftInstanceFixture(t)
	f.r.RegisterGridCraft(appengine.Options{Enabled: true, Editor: true}, gridcraftCellsEngine{})
	seedInstanceUser(t, f.db, "ann", "ann@ex.com", "ws-old", "MEMBER")
	seedInstanceUser(t, f.db, "bob", "bob@ex.com", "ws-old", "MEMBER")
	ann := mintTokenFor(t, f.db, "ann", "workbookann000000000000000")
	base := liveWorkbook(t, f, ann, "ann", "same-second-book")
	q := "?workspace_id=ws-old"
	wantCode(t, publishWorkbook(f.do, ann, base+"/editors"+q, `{"editor":"bob@ex.com","publish":true}`), 200, "publish")
	cycle := func() {
		mustExec(t, f.db, `UPDATE users SET suspended_at='2026-11-06T10:00:00Z' WHERE id='ann'`)
		mustExec(t, f.db, `UPDATE users SET suspended_at=NULL WHERE id='ann'`)
	}
	share := func() { wantCode(t, f.do(ann, "POST", base+"/editors"+q, `{"editor":"bob@ex.com"}`), 200, "share") }
	issueWithinOneSecond(t, share, cycle, share)
	var matched int
	if err := f.db.QueryRow(`SELECT count(*) FROM page_grants g JOIN page_grant_retired_issuances t ON t.page_id=g.page_id AND t.subject_type=g.subject_type AND t.subject_id=g.subject_id AND t.level=g.level AND t.granted_by_user_id=g.granted_by_user_id AND t.granted_at=g.granted_at WHERE g.page_id='same-second-book'`).Scan(&matched); err != nil || matched != 0 {
		t.Fatalf("the new grant carries a retired issuance's identity: %d %v", matched, err)
	}
}
