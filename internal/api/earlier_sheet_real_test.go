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
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/sheetedit"
)

// The same for a Sheet, with the real engine and through the server's own door.
func TestHostedGridcraftLaterMessageChangesAnEarlierSheet(t *testing.T) {
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("missing test engine")
	}
	digest := sha256.Sum256(module)
	launch := craftsession.ExecLauncher("gridcraft", path, hex.EncodeToString(digest[:]), 1024)
	manager := func(structural bool) *craftsession.Manager {
		m := craftsession.NewManager(craftsession.Config{Launch: launch, HostedGridcraft: true, HostedGridcraftStructural: structural, WorkerBudget: &craftsession.WorkerBudget{}})
		t.Cleanup(m.Close)
		return m
	}
	plain, structural := manager(false), manager(true)
	for name, tc := range laterMessages {
		t.Run(name, func(t *testing.T) {
			r, page := tc.start(t, "sheet", func(r *craftCreateRig) {
				c := &r.m.config
				c.GridCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return plain }
				c.GridCraftMCPStructural = func(CraftNativeDocumentProfile) *craftsession.Manager { return structural }
				c.GridCraftMCPPilot = func(context.Context, string, string) bool { return true }
				c.GridCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return true }
				c.SheetEdit = func(CraftNativeDocumentProfile) sheetedit.Engine { return &oneCellEngine{} }
				mustExec(t, r.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('later-1','ff_craft_agent_tools_gridcraft',?,1),('later-2','ff_craft_agent_tools_gridcraft_structural',?,1)`, r.a.WorkspaceID, r.a.WorkspaceID)
				loadGridCraftTools(t, r.m)
			})
			host := NewInternalHandler(r.db, r.f.pages.artifactMasterToken, newTestLogger())
			ask := func(body map[string]any) string {
				t.Helper()
				raw, _ := json.Marshal(body)
				req := httptest.NewRequest("POST", "/", strings.NewReader(string(raw)))
				req.RemoteAddr = "127.0.0.1:1"
				master := r.f.pages.artifactMasterToken
				req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(master, r.a.WorkspaceID, r.a.CrewID))
				req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(master, r.a.WorkspaceID, r.a.CrewID), r.a.WorkspaceID, r.a.AgentID, "later-run"))
				w := httptest.NewRecorder()
				host.requireInternal(withHostChatOrigin(http.HandlerFunc(r.m.craftAgentTools))).ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", raw, w.Code, w.Body)
				}
				return w.Body.String()
			}
			if tc.ends > 0 {
				// Bound to the run while the access token is good, used after it.
				ask(map[string]any{"op": "tools", "doc": page})
				tc.outlive(t, r)
			}
			if said := ask(map[string]any{"op": "documents"}); !strings.Contains(said, `"format":"xlsx"`) {
				t.Errorf("documents: %s", said)
			}
			ask(map[string]any{"op": "tools", "doc": page})
			said := ask(map[string]any{"op": "call", "doc": page, "tool": "write_range", "params": map[string]any{"range": "A1:B1", "values": [][]any{{"Item", 7}}}, "base_version": 1, "request_id": "later"})
			if n := r.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, page); n != 2 {
				t.Fatalf("version %d, want 2: %s", n, said)
			}
		})
	}
}
