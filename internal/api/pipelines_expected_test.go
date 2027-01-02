package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPipelineSave_Expected(t *testing.T) {
	h, userID, wsID, crewID := covPCHandler(t)
	save := func(role string, extra map[string]any) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/x", strings.NewReader(covPCSaveBody("exp", crewID, extra)))
		rr := httptest.NewRecorder()
		h.Save(rr, withWorkspaceUser(req, userID, wsID, role))
		return rr
	}
	stored := func() (name, hash string) {
		if err := h.db.QueryRow(`SELECT name, definition_hash FROM pipelines WHERE workspace_id = ? AND slug = 'exp'`, wsID).Scan(&name, &hash); err != nil {
			t.Fatal(err)
		}
		return
	}
	if rr := save("OWNER", nil); rr.Code != http.StatusCreated {
		t.Fatalf("seed: %d %s", rr.Code, rr.Body)
	}
	_, hash := stored()
	started := map[string]any{"name": "exp name", "description": "desc", "definition_hash": hash}

	// The CLI sends no expected and still overwrites.
	if rr := save("OWNER", map[string]any{"name": "Theirs"}); rr.Code != http.StatusCreated {
		t.Fatalf("save without expected: %d %s", rr.Code, rr.Body)
	}

	rr := save("OWNER", map[string]any{"name": "Mine", "expected": started})
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; %s", rr.Code, rr.Body)
	}
	var body struct {
		Code    string         `json:"code"`
		Current map[string]any `json:"current"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != "changed_elsewhere" || len(body.Current) != 1 || body.Current["name"] != "Theirs" {
		t.Errorf("answer = %s, want only the name", rr.Body)
	}
	if name, _ := stored(); name != "Theirs" {
		t.Errorf("a refused save wrote %q", name)
	}

	// Somebody who may not save learns nothing about the difference.
	for _, role := range []string{"MEMBER", "VIEWER"} {
		if rr := save(role, map[string]any{"name": "Mine", "expected": started}); rr.Code != http.StatusForbidden || strings.Contains(rr.Body.String(), "Theirs") {
			t.Errorf("%s: %d %s, want a plain 403", role, rr.Code, rr.Body)
		}
	}

	// A changed recipe is reported by its hash only.
	changed := json.RawMessage(strings.Replace(covPCDef("exp"), "{", `{"max_cost_usd": 3,`, 1))
	if rr := save("OWNER", map[string]any{"name": "Theirs", "definition": changed}); rr.Code != http.StatusCreated {
		t.Fatalf("change the recipe: %d %s", rr.Code, rr.Body)
	}
	other := json.RawMessage(strings.Replace(covPCDef("exp"), "{", `{"max_cost_usd": 4,`, 1))
	rr = save("OWNER", map[string]any{"name": "Theirs", "definition": other, "expected": started})
	if _, now := stored(); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), now) || strings.Contains(rr.Body.String(), "steps") {
		t.Errorf("changed recipe: %d %s, want 409 with the hash and no steps", rr.Code, rr.Body)
	}

	for name, expected := range map[string]any{"unknown field": map[string]any{"slug": "exp"}, "wrong type": map[string]any{"name": 1}, "not an object": "exp"} {
		if rr := save("OWNER", map[string]any{"expected": expected}); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, rr.Code)
		}
	}
	if rr := save("OWNER", map[string]any{"slug": "gone", "definition": json.RawMessage(covPCDef("gone")), "expected": started}); rr.Code != http.StatusNotFound {
		t.Errorf("missing routine: %d %s, want 404", rr.Code, rr.Body)
	}
}

// The agent's own save goes through InternalSave, which has no expected.
func TestPipelineInternalSave_IgnoresExpected(t *testing.T) {
	h, _, wsID, crewID := covPCHandler(t)
	h.SetSaveTokenSecret([]byte(testSaveTokenSecret1371))
	def := covPCDef("agent-exp")
	for _, name := range []string{"First", "Second"} {
		body, _ := json.Marshal(map[string]any{
			"workspace_id": wsID, "slug": "agent-exp", "name": name, "author_crew_id": crewID, "definition": json.RawMessage(def),
			"save_token": signInternalSaveTokenForTest([]byte(testSaveTokenSecret1371), wsID, crewID, def),
			"expected":   map[string]any{"name": "something else"},
		})
		req := httptest.NewRequest("POST", "/x", strings.NewReader(string(body))).WithContext(crewBoundCtx1222(wsID, crewID))
		rr := httptest.NewRecorder()
		h.InternalSave(rr, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", name, rr.Code, rr.Body)
		}
	}
}
