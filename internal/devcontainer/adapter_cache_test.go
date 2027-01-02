package devcontainer

import (
	"testing"
)

func TestAdapterCachePolicy(t *testing.T) {
	// Change the catalogue between lookups, as an upgrade would. Never run
	// this test in parallel with another user of the catalogue.
	original := adapterCLIs
	t.Cleanup(func() { adapterCLIs = original })
	updated := append([]AdapterCLI(nil), original...)
	for i := range updated {
		if updated[i].Binary == "codex" {
			updated[i].Version += "-new"
		}
	}

	for _, tc := range []struct {
		name    string
		bins    []string
		changes bool
	}{
		{"empty", nil, false},
		{"claude", []string{"claude"}, false},
		{"codex", []string{"codex"}, true},
		{"mixed", []string{"codex", "claude"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Image: "debian:12"}
			lookup := func() string {
				t.Helper()
				b := &probingBuilder{recordingBuilder: recordingBuilder{available: true}, exists: true}
				p := NewBuildOnlyProvisioner(b, nil, testLogger())
				result, err := p.ProvisionByBuild(t.Context(), cfg.Image, cfg, "", WithRequiredBinaries(tc.bins))
				if err != nil {
					t.Fatal(err)
				}
				return result.ConfigHash
			}
			adapterCLIs = original
			before := lookup()
			adapterCLIs = updated
			after := lookup()
			if (before != after) != tc.changes {
				t.Fatalf("before %s after %s, expected change %t", before, after, tc.changes)
			}
			mock := &mockCommitClient{existingImages: []string{cacheImageTag(after)}}
			p := NewProvisioner(mock, nil, nil, testLogger())
			got, err := p.Provision(t.Context(), cfg.Image, cfg, "", WithRequiredBinaries(tc.bins))
			if err != nil {
				t.Fatal(err)
			}
			if got.ConfigHash != after || got.CachedImage != fixtureImageID || len(mock.createdContainers) != 0 {
				t.Fatal("commit path did not reuse the builder cache key")
			}
		})
	}
}

func TestAdapterCacheInputs(t *testing.T) {
	if requiredBinariesHashSalt([]string{"unknown", "claude"}) != requiredBinariesHashSalt([]string{"claude", "unknown"}) ||
		requiredBinariesHashSalt([]string{"unknown"}) == requiredBinariesHashSalt([]string{"other"}) {
		t.Fatal("required binary key must distinguish sets regardless of order")
	}
	cfg := &Config{Features: map[string]map[string]any{"ghcr.io/devcontainers-extra/features/claude-code:2": {"version": "1"}}}
	hash := func(pin string) string { return configHash("base", cfg, pin, "") }
	first := hash("")
	cfg.Features["ghcr.io/devcontainers-extra/features/claude-code:2"]["version"] = "2"
	if first == hash("") || hash(`{"tools":{"codex":"1"}}`) == hash(`{"tools":{"codex":"2"}}`) {
		t.Fatal("explicit pins must invalidate the cache even without active agents")
	}
}
