package manifest

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestLoadRefusesUnknownFields(t *testing.T) {
	for _, tc := range []struct {
		name, doc string
		want      []string
	}{
		{"nested bundle", `apiVersion: crewship/v1
kind: Crew
metadata: {name: QA, slug: qa}
spec:
  agents:
    - slug: lead
      name: Lead
      system_prompt: Be brief.
`, []string{`document 1 (Crew "qa"), line 8`, `"spec.agents[0].system_prompt"`, `did you mean "prompt"?`}},
		{"top-level kind in a second document", `apiVersion: crewship/v1
kind: Label
metadata: {name: Bug, slug: bug}
spec: {color: "#ff0000"}
---
apiVersion: crewship/v1
kind: Agent
metadata: {name: Lead, slug: lead}
spec:
  crew_slug: qa
  tool_profil: CODING
  zzzzzzzz: 1
`, []string{`document 2 (Agent "lead"), line 11`, `"spec.tool_profil"`, `did you mean "tool_profile"?`, `line 12: unknown field "spec.zzzzzzzz"`}},
		{"workspace bundle", `apiVersion: crewship/v1
kind: Workspace
metadata: {name: W, slug: w}
spec:
  crew: []
`, []string{`document 1 (Workspace "w"), line 5`, `did you mean "crews"?`}},
		{"JSON", `{"apiVersion":"crewship/v1","kind":"Label","metadata":{"name":"Bug","slug":"bug"},
"spec":{"colour":"#ff0000"}}`, []string{`document 1 (Label "bug"), line 2`, `did you mean "color"?`}},
		{"outside spec", `apiVersion: crewship/v1
kind: Label
metadata: {name: Bug, slug: bug}
specs: {}
`, []string{`line 4: unknown field "specs"`, `did you mean "spec"?`}},
		{"behind an anchor", `apiVersion: crewship/v1
kind: Crew
metadata: {name: QA, slug: qa}
spec:
  agents:
    - &base {slug: lead, name: Lead, rol: x}
    - {<<: *base, slug: other}
`, []string{`"spec.agents[0].rol"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load([]byte(tc.doc))
			if err == nil {
				t.Fatal("unknown field accepted")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error lacks %q: %v", want, err)
				}
			}
			if strings.Contains(tc.doc, "zzzzzzzz") && strings.Contains(err.Error(), `zzzzzzzz" (did`) {
				t.Errorf("invented a suggestion: %v", err)
			}
		})
	}
}

// Free-form values and the routine DSL are not manifest fields. The routine
// spec passes through on purpose and is warned about at plan time.
func TestLoadKeepsFreeFormFields(t *testing.T) {
	_, err := Load([]byte(`apiVersion: crewship/v1
kind: Routine
metadata: {name: R, slug: r}
spec:
  guardrail: {input: log}
  steps:
    - {id: a, type: http, http: {url: "https://example.com", anything: 1}}
`))
	if err != nil {
		t.Fatal(err)
	}
}

var yamlFence = regexp.MustCompile("(?s)```ya?ml[^\n]*\n(.*?)```")

// Every manifest the repository ships or documents must still load.
func TestShippedManifestsHaveNoUnknownFields(t *testing.T) {
	check := func(t *testing.T, name string, data []byte) {
		if !strings.Contains(string(data), "apiVersion: "+APIVersion) {
			return
		}
		if _, err := Load(data); err != nil && strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: %v", name, err)
		}
	}
	seen := 0
	for _, root := range []string{"../../examples", "../../docs", "../../components/features/crews/__tests__/fixtures"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				// Specifications also show fields that are planned.
				if d.Name() == "specs" {
					return filepath.SkipDir
				}
				return nil
			}
			switch filepath.Ext(path) {
			case ".yaml", ".yml":
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				seen++
				check(t, path, data)
			case ".md", ".mdx":
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				for _, block := range yamlFence.FindAllSubmatch(data, -1) {
					seen++
					check(t, path, block[1])
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if seen < 50 {
		t.Fatalf("only %d manifests found", seen)
	}
}
