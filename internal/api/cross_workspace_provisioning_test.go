package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// With an engine present, building and restarting still find only a crew of the
// caller's own workspace. Without one these routes answer before they look.
func TestProvisioningOfAnotherWorkspacesCrew(t *testing.T) {
	h, wsID, crewID := covProvRig(t, &covCommitClient{}, `{"image":"ubuntu:22.04"}`)
	restarted := 0
	h.runtimeRestarter = runtimeRestarterFunc(func(context.Context, provider.CrewRef) (bool, error) {
		restarted++
		return true, nil
	})
	mustExec(t, h.db, `INSERT INTO workspaces(id,name,slug) VALUES('ws-other','Other','other')`)
	call := func(handle http.HandlerFunc, ws, crew string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/x", nil)
		req.SetPathValue("crewId", crew)
		rr := httptest.NewRecorder()
		handle(rr, withWorkspaceUser(req, "test-user-id", ws, "OWNER"))
		return rr
	}
	for name, handle := range map[string]http.HandlerFunc{
		"provision": h.ProvisionTrigger, "rebuild": h.ProvisionRebuild, "restart-agents": h.RestartCrewAgents,
	} {
		foreign, missing := call(handle, "ws-other", crewID), call(handle, "ws-other", "no-such-crew")
		if foreign.Code != http.StatusNotFound || foreign.Body.String() != missing.Body.String() {
			t.Errorf("%s of another workspace's crew: %d %s, a missing one: %d %s", name, foreign.Code, foreign.Body, missing.Code, missing.Body)
		}
	}
	h.mu.RLock()
	jobs := len(h.jobs)
	h.mu.RUnlock()
	if jobs != 0 || restarted != 0 {
		t.Fatalf("a refused request started %d builds and %d restarts", jobs, restarted)
	}
	if got := call(h.RestartCrewAgents, wsID, crewID); got.Code/100 != 2 || restarted != 1 {
		t.Fatalf("own crew: %d %s, restarts %d", got.Code, got.Body, restarted)
	}
	for name, handle := range map[string]http.HandlerFunc{"provision": h.ProvisionTrigger, "rebuild": h.ProvisionRebuild} {
		fresh, ws, crew := covProvRig(t, &covCommitClient{}, `{"image":"ubuntu:22.04"}`)
		handle = map[string]http.HandlerFunc{"provision": fresh.ProvisionTrigger, "rebuild": fresh.ProvisionRebuild}[name]
		if got := call(handle, ws, crew); got.Code != http.StatusAccepted {
			t.Errorf("own %s: %d %s", name, got.Code, got.Body)
		}
	}
}
