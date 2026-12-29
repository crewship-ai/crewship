package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/sheetedit"
)

// write_range sends a sort to edit_workbook only where craft_tools offers that
// tool to the run for that workbook, the same on both routes.
func TestWriteRangeNamesTheSortOnlyWhereItIsOffered(t *testing.T) {
	const tools, structural = "ff_craft_agent_tools_gridcraft", "ff_craft_agent_tools_gridcraft_structural"
	for _, tc := range []struct {
		name, file string
		flags      []string
		noEditor   bool
		want       bool
	}{
		{name: "offered", file: "Budget.xlsx", flags: []string{tools, structural}, want: true},
		{name: "a workbook with macros", file: "Budget.XLSM", flags: []string{tools, structural}},
		{name: "structural tools off", file: "Budget.xlsx", flags: []string{tools}},
		{name: "craft_tools off", file: "Budget.xlsx", flags: []string{structural}},
		{name: "a server without the editor", file: "Budget.xlsx", flags: []string{tools, structural}, noEditor: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newToolListRig(t)
			a, c := r.f.a, &r.m.config
			c.GridCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return true }
			c.GridCraftMCPStructural = func(CraftNativeDocumentProfile) *craftsession.Manager { return nil }
			if !tc.noEditor {
				c.SheetEdit = func(CraftNativeDocumentProfile) sheetedit.Engine { return &oneCellEngine{} }
			}
			mustExec(t, r.f.rig.db, `UPDATE pages SET name=? WHERE id='sheet-own'`, tc.file)
			for _, flag := range []string{tools, structural} {
				mustExec(t, r.f.rig.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES(?,?,?,?)`, "sort-"+flag, flag, a.WorkspaceID, slices.Contains(tc.flags, flag))
			}
			r.engine.release()
			r.m.preloadGridCraftTools()
			r.ready()

			_, header, err := r.post("initialize", struct{}{})
			if r.session = header.Get("Mcp-Session-Id"); err != nil || r.session == "" {
				t.Fatalf("no session to write in: %v", err)
			}
			listed := r.list("tools/list")
			if !strings.Contains(listed, `"write_range"`) || strings.Contains(listed, "Never sort rows") != tc.want {
				t.Errorf("tools/list, want the note %t: %s", tc.want, listed)
			}

			master := r.f.pages.artifactMasterToken
			runKey := internaltoken.DeriveAgentRunKey(master, a.WorkspaceID, a.CrewID)
			ask := func(tool string) string {
				req := httptest.NewRequest("POST", "/", strings.NewReader(`{"op":"tools","tool":"`+tool+`"}`))
				req.RemoteAddr = "127.0.0.1:1"
				req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(master, a.WorkspaceID, a.CrewID))
				req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(runKey, a.WorkspaceID, a.AgentID, r.resolver.runID))
				rec := httptest.NewRecorder()
				r.resolver.internal.requireInternal(withHostChatOrigin(http.HandlerFunc(r.m.craftAgentTools))).ServeHTTP(rec, req)
				return rec.Body.String()
			}
			got := ask("write_range")
			if offers := tc.name != "craft_tools off"; strings.Contains(got, `"input_schema"`) != offers || strings.Contains(got, "Never sort rows") != tc.want {
				t.Errorf("craft_tools write_range, want the note %t: %s", tc.want, got)
			}
			// The note and the offer agree.
			if edit := ask("edit_workbook"); strings.Contains(edit, `"input_schema"`) != tc.want {
				t.Errorf("edit_workbook offered, want %t: %s", tc.want, edit)
			}
		})
	}
}
