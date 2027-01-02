package api

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// publishAs publishes one more version of slug as its owner.
func (g *runScopeRig) publishAs(t *testing.T, owner, role, slug, body string) {
	t.Helper()
	req := pagesRequest(t, "POST", "/api/v1/pages/"+slug+"/artifact/versions", g.f.a.WorkspaceID, owner, role, body)
	req.SetPathValue("slug", slug)
	req.Header.Set("Authorization", "Bearer "+g.tokens[owner])
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.router.pages.PublishArtifactProject(w, req.WithContext(context.WithValue(req.Context(), ctxAuthKind, AuthKindCLIToken)))
	wantCode(t, w, 200, "publish "+slug)
}

// threeVersions creates an artifact of who's standing with v1 private, v2
// shared and v3 the latest, one comment on each, filed in a folder that gives
// the crew's agents level.
func (g *runScopeRig) threeVersions(t *testing.T, who, level string, body func(base int, label string) string) string {
	t.Helper()
	owner, role := g.f.rig.adminID, "OWNER"
	if who == "owner" {
		owner, role = g.f.a.HumanUserID, "MEMBER"
	}
	page := g.create(t, owner, role, "folder-versions")
	switch who {
	case "editor":
		g.grant(t, page, "user", g.f.a.HumanUserID, "write")
	case "reader":
		g.grant(t, page, "user", g.f.a.HumanUserID, "read")
	}
	// The seed is v1; the versions below are of the kind under test.
	g.publishAs(t, owner, role, "folder-versions", body(1, "Shared text"))
	g.publishAs(t, owner, role, "folder-versions", body(2, "Newest text"))
	for v := 1; v <= 3; v++ {
		mustExec(t, g.f.rig.db, `INSERT INTO artifact_project_comments(id,workspace_id,page_id,version,path,selector,quote,text,author,created_at) VALUES(?,?,?,?,'','','',?,?,'2026-12-01T00:00:00Z')`,
			fmt.Sprintf("folder-comment-%d", v), g.f.a.WorkspaceID, page, v, fmt.Sprintf("remark on %d", v), owner)
	}
	mustExec(t, g.f.rig.db, `UPDATE pages SET private_audience=0 WHERE id=?`, page)
	mustExec(t, g.f.rig.db, `UPDATE artifact_version_heads SET shared_version=2 WHERE page_id=?`, page)
	g.folder(t, "versions", g.f.a.CrewID, level, page)
	return page
}

var folderVersionReads = []struct {
	operation, fields string
	slides, optional  bool
}{
	{operation: "artifact_versions", optional: true},
	{operation: "artifact_comments", optional: true},
	{operation: "artifact_files_list", optional: true},
	{operation: "artifact_data_collections"},
	{operation: "artifact_data_read", fields: `"collection":"sales",`},
	{operation: "artifact_slides_read", slides: true},
	{operation: "artifact_export_pdf", slides: true},
}

// A folder's rule opens the shared version to the agents of its crew and
// nothing else, whoever the run works for: its owner's private versions, their
// comments and their origin stay out, and without a shared version there is
// nothing to read.
func TestFolderReach_ReadsTheSharedVersionOnly(t *testing.T) {
	t.Setenv("CREWSHIP_ARTIFACT_DASHBOARD_DATA_ENABLED", "true")
	t.Setenv("CREWSHIP_ARTIFACT_SLIDES_ENABLED", "true")
	for _, level := range []string{folderAgentAccessRead, folderAgentAccessPropose} {
		for _, who := range []string{"owner", "editor", "reader"} {
			for _, slides := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/slides=%v", level, who, slides), func(t *testing.T) {
					g := newRunScopeRig(t)
					body := func(base int, label string) string {
						return strings.ReplaceAll(dashboardBody(base, "sales"), "Dashboard", label)
					}
					if slides {
						body = slidesArtifactBody
					}
					page := g.threeVersions(t, who, level, body)
					g.start(t)
					slug := "folder-versions"
					if slides {
						slug = "@" + page // the Slides tools take only the page's own id
					}
					for _, op := range folderVersionReads {
						if op.slides != slides {
							continue
						}
						payloads := map[string]bool{`{` + op.fields + `"version":1}`: false, `{` + op.fields + `"version":2}`: true, `{` + op.fields + `"version":3}`: false}
						if op.optional {
							payloads[`{}`] = true
						}
						for payload, open := range payloads {
							w := g.tool(op.operation, slug, payload)
							if (w.Code == 200) != open {
								t.Errorf("%s %s: %d, open=%v; %.300s", op.operation, payload, w.Code, open, w.Body)
							}
							for _, private := range []string{"Newest text", "remark on 1", "remark on 3"} {
								if strings.Contains(w.Body.String(), private) {
									t.Errorf("%s %s tells %q", op.operation, payload, private)
								}
							}
						}
					}
					if !slides {
						w := g.tool("artifact_versions", "folder-versions", `{}`)
						for _, want := range []string{"Shared text", "remark on 2"} {
							if !strings.Contains(w.Body.String(), want) {
								t.Errorf("the shared version lacks %q: %s", want, w.Body)
							}
						}
						for _, private := range []string{`"version":1,`, `"version":3,`, `"chat_id"`} {
							if strings.Contains(w.Body.String(), private) {
								t.Errorf("the shared version tells %s: %s", private, w.Body)
							}
						}
					}
					mustExec(t, g.f.rig.db, `UPDATE artifact_version_heads SET shared_version=0 WHERE page_id=?`, page)
					for _, op := range folderVersionReads {
						if op.slides != slides {
							continue
						}
						for v := 1; v <= 3; v++ {
							if w := g.tool(op.operation, slug, fmt.Sprintf(`{%s"version":%d}`, op.fields, v)); w.Code == 200 {
								t.Errorf("nothing is shared, %s read version %d: %.300s", op.operation, v, w.Body)
							}
						}
					}
				})
			}
		}
	}
}

