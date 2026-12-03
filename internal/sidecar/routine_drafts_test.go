package sidecar

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRoutinesMCPDraftInjectsIdentityAndNeverPublishes(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/v1/internal/pipelines/drafts/save" {
			t.Errorf("unexpected execution/publication path %s", r.URL.Path)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if strings.Contains(string(raw), `\u0026`) {
			t.Error("IPC changed draft definition bytes")
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
			return
		}
		if body["workspace_id"] != "ws" || body["author_crew_id"] != "crew" || body["author_agent_id"] != "agent" {
			t.Error("forged identity", body)
		}
		draft, ok := body["draft"].(map[string]any)
		if !ok {
			t.Error("missing draft envelope")
			return
		}
		if draft["revision"] != float64(5) || draft["id"] != "draft1" {
			t.Error("lost CAS", draft)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"draft":{"id":"draft1","revision":6},"editor_url":"/routines?draft=demo&draft_id=draft1","published":false}`))
	}))
	defer upstream.Close()
	s := newRoutineMCPTestServer(t, &IPCConfig{BaseURL: upstream.URL, Token: "test", WorkspaceID: "ws", CrewID: "crew", AgentID: "agent"})
	req := httptest.NewRequest("POST", "/mcp/routines", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save_routine_draft","arguments":{"slug":"demo","workspace_id":"forged","author_crew_id":"forged","draft":{"id":"draft1","slug":"demo","revision":5,"document":{"slug":"demo","definition":{"description":"Sales & Ops <review>"}}}}}}`))
	req.Host = "127.0.0.1:9119"
	w := httptest.NewRecorder()
	s.handleRoutinesMCP(w, req)
	if w.Code != 200 || calls != 1 || !strings.Contains(w.Body.String(), "editor_url") {
		t.Fatalf("response %d %s calls=%d", w.Code, w.Body, calls)
	}
}

// The save schema says what the server requires inside draft.document, with an
// example the server accepts, so a model's first save does not guess.
func TestRoutinesMCPSaveDraftSchemaRequiresSlugAndDefinition(t *testing.T) {
	var schema struct {
		Properties struct {
			Draft struct {
				Properties struct {
					Document struct {
						Description string   `json:"description"`
						Required    []string `json:"required"`
					} `json:"document"`
				} `json:"properties"`
			} `json:"draft"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(routineMCPSaveDraftSchema, &schema); err != nil {
		t.Fatal(err)
	}
	document := schema.Properties.Draft.Properties.Document
	if strings.Join(document.Required, ",") != "slug,definition" {
		t.Fatalf("document.required = %v", document.Required)
	}
	_, raw, ok := strings.Cut(document.Description, "Example: ")
	if !ok {
		t.Fatal("no example in the document description")
	}
	var example struct {
		Slug       string `json:"slug"`
		Definition struct {
			Name  string            `json:"name"`
			Steps []json.RawMessage `json:"steps"`
		} `json:"definition"`
		Trigger struct {
			Kind string `json:"kind"`
			Cron string `json:"cron"`
		} `json:"trigger"`
	}
	if err := json.Unmarshal([]byte(raw), &example); err != nil {
		t.Fatalf("example is not JSON: %v", err)
	}
	if example.Slug == "" || example.Definition.Name != example.Slug || len(example.Definition.Steps) == 0 || example.Trigger.Kind != "schedule" || example.Trigger.Cron != "0 8 * * 1" {
		t.Fatalf("example %+v", example)
	}
	for _, tool := range routineMCPTools {
		if tool.Name == "get_routine_draft" && !strings.Contains(tool.Description, "skeleton") {
			t.Fatal("get_routine_draft does not say how a new routine starts")
		}
		if tool.Name == "save_routine_draft" && !strings.Contains(tool.Description, "draft.document must contain slug") {
			t.Fatal("save_routine_draft does not name the required fields")
		}
	}
}
