//go:build (linux || darwin) && real_gridcraft_engine

package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

func TestHostedGridcraftWritesNumericInputsToExistingRow(t *testing.T) {
	base := realSheetTestNamedWorkbook(t, "Data", sitCells{"A1": "existing cell"})
	const sheet = "xl/worksheets/sheet1.xml"
	const rowHeader = `<row r="1" ht="26.25">`
	xml := strings.Replace(string(sitParts(t, base)[sheet]), `<row r="1">`, rowHeader, 1)
	if !strings.Contains(xml, rowHeader) {
		t.Fatal("the workbook fixture needs a saved automatic row height")
	}
	base = workbookEdited(t, base, "", map[string]string{sheet: xml})
	candidate := writeGridCraftNumericBlankRange(t, base)
	if !bytes.Contains(sitParts(t, candidate)[sheet], []byte(rowHeader)) {
		t.Fatal("numeric inputs changed the saved row metadata")
	}
}

func writeGridCraftNumericBlankRange(t *testing.T, book []byte) []byte {
	t.Helper()
	engine := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(engine)
	if err != nil {
		t.Fatal("could not read test engine")
	}
	digest := sha256.Sum256(module)
	pin := hex.EncodeToString(digest[:])
	manager := craftsession.NewManager(craftsession.Config{
		Launch: craftsession.ExecLauncher("gridcraft", engine, pin, 4096), HostedGridcraft: true, MaxSessions: 1,
	})
	t.Cleanup(manager.Close)
	key := craftsession.HostedWorkbookKey{WorkspaceID: "test", PageID: "synthetic", Version: 1, EnginePin: pin}
	ctx := t.Context()
	session, closeSession, err := manager.OpenHostedWrite(ctx, key, func() ([]byte, error) { return book, nil })
	if err != nil {
		t.Fatalf("could not open workbook (%s)", craftsession.Code(err))
	}
	defer closeSession()
	const target = `"'Data'!B1:C1"`
	ops := json.RawMessage(`[{"command":"range.setValues","params":{"range":` + target + `}}]`)
	profile := CraftNativeDocumentProfile{Application: "gridcraft"}
	before, ok := craftUndoReadValues(ctx, (gridCraftMCPUndoReader{session}).inspect, profile, book, ops, true)
	if !ok || len(before) != 1 || len(before[0]) != 1 || len(before[0][0]) != 2 ||
		!craftUndoSameInput(before[0][0][0], nil) || !craftUndoSameInput(before[0][0][1], nil) {
		t.Fatal("expected both target cells to be empty")
	}
	call := gridCraftMCPToolCall{Name: "write_range", Arguments: json.RawMessage(`{"range":"Data!B1:C1","values":[[101,202]]}`)}
	plan, err := gridCraftMCPPlan(ctx, session, call)
	if err != nil {
		t.Fatalf("could not plan write (%s)", craftsession.Code(err))
	}
	candidate, err := gridCraftMCPApplyPlan(ctx, session, closeSession, book, call, plan, nil, nil)
	if err != nil {
		var loss *craftsession.FidelityLossError
		if errors.As(err, &loss) {
			t.Fatalf("blank write fidelity refusal: %+v", loss.Parts)
		}
		t.Fatalf("blank write failed (%s)", craftsession.Code(err))
	}
	key.Version++
	reopened, release, err := manager.AcquireHostedReader(ctx, key, func() ([]byte, error) { return candidate, nil })
	if err != nil {
		t.Fatalf("could not reopen candidate (%s)", craftsession.Code(err))
	}
	defer release()
	result, ok := craftUndoReadValues(ctx, (gridCraftMCPUndoReader{reopened}).inspect, profile, candidate, ops, true)
	if !ok || len(result) != 1 || len(result[0]) != 1 || len(result[0][0]) != 2 ||
		result[0][0][0] != float64(101) || result[0][0][1] != float64(202) {
		t.Fatal("reopened workbook did not contain both numeric inputs")
	}
	return candidate
}
