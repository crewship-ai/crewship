package api

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// A token issued for something else changes no page, whoever owns the page and
// whatever the request carries. The handlers of the scope-exempt page routes
// decide between reading and editing; a token for neither never reaches them.
func TestTokenWithoutPagesScopeReachesNoPageMutation(t *testing.T) {
	h, workspace, owner, create := artifactProjectFixture(t)
	body := strings.TrimPrefix(artifactProjectBody(0, "Mine"), "{")
	if got := create(owner, http.MethodPost, "artifacts", `{"slug":"mine","name":"Mine",`+body); got.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", got.Code, got.Body)
	}
	router, err := NewRouter(h.db, "synthetic-page-scope-secret-32-chars", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	router.RegisterSlidesHuman(true)
	registerGridCraftTestRoutes(router)
	send := func(token, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Workspace-ID", workspace)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		return out
	}
	other := mintIngressScopedToken(t, h.db, owner, "page-other", "skills:write")
	read := mintIngressScopedToken(t, h.db, owner, "page-read", "pages:read")
	write := mintIngressScopedToken(t, h.db, owner, "page-write", "pages:write")

	param := regexp.MustCompile(`\{[^}]+\}`)
	seen := 0
	for _, route := range router.mutationRoutes {
		if !isPagePattern(route.Pattern) && selfPageScope(route.Pattern) == scopeSelf {
			continue
		}
		seen++
		path := param.ReplaceAllString(strings.Replace(route.Pattern, "{slug}", "mine", 1), "x")
		if got := send(other, route.Method, path, `not json`); got.Code != http.StatusForbidden {
			t.Errorf("skills:write on %s %s: %d %s, want 403", route.Method, route.Pattern, got.Code, got.Body)
		}
		if route.Scope == scopeSelf &&
			!strings.HasPrefix(route.Pattern, "/api/v1/pages/{slug}/craft/") &&
			!strings.HasPrefix(route.Pattern, "/api/v1/pages/{slug}/mooring/") {
			t.Errorf("%s %s takes any token; only Craft and Mooring decide the scope themselves", route.Method, route.Pattern)
		}
	}
	if seen < 40 {
		t.Fatalf("only %d page routes were checked", seen)
	}

	for _, c := range []struct {
		token, method, body string
		want                int
	}{
		{read, http.MethodPatch, `{"name":"Read"}`, http.StatusForbidden},
		{read, http.MethodDelete, ``, http.StatusForbidden},
		{write, http.MethodPatch, `{"name":"Written"}`, http.StatusOK},
		{write, http.MethodDelete, ``, http.StatusNoContent},
	} {
		if got := send(c.token, c.method, "/api/v1/pages/mine", c.body); got.Code != c.want {
			t.Errorf("%s with %q: %d %s, want %d", c.method, c.token, got.Code, got.Body, c.want)
		}
	}
}

