package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Concurrent requests that collide on a UNIQUE index used to answer 500 on
// the losing side: the handlers checked the slug before (or outside) the
// write and turned the INSERT/UPDATE constraint failure into an internal
// error. A lost race on a known constraint is the caller's conflict (409);
// any other database failure must stay a 500.

// raceRequests runs n requests that all wait on one barrier, so they reach
// the handler at the same moment, and returns their recorders in order.
func raceRequests(n int, do func(i int) *httptest.ResponseRecorder) []*httptest.ResponseRecorder {
	out := make([]*httptest.ResponseRecorder, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			out[i] = do(i)
		})
	}
	close(start)
	wg.Wait()
	return out
}

// assertOneWinner fails unless exactly one recorder has the success status
// and every other one is a 409 carrying wantCode (when wantCode is set).
func assertOneWinner(t *testing.T, recs []*httptest.ResponseRecorder, success int, wantCode string) int {
	t.Helper()
	winner := -1
	for i, rec := range recs {
		switch rec.Code {
		case success:
			if winner >= 0 {
				t.Fatalf("requests %d and %d both succeeded", winner, i)
			}
			winner = i
		case http.StatusConflict:
			if wantCode != "" {
				var body struct {
					Code string `json:"code"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != wantCode {
					t.Errorf("request %d: 409 body %s, want code %q", i, rec.Body.String(), wantCode)
				}
			}
		default:
			t.Errorf("request %d: status %d, want %d or 409; body=%s", i, rec.Code, success, rec.Body.String())
		}
	}
	if winner < 0 {
		t.Fatalf("no request succeeded")
	}
	return winner
}

func assertConflictCode(t *testing.T, rec *httptest.ResponseRecorder, wantCode string) {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode 409 body: %v (%s)", err, rec.Body.String())
	}
	if body.Code != wantCode {
		t.Fatalf("code = %q, want %q; body=%s", body.Code, wantCode, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// isUniqueViolationOn
// ---------------------------------------------------------------------------

func TestUniqueConflict_HelperMatchesOnlyTheNamedConstraint(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)

	_, slugErr := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES ('ws-dup', 'Dup', 'test')`)
	_, pkErr := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, 'Dup', 'other-slug')`, wsID)
	execOrFatal(t, db, `INSERT INTO projects (id, workspace_id, name, slug) VALUES ('p1', ?, 'P', 'p')`, wsID)
	_, projErr := db.Exec(`INSERT INTO projects (id, workspace_id, name, slug) VALUES ('p2', ?, 'P', 'p')`, wsID)
	_, notNullErr := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES ('ws-null', NULL, 'nullname')`)
	execOrFatal(t, db, `CREATE TRIGGER uc_fake_unique BEFORE INSERT ON labels
		BEGIN SELECT RAISE(ABORT, 'UNIQUE constraint failed: workspaces.slug'); END`)
	_, fakeErr := db.Exec(`INSERT INTO labels (id, workspace_id, name, color) VALUES ('l1', ?, 'x', '#fff')`, wsID)

	for name, err := range map[string]error{"slug": slugErr, "pk": pkErr, "project": projErr, "notnull": notNullErr, "fake": fakeErr} {
		if err == nil {
			t.Fatalf("%s: expected the statement to fail", name)
		}
	}

	cases := []struct {
		name    string
		err     error
		columns []string
		want    bool
	}{
		{"workspace slug", slugErr, []string{"workspaces.slug"}, true},
		{"column prefix", slugErr, []string{"workspaces.sl"}, false},
		{"longer column list", slugErr, []string{"workspaces.slug", "workspaces.name"}, false},
		{"other table", slugErr, []string{"projects.slug"}, false},
		{"primary key is not unique", pkErr, []string{"workspaces.id"}, false},
		{"composite", projErr, []string{"projects.workspace_id", "projects.slug"}, true},
		{"composite first column only", projErr, []string{"projects.workspace_id"}, false},
		{"composite last column only", projErr, []string{"projects.slug"}, false},
		{"not null", notNullErr, []string{"workspaces.name"}, false},
		{"trigger text mimicking unique", fakeErr, []string{"workspaces.slug"}, false},
		{"plain error with the same text", errors.New("UNIQUE constraint failed: workspaces.slug"), []string{"workspaces.slug"}, false},
		{"wrapped", fmt.Errorf("insert: %w", slugErr), []string{"workspaces.slug"}, true},
		{"nil", nil, []string{"workspaces.slug"}, false},
		{"no columns", slugErr, nil, false},
	}
	for _, tc := range cases {
		if got := isUniqueViolationOn(tc.err, tc.columns...); got != tc.want {
			t.Errorf("%s: isUniqueViolationOn(%v, %v) = %v, want %v", tc.name, tc.err, tc.columns, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Workspaces
// ---------------------------------------------------------------------------

func ucCreateWorkspace(h *WorkspaceHandler, uw userWS, slug string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces",
		strings.NewReader(`{"name":"Race","slug":"`+slug+`"}`))
	req = withWorkspaceUser(req, uw.userID, uw.wsID, "OWNER")
	rec := httptest.NewRecorder()
	h.Create(rec, req)
	return rec
}

func TestUniqueConflict_WorkspaceCreateConcurrentSameSlug(t *testing.T) {
	h, uw := covWsMHandler(t)
	const n = 8
	recs := raceRequests(n, func(int) *httptest.ResponseRecorder {
		return ucCreateWorkspace(h, uw, "race-slug")
	})
	assertOneWinner(t, recs, http.StatusCreated, errCodeWorkspaceSlugTaken)

	var rows, owners int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM workspaces WHERE slug = 'race-slug'`).Scan(&rows); err != nil {
		t.Fatalf("count workspaces: %v", err)
	}
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM workspace_members m JOIN workspaces w ON w.id = m.workspace_id
		WHERE w.slug = 'race-slug'`).Scan(&owners); err != nil {
		t.Fatalf("count members: %v", err)
	}
	if rows != 1 || owners != 1 {
		t.Fatalf("workspaces=%d members=%d, want 1 and 1", rows, owners)
	}
}

// A writer outside this handler can still take the slug between the check
// and the INSERT. The trigger plays that writer deterministically: it
// inserts the same slug just before the handler's own row.
func TestUniqueConflict_WorkspaceCreateInsertLosesRace(t *testing.T) {
	h, uw := covWsMHandler(t)
	execOrFatal(t, h.db, `CREATE TRIGGER uc_ws_racer BEFORE INSERT ON workspaces
		WHEN NEW.id NOT LIKE 'racer-%'
		BEGIN INSERT INTO workspaces (id, name, slug) VALUES ('racer-' || NEW.id, 'Racer', NEW.slug); END`)

	assertConflictCode(t, ucCreateWorkspace(h, uw, "contested"), errCodeWorkspaceSlugTaken)

	var rows int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM workspaces WHERE slug = 'contested'`).Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 0 {
		t.Fatalf("rows with contested slug = %d, want 0 (transaction rolled back)", rows)
	}
}

func TestUniqueConflict_WorkspaceCreateUnrelatedFailureStays500(t *testing.T) {
	h, uw := covWsMHandler(t)
	// Same text as a slug collision, but a trigger abort, not a UNIQUE
	// violation: it must not be mistaken for a conflict.
	execOrFatal(t, h.db, `CREATE TRIGGER uc_ws_boom BEFORE INSERT ON workspaces
		BEGIN SELECT RAISE(ABORT, 'UNIQUE constraint failed: workspaces.slug'); END`)
	rec := ucCreateWorkspace(h, uw, "fresh-slug")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rec.Code, rec.Body.String())
	}
}

func TestUniqueConflict_WorkspaceRenameLosesRace(t *testing.T) {
	h, uw := covWsMHandler(t)
	execOrFatal(t, h.db, `CREATE TRIGGER uc_ws_rename_racer BEFORE UPDATE OF slug ON workspaces
		WHEN NEW.id NOT LIKE 'racer-%'
		BEGIN INSERT INTO workspaces (id, name, slug) VALUES ('racer-' || NEW.id, 'Racer', NEW.slug); END`)
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/workspaces/"+uw.wsID, strings.NewReader(`{"slug":"renamed"}`))
	req = withWorkspaceUser(req, uw.userID, uw.wsID, "OWNER")
	rec := httptest.NewRecorder()
	h.Update(rec, req)
	assertConflictCode(t, rec, errCodeWorkspaceSlugTaken)
	if got := covWsMSlug(t, h, uw.wsID); got != "test" {
		t.Fatalf("slug = %q, want unchanged %q", got, "test")
	}
}

// ---------------------------------------------------------------------------
// Projects
// ---------------------------------------------------------------------------

func ucCreateProject(t *testing.T, h *ProjectHandler, userID, wsID, name string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", jsonBody(map[string]any{"name": name}))
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rec := httptest.NewRecorder()
	h.Create(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project %q: status %d body=%s", name, rec.Code, rec.Body.String())
	}
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.ID == "" {
		t.Fatalf("decode project: %v (%s)", err, rec.Body.String())
	}
	return p.ID
}

func ucRenameProject(h *ProjectHandler, userID, wsID, projectID, name string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/projects/"+projectID, jsonBody(map[string]any{"name": name}))
	req.SetPathValue("projectId", projectID)
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rec := httptest.NewRecorder()
	h.Update(rec, req)
	return rec
}

func ucProjectNameSlug(t *testing.T, h *ProjectHandler, id string) (string, string) {
	t.Helper()
	var name, slug string
	if err := h.db.QueryRow(`SELECT name, slug FROM projects WHERE id = ?`, id).Scan(&name, &slug); err != nil {
		t.Fatalf("read project %s: %v", id, err)
	}
	return name, slug
}

func TestUniqueConflict_ProjectRenameSerialConflict(t *testing.T) {
	h, userID, wsID := covProjHandler(t)
	alpha := ucCreateProject(t, h, userID, wsID, "Alpha")
	beta := ucCreateProject(t, h, userID, wsID, "Beta")

	// "ALPHA" slugifies to the slug Alpha already holds.
	assertConflictCode(t, ucRenameProject(h, userID, wsID, beta, "ALPHA"), errCodeProjectSlugTaken)

	if name, slug := ucProjectNameSlug(t, h, alpha); name != "Alpha" || slug != "alpha" {
		t.Errorf("winner = %q/%q, want Alpha/alpha", name, slug)
	}
	if name, slug := ucProjectNameSlug(t, h, beta); name != "Beta" || slug != "beta" {
		t.Errorf("loser = %q/%q, want unchanged Beta/beta", name, slug)
	}
}

func TestUniqueConflict_ProjectRenameConcurrentSameName(t *testing.T) {
	h, userID, wsID := covProjHandler(t)
	names := []string{"One", "Two", "Three", "Four", "Five", "Six"}
	ids := make([]string, len(names))
	for i, name := range names {
		ids[i] = ucCreateProject(t, h, userID, wsID, name)
	}

	recs := raceRequests(len(ids), func(i int) *httptest.ResponseRecorder {
		return ucRenameProject(h, userID, wsID, ids[i], "Target")
	})
	winner := assertOneWinner(t, recs, http.StatusOK, errCodeProjectSlugTaken)

	for i, id := range ids {
		name, slug := ucProjectNameSlug(t, h, id)
		if i == winner {
			if name != "Target" || slug != "target" {
				t.Errorf("winner = %q/%q, want Target/target", name, slug)
			}
			continue
		}
		if want := names[i]; name != want || slug != slugify(want) {
			t.Errorf("loser %d = %q/%q, want unchanged %q/%q", i, name, slug, want, slugify(want))
		}
	}
}

func TestUniqueConflict_ProjectRenameUnrelatedFailureStays500(t *testing.T) {
	h, userID, wsID := covProjHandler(t)
	id := ucCreateProject(t, h, userID, wsID, "Alpha")
	execOrFatal(t, h.db, `CREATE TRIGGER uc_proj_boom BEFORE UPDATE ON projects
		BEGIN SELECT RAISE(ABORT, 'UNIQUE constraint failed: projects.workspace_id, projects.slug'); END`)
	rec := ucRenameProject(h, userID, wsID, id, "Gamma")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Labels
// ---------------------------------------------------------------------------

func TestUniqueConflict_LabelRenameConflict(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	h := NewIssueHandler(db, nil, nil, newTestLogger())
	seedLabel(t, db, wsID, "bug")
	feature := seedLabel(t, db, wsID, "feature")

	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"name":"bug"}`))
	req.SetPathValue("labelId", feature)
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rec := httptest.NewRecorder()
	h.UpdateLabel(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	var name string
	if err := db.QueryRow(`SELECT name FROM labels WHERE id = ?`, feature).Scan(&name); err != nil || name != "feature" {
		t.Fatalf("loser name = %q err=%v, want unchanged feature", name, err)
	}
}

// ---------------------------------------------------------------------------
// Crews
// ---------------------------------------------------------------------------

func TestUniqueConflict_CrewCreateConcurrentSameSlug(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	recs := raceRequests(6, func(int) *httptest.ResponseRecorder {
		return covCCPost(h, userID, wsID, map[string]any{"name": "Race Crew", "slug": "race-crew"})
	})
	assertOneWinner(t, recs, http.StatusCreated, "")

	var rows int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM crews WHERE workspace_id = ? AND slug = 'race-crew'`, wsID).Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 1 {
		t.Fatalf("crews with slug = %d, want 1", rows)
	}
}

func TestUniqueConflict_CrewCreateInsertLosesRace(t *testing.T) {
	h, userID, wsID := covCCHandler(t)
	execOrFatal(t, h.db, `CREATE TRIGGER uc_crew_racer BEFORE INSERT ON crews
		WHEN NEW.id NOT LIKE 'racer-%'
		BEGIN INSERT INTO crews (id, workspace_id, name, slug) VALUES ('racer-' || NEW.id, NEW.workspace_id, 'Racer', NEW.slug); END`)
	rec := covCCPost(h, userID, wsID, map[string]any{"name": "Late Crew", "slug": "late-crew"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
}

// A soft-deleted crew still holds its slug in UNIQUE(workspace_id, slug);
// the update pre-check skips deleted crews, so the UPDATE used to fail as 500.
func TestUniqueConflict_CrewRenameOntoSoftDeletedSlug(t *testing.T) {
	h, db, userID, wsID := covCruNewCrew(t)
	seedCrewRow(t, db, "uc-old", wsID, "Old", "old")
	execOrFatal(t, db, `UPDATE crews SET deleted_at = datetime('now') WHERE id = 'uc-old'`)
	seedCrewRow(t, db, "uc-live", wsID, "Live", "live")

	rec := covCruDoUpdate(h, "uc-live", userID, wsID, "OWNER", `{"slug":"old"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	var slug string
	if err := db.QueryRow(`SELECT slug FROM crews WHERE id = 'uc-live'`).Scan(&slug); err != nil || slug != "live" {
		t.Fatalf("slug = %q err=%v, want unchanged live", slug, err)
	}
}
