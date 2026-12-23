package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// byAdmin calls a human handler as the workspace's other person, who owns the
// artifacts the run's human was only given access to.
func (g *runScopeRig) byAdmin(t *testing.T, handler func(http.ResponseWriter, *http.Request), slug, body string) {
	t.Helper()
	user := g.f.rig.adminID
	if g.tokens[user] == "" {
		g.tokens[user] = mintTokenFor(t, g.f.rig.db, user, "run-scope-"+user)
	}
	req := pagesRequest(t, http.MethodPost, "/api/v1/pages/artifacts", g.f.a.WorkspaceID, user, "OWNER", body)
	req.Header.Set("Authorization", "Bearer "+g.tokens[user])
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), ctxAuthKind, AuthKindCLIToken))
	req.SetPathValue("slug", slug)
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != 200 && w.Code != 201 {
		t.Fatalf("seed %s: %d %s", slug, w.Code, w.Body)
	}
}

// theirs is someone else's artifact with five versions, the third one shared,
// on which the run's human holds level.
func (g *runScopeRig) theirs(t *testing.T, slug, level string, body func(base int) string) string {
	t.Helper()
	g.byAdmin(t, g.router.pages.CreateArtifactProject, "", `{"slug":"`+slug+`","name":"`+slug+`",`+strings.TrimPrefix(body(0), "{"))
	for base := 1; base < 5; base++ {
		g.byAdmin(t, g.router.pages.PublishArtifactProject, slug, body(base))
	}
	var id string
	if err := g.f.rig.db.QueryRow(`SELECT id FROM pages WHERE workspace_id=? AND slug=?`, g.f.a.WorkspaceID, slug).Scan(&id); err != nil {
		t.Fatal(err)
	}
	g.grant(t, id, "user", g.f.a.HumanUserID, level)
	mustExec(t, g.f.rig.db, `UPDATE artifact_version_heads SET shared_version=3 WHERE page_id=?`, id)
	return id
}

type askedKind struct {
	name  string
	body  func(base int) string
	reads map[string]string
}

func askedKinds(t *testing.T) []askedKind {
	t.Setenv("CREWSHIP_ARTIFACT_DASHBOARD_DATA_ENABLED", "true")
	t.Setenv("CREWSHIP_ARTIFACT_SLIDES_ENABLED", "true")
	common := func(more map[string]string) map[string]string {
		more["artifact_versions"], more["artifact_files_list"], more["artifact_comments"] = `{}`, `{}`, `{}`
		return more
	}
	return []askedKind{
		{"project", func(base int) string { return artifactProjectBody(base, fmt.Sprintf("body-of-v%d", base+1)) }, common(map[string]string{})},
		{"dashboard", func(base int) string {
			return strings.Replace(dashboardBody(base, "sales"), "{", fmt.Sprintf(`{"message":"m%d",`, base), 1)
		}, common(map[string]string{"artifact_data_collections": `{}`, "artifact_data_read": `{"collection":"sales"}`})},
		{"slides", func(base int) string { return slidesArtifactBody(base, fmt.Sprintf("Deck %d", base+1)) }, common(map[string]string{"artifact_slides_read": `{}`})},
	}
}

func withVersion(payload string, version int) string {
	body := strings.TrimPrefix(payload, "{")
	if body != "}" {
		body = "," + body
	}
	return fmt.Sprintf(`{"version":%d%s`, version, body)
}

// Somebody with Edit asks about the version on their screen: the shared one or
// the latest. The answer reads exactly that one, with its data and slides. A
// reader's question reads the shared one.
func TestAskInChat_ReadsWhatThePersonMayRead(t *testing.T) {
	for _, kind := range askedKinds(t) {
		for _, tc := range []struct {
			level   string
			version int
		}{{"write", 3}, {"write", 5}, {"read", 3}} {
			t.Run(fmt.Sprintf("%s/%s/v%d", kind.name, tc.level, tc.version), func(t *testing.T) {
				g := newRunScopeRig(t)
				id := g.theirs(t, "ask-theirs", tc.level, kind.body)
				g.ask(t, id, int64(tc.version))
				g.start(t)
				for operation, payload := range kind.reads {
					for _, p := range []string{payload, withVersion(payload, tc.version)} {
						if w := g.tool(operation, "@"+id, p); w.Code != 200 {
							t.Errorf("%s %s: %d %s", operation, p, w.Code, w.Body)
						}
					}
					for _, other := range []int{1, 3, 5} {
						if other == tc.version {
							continue
						}
						if w := g.tool(operation, "@"+id, withVersion(payload, other)); w.Code != 409 || !strings.Contains(w.Body.String(), "question_version") {
							t.Errorf("%s read version %d: %d %s", operation, other, w.Code, w.Body)
						}
					}
				}
				if w := g.tool("artifact_publish", "@"+id, kind.body(5)); w.Code < 400 {
					t.Errorf("published: %d %s", w.Code, w.Body)
				}
			})
		}
	}
}

// Outside a question a run gets from its human's Edit the latest version, and
// neither the shared one nor the latest one's data and slides.
func TestAskInChat_OrdinaryRunOfAnEditorGainsNothing(t *testing.T) {
	for _, kind := range askedKinds(t) {
		t.Run(kind.name, func(t *testing.T) {
			g := newRunScopeRig(t)
			id := g.theirs(t, "theirs", "write", kind.body)
			g.start(t, id)
			if w := g.tool("artifact_versions", "@"+id, `{"version":5}`); w.Code != 200 {
				t.Fatalf("latest: %d %s", w.Code, w.Body)
			}
			if w := g.tool("artifact_versions", "@"+id, `{"version":3}`); w.Code < 400 {
				t.Fatalf("shared: %d %s", w.Code, w.Body)
			}
			for _, operation := range []string{"artifact_data_collections", "artifact_slides_read"} {
				if payload, ok := kind.reads[operation]; ok {
					if w := g.tool(operation, "@"+id, withVersion(payload, 5)); w.Code < 400 {
						t.Fatalf("%s of the latest: %d %s", operation, w.Code, w.Body)
					}
				}
			}
		})
	}
}

// Edit taken away while the answer is written: the latest version is not read
// again, though the person still opens the shared one.
func TestAskInChat_EditRemovedMidAnswer(t *testing.T) {
	for _, kind := range askedKinds(t) {
		t.Run(kind.name, func(t *testing.T) {
			g := newRunScopeRig(t)
			id := g.theirs(t, "ask-theirs", "write", kind.body)
			g.ask(t, id, 5)
			g.start(t)
			for operation, payload := range kind.reads {
				if w := g.tool(operation, "@"+id, payload); w.Code != 200 {
					t.Errorf("%s: %d %s", operation, w.Code, w.Body)
				}
			}
			mustExec(t, g.f.rig.db, `UPDATE page_grants SET level='read' WHERE page_id=?`, id)
			for operation, payload := range kind.reads {
				if w := g.tool(operation, "@"+id, payload); w.Code != 409 || !strings.Contains(w.Body.String(), "can't be read any more") {
					t.Errorf("%s after Edit was removed: %d %s", operation, w.Code, w.Body)
				}
			}
		})
	}
}