// Written out by hand from the route files, not from the rule under test: the
// page, folder and document mutations that asked no scoped token for anything.
// A route that is renamed or dropped has to be looked at here too.
var ownedPageMutations = map[string]string{
	"POST /api/v1/agents/{agentId}/chats/{chatId}/content-requests/{requestId}":              "pages:write",
	"POST /api/v1/pages/{slug}/craft/document/save":                                          scopeSelf,
	"POST /api/v1/pages/{slug}/craft/document/import":                                        scopeSelf,
	"POST /api/v1/pages/{slug}/craft/document/restore":                                       scopeSelf,
	"POST /api/v1/pages/{slug}/craft/document/reconcile":                                     scopeSelf,
	"POST /api/v1/pages/{slug}/craft/proposals/{proposalID}/accept":                          scopeSelf,
	"POST /api/v1/pages/{slug}/craft/proposals/{proposalID}/reject":                          scopeSelf,
	"PATCH /api/v1/pages/{slug}":                                                             "pages:write",
	"DELETE /api/v1/pages/{slug}":                                                            "pages:write",
	"POST /api/v1/pages/{slug}/archive":                                                      "pages:write",
	"POST /api/v1/pages/{slug}/archive/delete":                                               "pages:write",
	"POST /api/v1/pages/{slug}/unarchive":                                                    "pages:write",
	"POST /api/v1/pages/{slug}/return-private":                                               "pages:write",
	"PUT /api/v1/pages/{slug}/panels/{panelId}/data":                                         "pages:write",
	"POST /api/v1/pages/{slug}/panels/{panelId}/producer/authorize":                          "pages:write",
	"PUT /api/v1/pages/{slug}/grants":                                                        "pages:write",
	"DELETE /api/v1/pages/{slug}/grants":                                                     "pages:write",
	"PATCH /api/v1/page-folders/{slug}":                                                      "pages:write",
	"POST /api/v1/page-folders/{slug}/pages":                                                 "pages:write",
	"DELETE /api/v1/page-folders/{slug}/pages/{page}":                                        "pages:write",
	"POST /api/v1/page-folders/{slug}/pages:batch":                                           "pages:write",
	"PUT /api/v1/pages/{slug}/project":                                                       "pages:write",
	"POST /api/v1/pages/{slug}/project/build":                                                "pages:write",
	"POST /api/v1/pages/{slug}/project/restore":                                              "pages:write",
	"POST /api/v1/pages/{slug}/project/check":                                                "pages:write",
	"POST /api/v1/pages/{slug}/project/publish":                                              "pages:write",
	"POST /api/v1/pages/{slug}/project/unpublish":                                            "pages:write",
	"POST /api/v1/pages/{slug}/rollback":                                                     "pages:write",
	"POST /api/v1/pages/{slug}/public":                                                       "pages:write",
	"DELETE /api/v1/pages/{slug}/public/{tokenId}":                                           "pages:write",
	"POST /api/v1/pages/{slug}/webhooks":                                                     "pages:write",
	"DELETE /api/v1/pages/{slug}/webhooks/{webhookId}":                                       "pages:write",
	"POST /api/v1/crews/{crewId}/shared-files/{attachmentId}/document":                       "pages:write",
	"POST /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document":       "pages:write",
	"POST /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document/share": "pages:write",
	"POST /api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}":      "pages:write",
	"PUT /api/v1/pages/{slug}/craft/agent-access":                                            scopeSelf,
	"POST /api/v1/pages/{slug}/craft/sessions":                                               scopeSelf,
	"POST /api/v1/pages/{slug}/craft/sessions/reauthorize":                                   scopeSelf,
	"POST /api/v1/pages/{slug}/craft/sessions/end":                                           scopeSelf,
	"POST /api/v1/pages/{slug}/craft/tasks":                                                  scopeSelf,
	"POST /api/v1/pages/{slug}/craft/tasks/cancel":                                           scopeSelf,
	"POST /api/v1/pages/{slug}/craft/presence":                                               scopeSelf,
	"POST /api/v1/pages/{slug}/craft/lease":                                                  scopeSelf,
	"POST /api/v1/pages/{slug}/craft/lease/acquire":                                          scopeSelf,
	"POST /api/v1/pages/{slug}/craft/lease/renew":                                            scopeSelf,
	"POST /api/v1/pages/{slug}/craft/lease/release":                                          scopeSelf,
	"POST /api/v1/pages/{slug}/craft/lease/request-handoff":                                  scopeSelf,
	"POST /api/v1/pages/{slug}/craft/lease/handoff":                                          scopeSelf,
	"POST /api/v1/pages/{slug}/craft/initialize":                                             scopeSelf,
	"POST /api/v1/pages/{slug}/craft/import":                                                 scopeSelf,
	"POST /api/v1/pages/{slug}/craft/import/{id}/initialize":                                 scopeSelf,
	"POST /api/v1/pages/{slug}/craft/document/share":                                         scopeSelf,
	"POST /api/v1/pages/{slug}/craft/document/calculation":                                   scopeSelf,
	"POST /api/v1/pages/{slug}/craft/document/migrate-workbook":                              scopeSelf,
	"POST /api/v1/pages/{slug}/craft/document/undo":                                          scopeSelf,
	"POST /api/v1/pages/{slug}/craft/document/action":                                        scopeSelf,
}

func TestOwnedPageMutationsAskForAPagesScope(t *testing.T) {
	r, err := NewRouter(setupTestDB(t), "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	declared := map[string]string{}
	for _, route := range r.mutationRoutes {
		declared[route.Method+" "+route.Pattern] = route.Scope
	}
	for route, want := range ownedPageMutations {
		if got, ok := declared[route]; !ok || got != want {
			t.Errorf("%s declares %q (registered: %v), want %q", route, got, ok, want)
		}
	}
	for _, route := range r.mutationRoutes {
		key := route.Method + " " + route.Pattern
		if _, listed := ownedPageMutations[key]; !listed && route.Role == roleSelf &&
			(strings.Contains(route.Pattern, "/page") || strings.Contains(route.Pattern, "/document") || strings.Contains(route.Pattern, "/craft") || strings.Contains(route.Pattern, "/content-requests")) &&
			!strings.Contains(route.Pattern, "/mooring/") {
			t.Errorf("%s is not in the list; decide which token may call it", key)
		}
	}
}

// Agents and the server's own services carry no token scopes; the rule for
// personal tokens takes nothing from them.
func TestInternalAndAgentTokensStillChangePages(t *testing.T) {
	g := runTokenSaveRig(t)
	g.start(t)
	for name, bearer := range map[string]string{"internal-only": "", "agent-run": g.runToken} {
		if got := g.save(t, name, bearer); got.Code/100 != 2 {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
	if n := g.pageCount(t); n < 2 {
		t.Errorf("%d pages were saved, want both", n)
	}
}
