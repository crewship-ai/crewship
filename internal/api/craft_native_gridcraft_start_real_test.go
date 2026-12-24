//go:build (linux || darwin) && real_gridcraft_engine

package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetedit"
)

// craft_documents gives the agent what its change needs, so that it does not
// look for a tool for each step.
func TestCraftDocumentsStartsAWorkbookMadeHere(t *testing.T) {
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("missing test engine")
	}
	digest := sha256.Sum256(module)
	var plainBudget, structuralBudget craftsession.WorkerBudget
	manager := func(launch craftsession.Launcher, budget *craftsession.WorkerBudget, structural bool) *craftsession.Manager {
		m := craftsession.NewManager(craftsession.Config{Launch: launch, HostedGridcraft: true, HostedGridcraftStructural: structural, WorkerBudget: budget})
		t.Cleanup(m.Close)
		return m
	}
	launch := craftsession.ExecLauncher("gridcraft", path, hex.EncodeToString(digest[:]), 1024)
	plain, structural := manager(launch, &plainBudget, false), manager(launch, &structuralBudget, true)

	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	uploaded, err := (&oneCellEngine{value: "1"}).Run(t.Context(), blank, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string][]byte{"made here": blank, "uploaded": uploaded} {
		s := newSheetITScenarioWithWorkbook(t, file, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
		c := &s.m.config
		c.GridCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return plain }
		c.GridCraftMCPStructural = func(CraftNativeDocumentProfile) *craftsession.Manager { return structural }
		c.GridCraftMCPPilot = func(context.Context, string, string) bool { return true }
		c.GridCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return true }
		c.SheetEdit = func(CraftNativeDocumentProfile) sheetedit.Engine { return &oneCellEngine{} }
		a := s.f.a
		mustExec(t, s.f.rig.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('start-1','ff_craft_agent_tools_gridcraft',?,1),('start-2','ff_craft_agent_tools_gridcraft_structural',?,1)`, a.WorkspaceID, a.WorkspaceID)
		s.humanSession()
		s.send("Raise the prices", true)
		loadGridCraftTools(t, s.m)
		master := s.f.pages.artifactMasterToken
		runKey := internaltoken.DeriveAgentRunKey(master, a.WorkspaceID, a.CrewID)
		ask := func(body string) string {
			t.Helper()
			req := httptest.NewRequest("POST", "/", strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:1"
			req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(master, a.WorkspaceID, a.CrewID))
			req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(runKey, a.WorkspaceID, a.AgentID, s.resolver.runID))
			rec := httptest.NewRecorder()
			s.resolver.internal.requireInternal(withHostChatOrigin(http.HandlerFunc(s.m.craftAgentTools))).ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: HTTP %d %s", name, rec.Code, rec.Body)
			}
			return rec.Body.String()
		}
		var documents struct {
			Documents []struct {
				Start *struct {
					Document json.RawMessage
					Tools    []string
					Schemas  map[string]json.RawMessage
				}
			}
		}
		raw := ask(`{"op":"documents"}`)
		if json.Unmarshal([]byte(raw), &documents) != nil || len(documents.Documents) != 1 {
			t.Fatalf("%s: %s", name, raw)
		}
		start := documents.Documents[0].Start
		chart := ask(`{"op":"tools","query":"chart"}`)
		first := strings.Index(chart, `"name":"edit_workbook"`)
		// The first read already says how to make the change, and with what.
		type read struct {
			Status string
			Next   *struct {
				Hint    string
				Schemas map[string]json.RawMessage
			}
		}
		var whole, part read
		said := ask(`{"op":"call","tool":"inspect_workbook"}`)
		if json.Unmarshal([]byte(said), &whole) != nil || json.Unmarshal([]byte(ask(`{"op":"call","tool":"read_range","params":{"range":"A1:B2"}}`)), &part) != nil || whole.Status != "read" || part.Status != "read" {
			t.Fatalf("%s: %s", name, said)
		}
		write := ask(`{"op":"tools","tool":"write_range"}`)
		if made := name == "made here"; whole.Next == nil || part.Next == nil || part.Next.Schemas != nil || !strings.Contains(part.Next.Hint, "edit_workbook") ||
			made != strings.Contains(string(whole.Next.Schemas["edit_workbook"]), `"charts"`) || !strings.Contains(string(whole.Next.Schemas["edit_workbook"]), `"formats"`) || made != strings.Contains(write, "edit_workbook") {
			t.Errorf("%s: %s %+v %s", name, said, part, write)
		}
		t.Logf("%s: the first read answers with %d bytes", name, len(said))
		if name == "uploaded" {
			if start != nil || first >= 0 || !strings.Contains(chart, `"name":"insert_chart"`) {
				t.Errorf("%s: %s %s", name, raw, chart)
			}
			continue
		}
		if start == nil || len(start.Schemas["edit_workbook"]) == 0 || len(start.Document) == 0 {
			t.Fatalf("%s: %s", name, raw)
		}
		t.Logf("craft_documents answers with %d bytes", len(raw))
		if first < 0 || first != strings.Index(chart, `"name":"`) || strings.Contains(chart, "insert_chart") {
			t.Errorf("%s: %s", name, chart)
		}
	}
}
