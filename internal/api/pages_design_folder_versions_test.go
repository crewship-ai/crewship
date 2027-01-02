package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// threeDesignVersions creates a Design of who's standing with v1 private, v2
// shared and v3 the latest, filed in a folder that gives the crew's agents
// level.
func (g *runScopeRig) threeDesignVersions(t *testing.T, who, level string) string {
	t.Helper()
	owner, role := g.f.rig.adminID, "OWNER"
	if who == "owner" {
		owner, role = g.f.a.HumanUserID, "MEMBER"
	}
	id := g.design(t, owner, role, "folder-design")
	switch who {
	case "editor":
		g.grant(t, id, "user", g.f.a.HumanUserID, "write")
	case "reader":
		g.grant(t, id, "user", g.f.a.HumanUserID, "read")
	}
	for _, name := range []string{"Shared frame", "Newest frame"} {
		wantCode(t, g.designHuman(t, g.router.pages.ApplyDesign, owner, role, "folder-design", strings.Replace(designRunOp, `"Frame"`, `"`+name+`"`, 1)), 200, name)
	}
	mustExec(t, g.f.rig.db, `UPDATE pages SET private_audience=0 WHERE id=?`, id)
	mustExec(t, g.f.rig.db, `UPDATE artifact_version_heads SET shared_version=2 WHERE page_id=?`, id)
	g.folder(t, "design-versions", g.f.a.CrewID, level, id)
	return id
}

// The folder's rule is the same for a Design: the shared version, never the
// live canvas, the history or a version that is not shared.
func TestFolderReach_ReadsTheSharedDesignOnly(t *testing.T) {
	for _, level := range []string{folderAgentAccessRead, folderAgentAccessPropose} {
		for _, who := range []string{"owner", "editor", "reader"} {
			t.Run(level+"/"+who, func(t *testing.T) {
				g := newDesignRunRig(t)
				id := g.threeDesignVersions(t, who, level)
				g.start(t)
				for payload, open := range map[string]bool{`{}`: true, `{"version":1}`: false, `{"version":2}`: true, `{"version":3}`: false} {
					w := g.designTool("design_get", "folder-design", payload)
					if (w.Code == 200) != open {
						t.Errorf("design_get %s: %d, open=%v; %.300s", payload, w.Code, open, w.Body)
					}
					if strings.Contains(w.Body.String(), "Newest frame") {
						t.Errorf("design_get %s tells the newest canvas", payload)
					}
					if open && w.Code == 200 && (designVersionOf(t, w) != 2 || !strings.Contains(w.Body.String(), "Shared frame")) {
						t.Errorf("design_get %s is not the shared version: %.300s", payload, w.Body)
					}
				}
				w := g.designTool("design_versions", "folder-design", `{}`)
				wantCode(t, w, 200, "design_versions")
				for _, private := range []string{`"version":1,`, `"version":3,`} {
					if strings.Contains(w.Body.String(), private) {
						t.Errorf("design_versions tells %s: %s", private, w.Body)
					}
				}
				mustExec(t, g.f.rig.db, `UPDATE artifact_version_heads SET shared_version=0 WHERE page_id=?`, id)
				for _, payload := range []string{`{}`, `{"version":1}`, `{"version":2}`, `{"version":3}`} {
					if w := g.designTool("design_get", "folder-design", payload); w.Code == 200 {
						t.Errorf("nothing is shared, design_get %s read: %.300s", payload, w.Body)
					}
				}
			})
		}
	}
}

func TestFolderReach_DoesNotNarrowAChosenDesign(t *testing.T) {
	for _, choice := range []string{"attached", "granted"} {
		t.Run(choice, func(t *testing.T) {
			g := newDesignRunRig(t)
			id := g.threeDesignVersions(t, "owner", folderAgentAccessRead)
			if choice == "attached" {
				g.start(t, id)
			} else {
				mustExec(t, g.f.rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,'agent',?,'read',?)`, id, g.f.a.AgentID, g.f.a.HumanUserID)
				g.start(t)
			}
			for v := 1; v <= 3; v++ {
				if w := g.designTool("design_get", "folder-design", fmt.Sprintf(`{"version":%d}`, v)); w.Code != 200 {
					t.Errorf("version %d: %d %s", v, w.Code, w.Body)
				}
			}
			if w := g.designTool("design_get", "folder-design", `{}`); !strings.Contains(w.Body.String(), "Newest frame") {
				t.Errorf("the live canvas is gone: %.300s", w.Body)
			}
		})
	}
}

// Export decides through the same rule as the read: called for a run that has
// only the folder, it renders the shared version and refuses the others.
func TestFolderReach_ExportsTheSharedDesignOnly(t *testing.T) {
	for _, who := range []string{"owner", "editor"} {
		t.Run(who, func(t *testing.T) {
			g := &kindReachRig{runScopeRig: newDesignRunRig(t)}
			id := g.threeDesignVersions(t, who, folderAgentAccessRead)
			g.start(t)
			export := func(query string) *httptest.ResponseRecorder {
				r := g.agentRequest(http.MethodGet, "/?workspace_id="+g.f.a.WorkspaceID+query, "")
				w := httptest.NewRecorder()
				checked, ok := g.router.pages.artifactAgentRequest(w, r)
				if !ok {
					t.Fatalf("run control: %d %s", w.Code, w.Body)
				}
				checked.SetPathValue("slug", "@"+id)
				g.router.pages.ExportDesign(w, checked)
				return w
			}
			for _, query := range []string{"", "&version=2"} {
				w := export(query)
				wantCode(t, w, 200, "export "+query)
				if v := w.Header().Get("X-Crewship-Design-Version"); v != "2" {
					t.Errorf("export %q is version %s", query, v)
				}
				if body := w.Body.String(); !strings.Contains(body, "Shared frame") || strings.Contains(body, "Newest frame") {
					t.Errorf("export %q is not the shared version: %.600s", query, body)
				}
			}
			for _, query := range []string{"&version=1", "&version=3"} {
				if w := export(query); w.Code != 404 {
					t.Errorf("export %s: %d", query, w.Code)
				}
			}
			mustExec(t, g.f.rig.db, `UPDATE artifact_version_heads SET shared_version=0 WHERE page_id=?`, id)
			if w := export(""); w.Code == 200 {
				t.Error("nothing is shared, the export still gave a file")
			}
		})
	}
}
