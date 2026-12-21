package chatbridge

import (
	"encoding/json"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// The chat path carries the workspace flag next to the privileged request, so
// the provider can refuse a privileged start the workspace no longer allows.
func TestCrewRuntimeConfig_CarriesWorkspacePrivilegedFlag(t *testing.T) {
	reqs := devcontainer.MergeConfigSecurity(nil, `{"image":"x","privileged":true}`)
	for _, allowed := range []bool{false, true} {
		info := &ChatInfo{CrewID: "crew-a", CachedRequirements: reqs, PrivilegedAllowed: allowed}
		cfg, err := info.CrewRuntimeConfig(1024, 1)
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.Privileged || cfg.PrivilegedAllowed != allowed {
			t.Fatalf("Privileged=%v PrivilegedAllowed=%v, want true/%v", cfg.Privileged, cfg.PrivilegedAllowed, allowed)
		}
	}
}

// The internal resolve endpoint names the flag workspace_allows_privileged.
func TestResolvedChatDataReadsWorkspacePrivilegedFlag(t *testing.T) {
	var data chatResolveResponse
	if err := json.Unmarshal([]byte(`{"workspace_allows_privileged":true}`), &data); err != nil {
		t.Fatal(err)
	}
	if !data.PrivilegedAllowed {
		t.Fatal("workspace_allows_privileged was not read")
	}
}
