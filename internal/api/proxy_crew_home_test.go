package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCrewHomeFoldersCrossWorkspace(t *testing.T) {
	h, userID, _, crewID := newProxyHandlerWithCrewWorkspace(t, "/tmp/no-such-socket")
	request := httptest.NewRequest(http.MethodGet, "/home-folders", nil)
	request.SetPathValue("crewId", crewID)
	request = withWorkspaceUser(request, userID, "another-workspace", "OWNER")
	response := httptest.NewRecorder()
	h.CrewHomeFolders(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("got HTTP %d, want %d", response.Code, http.StatusNotFound)
	}
}