// What the person opens to the run on purpose stays wider than the folder:
// an artifact attached to the message, and the agent's own grant.
func TestFolderReach_DoesNotNarrowAPersonsOwnChoice(t *testing.T) {
	for _, choice := range []string{"attached", "granted"} {
		t.Run(choice, func(t *testing.T) {
			g := newRunScopeRig(t)
			page := g.threeVersions(t, "owner", folderAgentAccessRead, artifactProjectBody)
			if choice == "attached" {
				g.start(t, page)
			} else {
				mustExec(t, g.f.rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,'agent',?,'read',?)`, page, g.f.a.AgentID, g.f.a.HumanUserID)
				g.start(t)
			}
			for _, version := range []int{1, 2, 3} {
				if w := g.tool("artifact_versions", "folder-versions", fmt.Sprintf(`{"version":%d}`, version)); w.Code != 200 {
					t.Errorf("version %d: %d %s", version, w.Code, w.Body)
				}
			}
			if w := g.tool("artifact_versions", "folder-versions", `{}`); !strings.Contains(w.Body.String(), "Newest text") {
				t.Errorf("the latest version is gone: %s", w.Body)
			}
		})
	}
}

// A routine a person started reaches an artifact through the folder no wider
// than a chat does: the shared version, not the newer one, whether that person
// owns it, edits it, or reads it by a grant or by the folder alone.
func TestFolderReach_ARoutineOfAPersonReadsTheSharedVersionOnly(t *testing.T) {
	for _, level := range []string{folderAgentAccessRead, folderAgentAccessPropose} {
		for _, who := range []string{"owner", "editor", "reader", "folder reader"} {
			t.Run(level+"/"+who, func(t *testing.T) {
				g := newRunScopeRig(t)
				g.threeVersions(t, who, level, func(base int, label string) string {
					return strings.ReplaceAll(dashboardBody(base, "sales"), "Dashboard", label)
				})
				if who == "folder reader" {
					mustExec(t, g.f.rig.db, `INSERT INTO page_folder_acl(folder_id,subject_type,subject_id,can_read,can_write,set_at) VALUES('folder-versions','user',?,1,0,datetime('now'))`, g.f.a.HumanUserID)
				}
				u := g.routineBy(t, "folder-routine", g.f.a.HumanUserID)
				for payload, open := range map[string]bool{`{}`: true, `{"version":1}`: false, `{"version":2}`: true, `{"version":3}`: false} {
					w := u.tool(g, "artifact_versions", "folder-versions", payload)
					if (w.Code == 200) != open {
						t.Errorf("%s: %d, open=%v; %.300s", payload, w.Code, open, w.Body)
					}
					if open && !strings.Contains(w.Body.String(), "Shared text") {
						t.Errorf("%s lacks the shared version: %.300s", payload, w.Body)
					}
					for _, private := range []string{"Newest text", "remark on 1", "remark on 3", `"version":1,`, `"version":3,`} {
						if strings.Contains(w.Body.String(), private) {
							t.Errorf("%s tells %q", payload, private)
						}
					}
				}
			})
		}
	}
}
