package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/pages"
)

// The workspace OWNER and ADMIN read other people's pages, audited, and change
// them only with Edit. Every read of the list keeps working without Edit;
// every write is refused without it and works with it.
func TestWorkspaceAdministratorReadsWithoutEditAndWritesWithIt(t *testing.T) {
	type call struct {
		name, method, body string
		handler            func(*PageHandler) http.HandlerFunc
	}
	reads := []call{
		{"page", "GET", "", func(h *PageHandler) http.HandlerFunc { return h.Get }},
		{"versions", "GET", "", func(h *PageHandler) http.HandlerFunc { return h.ListVersions }},
		{"export", "GET", "", func(h *PageHandler) http.HandlerFunc { return h.Export }},
		{"project", "GET", "", func(h *PageHandler) http.HandlerFunc { return h.GetProject }},
	}
	writes := []call{
		{"update", "PATCH", `{"name":"Changed"}`, func(h *PageHandler) http.HandlerFunc { return h.Update }},
		{"rollback", "POST", `{"to":1}`, func(h *PageHandler) http.HandlerFunc { return h.Rollback }},
		{"project save", "PUT", `{"expected_revision":1,"project":{"format":"crewship-page-source/v1","runtime":"react-vite-typescript/v1","files":[{"path":"src/main.tsx","encoding":"utf8","content":"export default 2"}]}}`, func(h *PageHandler) http.HandlerFunc { return h.PutProject }},
	}
	for _, role := range []string{"OWNER", "ADMIN"} {
		for _, edit := range []bool{false, true} {
			name := role + " without Edit"
			if edit {
				name = role + " with Edit"
			}
			t.Run(name, func(t *testing.T) {
				h, _, _, ws, _ := newPagesFixture(t)
				h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
				pageAuthorityUser(t, h.db, ws, "author", "MANAGER")
				pageAuthorityUser(t, h.db, ws, "manager", role)
				mustExec(t, h.db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('author-crew','crew-lookout','author')`)
				do := func(user, role string, c call) *httptest.ResponseRecorder {
					r := pagesRequest(t, c.method, "/api/v1/pages/theirs", ws, user, role, c.body)
					r.SetPathValue("slug", "theirs")
					w := httptest.NewRecorder()
					c.handler(h)(w, r)
					return w
				}
				create := pagesRequest(t, "POST", "/api/v1/pages", ws, "author", "MANAGER", pagesSpecBody("theirs"))
				created := httptest.NewRecorder()
				h.Create(created, create)
				if created.Code != http.StatusCreated {
					t.Fatalf("create: %d %s", created.Code, created.Body)
				}
				first := call{"", "PUT", `{"expected_revision":0,"project":{"format":"crewship-page-source/v1","runtime":"react-vite-typescript/v1","files":[{"path":"src/main.tsx","encoding":"utf8","content":"export default 1"}]}}`, func(h *PageHandler) http.HandlerFunc { return h.PutProject }}
				if w := do("author", "MANAGER", first); w.Code != http.StatusOK {
					t.Fatalf("author's project: %d %s", w.Code, w.Body)
				}
				var page string
				if err := h.db.QueryRow(`SELECT id FROM pages WHERE slug='theirs'`).Scan(&page); err != nil {
					t.Fatal(err)
				}
				if edit {
					mustExec(t, h.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,'user','manager','write','author')`, page)
				}
				for _, c := range reads {
					before := adminReadAudits(t, h, auditActionWorkspaceAdminArtifactRead, "manager", page)
					w := do("manager", role, c)
					if w.Code != http.StatusOK {
						t.Errorf("read %s: %d %s", c.name, w.Code, w.Body)
						continue
					}
					if n := adminReadAudits(t, h, auditActionWorkspaceAdminArtifactRead, "manager", page) - before; n == 0 {
						t.Errorf("read %s through the role was not audited", c.name)
					}
					if c.name == "page" {
						var view struct {
							CanEdit *bool `json:"can_edit"`
						}
						if json.Unmarshal(w.Body.Bytes(), &view) != nil || view.CanEdit == nil || *view.CanEdit != edit {
							t.Errorf("can_edit does not say %v: %s", edit, w.Body)
						}
					}
				}
				want := http.StatusForbidden
				if edit {
					want = http.StatusOK
				}
				for _, c := range writes {
					if w := do("manager", role, c); w.Code != want {
						t.Errorf("write %s: %d %s, want %d", c.name, w.Code, w.Body, want)
					}
				}
			})
		}
	}
}
