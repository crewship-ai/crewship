package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// These three strict gates need neither the built CLI manifest nor a report.
// Keep the full inventory in CI for flags, command coverage and other gates.
func TestFastAPIContracts(t *testing.T) {
	t.Chdir("../..")
	spec, err := readOpenAPI(openAPIPath)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := readDocs()
	if err != nil {
		t.Fatal(err)
	}
	exemptions, err := readCLIParityExemptions(cliParityExemptionsPath)
	if err != nil {
		t.Fatal(err)
	}
	var sources []docFile
	for _, root := range cliSourceRoots {
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			path = filepath.ToSlash(path)
			if entry.IsDir() || !isCLISourceFile(path) {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sources = append(sources, docFile{Path: path, Text: string(data)})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	gaps, err := fastAPIGaps(spec, docs, sources, exemptions)
	if err != nil {
		t.Fatal(err)
	}
	for _, gap := range gaps {
		t.Error(gap)
	}
}

func fastAPIGaps(spec openAPIDocument, docs, sources []docFile, exemptions []cliParityExemption) ([]string, error) {
	shapes, err := cliPathShapes(sources)
	if err != nil {
		return nil, err
	}
	routes := specRoutes(spec)
	evidence := inventoryEndpointEvidence(docs)
	var gaps []string
	for path, methods := range spec.Paths {
		for method, raw := range methods {
			if method == "parameters" {
				continue
			}
			var op openAPIOperation
			if err := json.Unmarshal(raw, &op); err != nil {
				return nil, fmt.Errorf("%s %s: %w", method, path, err)
			}
			method = strings.ToUpper(method)
			key := method + " " + path
			callers, _ := cliCallers(method, path, shapes, routes)
			if cliParityFor(method, path, callers, exemptions) == cliParityMissing {
				gaps = append(gaps, key+": missing CLI command")
			}
			contract := contractFor(method, path, evidence, "", nil, op.RequestBody != nil || len(op.Parameters) > 0)
			if missing := contract.Structural.Missing; len(missing) > 0 {
				gaps = append(gaps, key+": missing documentation: "+strings.Join(missing, ", "))
			}
			if classifySchemas(op).GenericResponseSchema {
				gaps = append(gaps, key+": generic response schema")
			}
		}
	}
	sort.Strings(gaps)
	return gaps, nil
}

func TestFastAPIContractFailures(t *testing.T) {
	spec := openAPIDocument{Paths: map[string]map[string]json.RawMessage{
		"/api/v1/example": {"parameters": json.RawMessage("[]"), "get": json.RawMessage(`{"responses":{"200":{"content":{"application/json":{"schema":{"type":"object"}}}}}}`)},
	}}
	sources := []docFile{{Path: "cmd/crewship/example.go", Text: "package main"}}
	gaps, err := fastAPIGaps(spec, nil, sources, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"generic response schema", "missing CLI command", "missing documentation"}
	if len(gaps) != len(want) {
		t.Fatalf("gaps: %v", gaps)
	}
	for i, reason := range want {
		if !strings.HasPrefix(gaps[i], "GET /api/v1/example: "+reason) {
			t.Errorf("unexpected gap %q", gaps[i])
		}
	}
}
