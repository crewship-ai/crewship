package api

import (
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// The GridCraft path contract names exactly the tools the host accepts, and
// its writes are the tools the host gates as writes.
func TestGridCraftSheetPathMatchesTheHostTools(t *testing.T) {
	path := craftapps.SheetChatGridCraft
	for _, tool := range path.Tools {
		access := gridCraftMCPAccess(tool)
		if access == gridCraftMCPUnavailable {
			t.Errorf("%s is not a GridCraft tool", tool)
		}
		if (access == gridCraftMCPWrite) != slices.Contains(path.Writes, tool) {
			t.Errorf("%s: host write gate and contract disagree", tool)
		}
	}
	for _, tool := range append(append([]string{}, gridCraftMCPReadTools...), gridCraftMCPWriteTools...) {
		if !slices.Contains(path.Tools, tool) {
			t.Errorf("host serves %s, which the contract does not name", tool)
		}
	}
}
