package backup

import (
	"path/filepath"
	"testing"
)

// A persona row keeps its PERSONA.md reference only when the path is the
// persona layout of a crew or agent the same dump carries for its own
// workspace. A bundle-chosen path to any other PERSONA.md is rewritten to the
// version store like every other row.
func TestRewriteMemoryVersionsPayloadRef_PersonaPathMustBeOwned(t *testing.T) {
	const ws = "ws_mine"
	base := filepath.FromSlash("/var/lib/crewship/output")
	persona := func(parts ...string) string {
		return filepath.Join(append([]string{base}, append(parts, ".memory", "PERSONA.md")...)...)
	}
	sha := func(c byte) string {
		b := make([]byte, 64)
		for i := range b {
			b[i] = c
		}
		return string(b)
	}
	cases := []struct {
		id, path string
		kept     bool
	}{
		{"own_agent", persona("crews", "c_mine", "agents", "writer"), true},
		{"own_shared", persona("crews", "c_mine", "shared"), true},
		{"own_solo", persona("solo", ws, "agents", "solo-one"), true},
		{"foreign_crew", persona("crews", "c_victim", "agents", "writer"), false},
		{"foreign_shared", persona("crews", "c_victim", "shared"), false},
		{"unknown_agent", persona("crews", "c_mine", "agents", "nobody"), false},
		{"foreign_solo", persona("solo", "ws_victim", "agents", "solo-one"), false},
		{"other_layout", filepath.FromSlash("/home/victim/.memory/PERSONA.md"), false},
	}
	var rows []map[string]any
	for i, c := range cases {
		rows = append(rows, map[string]any{
			"id": c.id, "workspace_id": ws, "tier": memoryVersionTierPersona,
			"sha256": sha("abcdef01"[i]), "path": c.path, "payload_ref": c.path,
		})
	}
	dump := &DBDump{WorkspaceID: ws, Tables: map[string][]map[string]any{
		"crews": {{"id": "c_mine", "workspace_id": ws, "slug": "mine"}},
		"agents": {
			{"id": "a_writer", "crew_id": "c_mine", "workspace_id": ws, "slug": "writer"},
			{"id": "a_solo", "crew_id": nil, "workspace_id": ws, "slug": "solo-one"},
		},
		"memory_versions": rows,
	}}
	blobRoot := filepath.FromSlash("/srv/target/versions")
	rewriteMemoryVersionsPayloadRef(dump, blobRoot)
	for i, c := range cases {
		got, _ := dump.Tables["memory_versions"][i]["payload_ref"].(string)
		s := sha("abcdef01"[i])
		want := filepath.Join(blobRoot, s[:2], s)
		if c.kept {
			want = c.path
		}
		if got != want {
			t.Errorf("%s: payload_ref = %q, want %q", c.id, got, want)
		}
	}
}
