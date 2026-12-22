package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// can_publish is what publish and withdraw would answer now: they need the
// authority over the page and Edit, in every state of the application.
func TestPageCanPublishMatchesPublishing(t *testing.T) {
	h, ws, owner := reviewPublishedFixture(t)
	var page, slug string
	if err := h.db.QueryRow(`SELECT id,slug FROM pages WHERE workspace_id=?`, ws).Scan(&page, &slug); err != nil {
		t.Fatal(err)
	}
	for id, role := range map[string]string{"boss": "ADMIN", "editing-boss": "ADMIN", "editor": "MEMBER"} {
		pagesSeedUser(t, h, ws, id, id+"@example.com", role)
	}
	for _, id := range []string{"editing-boss", "editor"} {
		mustExec(t, h.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) VALUES(?,'user',?,'write',?,?)`, page, id, owner, tsformat.Format(time.Now()))
	}
	people := []struct {
		id, role string
		want     bool
	}{{owner, "OWNER", true}, {"boss", "ADMIN", false}, {"editing-boss", "ADMIN", true}, {"editor", "MEMBER", false}}
	call := func(handler http.HandlerFunc, method, user, role, body string) *httptest.ResponseRecorder {
		r := pagesRequest(t, method, "/", ws, user, role, body)
		r.SetPathValue("slug", slug)
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	check := func(t *testing.T) {
		t.Helper()
		for _, p := range people {
			for name, handler := range map[string]http.HandlerFunc{"application": h.PageApplication, "publications": h.PublicationHistory} {
				w := call(handler, "GET", p.id, p.role, "")
				var got struct {
					CanPublish *bool `json:"can_publish"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || got.CanPublish == nil {
					t.Errorf("%s %s: %d %.200s", p.id, name, w.Code, w.Body)
				} else if *got.CanPublish != p.want {
					t.Errorf("%s %s: can_publish %v, want %v", p.id, name, *got.CanPublish, p.want)
				}
			}
			// A stale version is refused only after the authority was accepted.
			if code := call(h.UnpublishProject, "POST", p.id, p.role, `{"expected_publication":99}`).Code; (code == 409) != p.want {
				t.Errorf("%s withdraw: %d, want accepted %v", p.id, code, p.want)
			}
		}
	}
	t.Run("published", check)
	mustExec(t, h.db, `UPDATE page_project_live SET published=0 WHERE page_id=?`, page)
	t.Run("withdrawn", check)
	mustExec(t, h.db, `DELETE FROM page_project_live WHERE page_id=?`, page)
	t.Run("never published", func(t *testing.T) {
		for _, p := range people {
			w := call(h.PageApplication, "GET", p.id, p.role, "")
			var got map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got["can_publish"] != p.want {
				t.Errorf("%s: %d %.200s, want %v", p.id, w.Code, w.Body, p.want)
			}
		}
	})
}
