package api

import (
	"encoding/json"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

// A backup from the time an artifact was shared, restored after it became
// private, brings its link back revoked, and sharing it again does not revive it.
func TestRestoredLinkOfAPrivateArtifactStaysOffWhenSharedAgain(t *testing.T) {
	h, ws, owner, call := artifactProjectFixture(t)
	if got := call(owner, "POST", "artifacts", `{"slug":"three-screens","name":"Three screens",`+artifactProjectBody(0, "Version one")[1:]); got.Code != 201 {
		t.Fatalf("create %d %s", got.Code, got.Body)
	}
	if got := call(owner, "POST", "three-screens/artifact/share", `{"base_version":1,"version":1}`); got.Code != 200 {
		t.Fatalf("share %d %s", got.Code, got.Body)
	}
	execOrFatal(t, h.db, `INSERT INTO page_public_tokens(id,page_id,token_hash,expires_at,created_by_user_id) SELECT 'before',id,'before-hash','2999-01-01T00:00:00Z',owner_user_id FROM pages WHERE slug='three-screens'`)
	actor := backup.Actor{UserID: owner, Role: "ADMIN"}
	recipients, identities := restoreFixtureKeys(t)
	created, err := backup.CreateBackup(t.Context(), h.db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: actor, Recipients: recipients})
	if err != nil {
		t.Fatal(err)
	}
	// Private now, and the link was deleted. The artifact is here, so the
	// restore does not bring the link back.
	execOrFatal(t, h.db, `UPDATE pages SET private_audience=1 WHERE slug='three-screens'`)
	execOrFatal(t, h.db, `DELETE FROM page_public_tokens`)
	if _, err := restoreConfirmed(t.Context(), h.db, backup.RestoreOptions{Path: created.Path, Identities: identities, Actor: actor}); err != nil {
		t.Fatal(err)
	}
	links := func(when string) {
		t.Helper()
		var rows, live int
		if err := h.db.QueryRow(`SELECT count(*),count(*) FILTER (WHERE revoked_at IS NULL) FROM page_public_tokens`).Scan(&rows, &live); err != nil || rows != 0 || live != 0 {
			t.Errorf("%s: links %d, working %d, %v", when, rows, live, err)
		}
	}
	links("after the restore")
	preview := call(owner, "POST", "three-screens/artifact/share", `{"base_version":1,"version":1,"dry_run":true}`)
	var seen struct {
		EndsPrivate bool              `json:"ends_private"`
		ReviewToken string            `json:"review_token"`
		PublicLinks []json.RawMessage `json:"public_links"`
	}
	if err := json.Unmarshal(preview.Body.Bytes(), &seen); err != nil || preview.Code != 200 || !seen.EndsPrivate || seen.ReviewToken == "" || len(seen.PublicLinks) != 0 {
		t.Errorf("the question ends privacy %t and lists %d links: %d %s %v", seen.EndsPrivate, len(seen.PublicLinks), preview.Code, preview.Body, err)
	}
	if got := call(owner, "POST", "three-screens/artifact/share", `{"base_version":1,"version":1}`); got.Code != 200 {
		t.Fatalf("share again %d %s", got.Code, got.Body)
	}
	links("after sharing again")
	var private int
	if err := h.db.QueryRow(`SELECT private_audience FROM pages WHERE slug='three-screens'`).Scan(&private); err != nil || private != 0 {
		t.Errorf("private %d %v", private, err)
	}
}
