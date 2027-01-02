package sidecar

import (
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// The Sheet path contract names exactly the tools these catalogs serve, so
// a text checked against it cannot point at a tool the run lacks.
func TestSheetPathCatalogsMatchTheSidecar(t *testing.T) {
	var chat []string
	for _, tool := range craftSheetMCPCatalog() {
		chat = append(chat, tool.Name)
	}
	if !slices.Equal(chat, craftapps.SheetChatCraftTools.Tools) {
		t.Errorf("craft_sheet catalog %v, contract %v", chat, craftapps.SheetChatCraftTools.Tools)
	}
	var native []string
	for _, op := range nativeCraftOperations {
		native = append(native, "craft_"+op)
	}
	for _, path := range []craftapps.SheetPath{craftapps.SheetNativeApply, craftapps.SheetNativePropose} {
		if !slices.Equal(native, path.Tools) {
			t.Errorf("crewship-craft catalog %v, %s contract %v", native, path.Name, path.Tools)
		}
	}
}
