package server

import (
	"os"
	"strings"
	"testing"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

func sheetModuleDirs(t *testing.T, root string) int {
	t.Helper()
	list, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

func moduleProfile() goapi.CraftNativeDocumentProfile {
	return goapi.CraftNativeDocumentProfile{Application: "gridcraft", CLISHA256: strings.Repeat("a", 64),
		EngineModule: &goapi.EngineModuleSource{Load: func() ([]byte, error) { return []byte("module"), nil }}}
}

// The server closes the Sheet sessions before its last requests end. One of
// them must not write the module again, for people's sheets or a recalculation.
func TestClosedSheetSessionsWriteNoModule(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	s, p := &sheetSessions{}, moduleProfile()
	if s.manager(p) == nil || s.recalculationManager(p) == nil || sheetModuleDirs(t, root) != 2 {
		t.Fatalf("%d module directories, want 2", sheetModuleDirs(t, root))
	}
	s.Close()
	if s.manager(p) != nil || s.recalculationManager(p) != nil {
		t.Error("a closed set of sessions made another one")
	}
	if n := sheetModuleDirs(t, root); n != 0 {
		t.Errorf("%d module directories left after Close", n)
	}
}

// A crash leaves the sessions' modules; the next start knows them by name.
func TestStartRemovesSheetSessionModules(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	s, p := &sheetSessions{}, moduleProfile()
	t.Cleanup(s.Close)
	if s.manager(p) == nil || s.recalculationManager(p) == nil {
		t.Fatal("no sessions")
	}
	found, err := craftengine.FindLeftovers(root)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := found.Remove(t.Context()); n != 2 || err != nil || sheetModuleDirs(t, root) != 0 {
		t.Fatalf("removed %d, %v; %d left", n, err, sheetModuleDirs(t, root))
	}
}
