package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// A routine slug is unique in the workspace, so an agent's save by slug could
// land on a routine another crew owns. The draft route refuses that; a direct
// save has to refuse it as well.
func TestPipelineInternalSave_OtherCrewsRoutineRefused(t *testing.T) {
	h, wsID, crewID := buildInternalSaveHandler1371(t)
	other := seedCrewRow(t, h.db, "c-save-other", wsID, "Other", "other")
	seedAgentRow(t, h.db, "a-save-other", wsID, other, "Lead", "other_lead", "LEAD")
	save := func(crew, slug, def string) *httptest.ResponseRecorder {
		t.Helper()
		token := signInternalSaveTokenForTest([]byte(testSaveTokenSecret1371), wsID, crew, def)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/pipelines/save", bytes.NewBufferString(
			`{"workspace_id":"`+wsID+`","slug":"`+slug+`","name":"R","save_token":"`+token+`","definition":`+def+`}`))
		rr := httptest.NewRecorder()
		h.InternalSave(rr, req.WithContext(crewBoundCtx1186(wsID, crew)))
		return rr
	}
	if rr := save(crewID, "my-pipe", def1371); rr.Code != http.StatusCreated {
		t.Fatalf("first save = %d %s", rr.Code, rr.Body.String())
	}
	changed := `{"name":"my-pipe","steps":[{"id":"a","type":"agent_run","agent_slug":"other_lead","prompt":"changed"}]}`
	if rr := save(other, "my-pipe", changed); rr.Code != http.StatusForbidden {
		t.Errorf("save over another crew's routine = %d %s, want 403", rr.Code, rr.Body.String())
	}
	p, err := h.store.GetBySlug(t.Context(), wsID, "my-pipe")
	if err != nil {
		t.Fatal(err)
	}
	if p.AuthorCrewID != crewID || p.DefinitionHash != pipeline.DefinitionHash([]byte(def1371)) {
		t.Errorf("routine changed hands: author crew %q", p.AuthorCrewID)
	}
	if rr := save(crewID, "my-pipe", strings.Replace(def1371, `"hi"`, `"hello"`, 1)); rr.Code != http.StatusCreated {
		t.Errorf("owner re-save = %d %s", rr.Code, rr.Body.String())
	}
	if rr := save(other, "other-pipe", changed); rr.Code != http.StatusCreated {
		t.Errorf("own routine = %d %s", rr.Code, rr.Body.String())
	}
}
