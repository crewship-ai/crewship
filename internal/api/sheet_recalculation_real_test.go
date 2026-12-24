//go:build (linux || darwin) && real_gridcraft_engine

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// A script-made workbook holds zeros or nothing where its results belong. The
// real engine fills them in, then an agent changes one input through its write
// tool. The saved file must hold the new total.
func TestHostedGridcraftAgentSaveAfterRecalculation(t *testing.T) {
	for name, stored := range map[string]string{"zeros": "<v>0</v>", "no results": ""} {
		t.Run(name, func(t *testing.T) { exerciseAgentSaveAfterRecalculation(t, stored) })
	}
}

func exerciseAgentSaveAfterRecalculation(t *testing.T, stored string) {
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("real GridCraft module at GRIDCRAFT_ENGINE_WASM: %v", err)
	}
	sum := sha256.Sum256(module)
	digest := hex.EncodeToString(sum[:])

	var sheet strings.Builder
	sheet.WriteString(`<worksheet xmlns="` + craftSpreadsheetNS + `"><sheetData>`)
	for i, deal := range []struct{ value, chance string }{{"1110000", "0.6"}, {"850000", "0.4"}, {"420000", "0.2"}, {"1600000", "1"}, {"2300000", "0.5"}, {"980000", "0.35"}} {
		fmt.Fprintf(&sheet, `<row r="%[1]d"><c r="D%[1]d"><v>%[2]s</v></c><c r="E%[1]d"><v>%[3]s</v></c><c r="F%[1]d"><f>D%[1]d*E%[1]d</f>%[4]s</c></row>`, i+5, deal.value, deal.chance, stored)
	}
	sheet.WriteString(`<row r="12"><c r="F12"><f>SUM(F5:F10)</f>` + stored + `</c></row></sheetData></worksheet>`)
	base := realSheetTestNamedWorkbook(t, "Pipeline", sitCells{"A1": "1"})
	book := strings.Replace(string(sitParts(t, base)["xl/workbook.xml"]), "</sheets>", `</sheets><calcPr fullCalcOnLoad="1"/>`, 1)
	s := newSheetITScenarioWithWorkbook(t, workbookEdited(t, base, "", map[string]string{
		"xl/worksheets/sheet1.xml": sheet.String(),
		"xl/workbook.xml":          book,
	}), "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	total := func(version int64, want float64) {
		t.Helper()
		part := string(sitParts(t, s.stored(version))["xl/worksheets/sheet1.xml"])
		_, cell, _ := strings.Cut(part, `r="F12"`)
		cell, _, _ = strings.Cut(cell, "</c>")
		_, value, _ := strings.Cut(cell, "<v>")
		value, _, _ = strings.Cut(value, "</v>")
		if got, err := strconv.ParseFloat(value, 64); err != nil || math.Abs(got-want) > 1e-6 || !strings.Contains(cell, "SUM(F5:F10)") {
			t.Fatalf("version %d, F12 %q; want %.0f", version, cell, want)
		}
	}

	calculator := craftsession.NewManager(craftsession.Config{Launch: craftsession.ExecLauncher("gridcraft", path, digest, 2048), MaxSessions: 1})
	defer calculator.Close()
	d := s.m.documents
	d.profiles["gridcraft"] = CraftNativeDocumentProfile{Application: "gridcraft", Workbook: true}
	p := newSheetRecalculations(d, s.f.rig.db, newTestLogger(), func(ctx context.Context, _ CraftNativeDocumentProfile, file []byte, report sheetresults.Report) ([]byte, sheetresults.Written, error) {
		return calculator.Recalculate(ctx, file, report, CraftFormulaComputed, CraftFormulaKnown, CraftFunctionUnsure)
	})
	d.recalculations, s.m.human.recalculations = p, p
	scope := mooring.EditLeaseScope{WorkspaceID: s.f.a.WorkspaceID, ArtifactID: "sheet-own"}
	if err := p.admit(t.Context(), scope); err != nil {
		t.Fatal(err)
	}
	if err := p.drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.head() != 2 {
		var state, reason string
		_ = s.f.rig.db.QueryRow(`SELECT state,reason FROM sheet_recalculations WHERE page_id='sheet-own'`).Scan(&state, &reason)
		t.Fatalf("head %d after the calculation, %s %q", s.head(), state, reason)
	}
	total(2, 4183000)

	hosted := craftsession.NewManager(craftsession.Config{Launch: craftsession.ExecLauncher("gridcraft", path, digest, 1024), HostedGridcraft: true})
	defer hosted.Close()
	s.m.human.apps = newCraftAppsGate(&craftapps.Policy{Locked: map[string]bool{craftapps.Agents: true}}, s.f.rig.db)
	if _, _, err := s.m.human.apps.policy.Set(t.Context(), s.f.rig.db, craftapps.Sheet, craftapps.Enabled, "test-admin", 0); err != nil {
		t.Fatal(err)
	}
	s.m.config.GridCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return hosted }
	s.m.config.GridCraftMCPPilot = func(context.Context, string, string) bool { return true }
	s.m.config.GridCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return true }
	const route = "/api/v1/internal/craft-native/gridcraft-mcp"
	s.host.Config.Handler.(*Router).mux.Handle("POST "+route, s.resolver.internal.requireInternal(withHostChatOrigin(http.HandlerFunc(s.m.gridCraftMCP))))
	s.send("Change the first deal to 800000", true)

	a := s.f.a
	master := s.f.pages.artifactMasterToken
	runKey := internaltoken.DeriveAgentRunKey(master, a.WorkspaceID, a.CrewID)
	var session string
	call := func(id int, method string, params any) []string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.host.URL+route, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(master, a.WorkspaceID, a.CrewID))
		req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(runKey, a.WorkspaceID, a.AgentID, s.resolver.runID))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Session-Id", session)
		reply, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer reply.Body.Close()
		var answer struct {
			Error  json.RawMessage
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.NewDecoder(reply.Body).Decode(&answer); err != nil || reply.StatusCode != http.StatusOK || answer.Error != nil || answer.Result.IsError {
			t.Fatalf("%s: HTTP %d %+v %v", method, reply.StatusCode, answer, err)
		}
		if method == "initialize" {
			session = reply.Header.Get("Mcp-Session-Id")
		}
		var texts []string
		for _, part := range answer.Result.Content {
			texts = append(texts, part.Text)
		}
		return texts
	}
	loadGridCraftTools(t, s.m)
	call(1, "initialize", struct{}{})
	read := call(2, "tools/call", map[string]any{"name": "read_range", "arguments": map[string]any{"range": "Pipeline!D5:F12"}})
	if !strings.Contains(read[0], "4183000") {
		t.Fatalf("the agent reads %s", read[0])
	}
	_, receipt, _ := strings.Cut(read[len(read)-1], "read_receipt for this workbook revision: ")
	wrote := call(3, "tools/call", map[string]any{"name": "set_cell", "arguments": map[string]any{"cell": "Pipeline!D5", "input": "800000", "read_receipt": receipt}})
	if s.head() != 3 {
		t.Fatalf("head %d after the agent's save: %v", s.head(), wrote)
	}
	total(3, 3997000)
}
