package server

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/craftassets"
)

func TestCraftRealtimeChatSheetRequiresTheExactEditorAndEngine(t *testing.T) {
	pilot := craftassets.Component{
		Application: "gridcraft", DocumentFormat: craftassets.DocumentFormatWorkbook,
		Engine: craftassets.File{SHA256: "ed771109af7ca790dbbeaa68d3e229e8c4555be0e812273f9729f58c3b4b7961"},
		Editor: craftassets.Editor{Digest: "9e7330f0e10aacc365eb89826981faa1fb224a2e0b01b20561354df4df989c1c"},
	}
	if !craftRealtimeChatSheetPin(pilot) {
		t.Fatal("the verified GridCraft pair should be admitted")
	}
	otherEngine, otherEditor, previous, native := pilot, pilot, pilot, pilot
	otherEngine.Engine.SHA256 = "9bdfd31575304e0ce9aac2c809449ed755621bea109cf155f526741d6d240f3b"
	otherEditor.Editor.Digest = "ed76427dd789894bd7401094508edd5bfbe33dd17c12596b7f6df69f5ccae5d2"
	previous.Engine, previous.Editor = otherEngine.Engine, otherEditor.Editor
	native.DocumentFormat = ""
	for name, component := range map[string]craftassets.Component{
		"previous engine with current editor": otherEngine,
		"current engine with previous editor": otherEditor,
		"previous pair serves preview only":   previous,
		"native document format":              native,
	} {
		t.Run(name, func(t *testing.T) {
			if craftRealtimeChatSheetPin(component) {
				t.Fatal("an unmatched package was admitted to realtime editing")
			}
		})
	}
}
