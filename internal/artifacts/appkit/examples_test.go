package appkit

import (
	"bytes"
	"encoding/json"
	"errors"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/glb"
	"github.com/crewship-ai/crewship/internal/artifacts/kindguide"
)

// The published samples are valid, whole, and show only fields their data has.
func TestExampleApps(t *testing.T) {
	folders, err := filepath.Glob("../../../examples/app-kit/*/app.json")
	if err != nil || len(folders) != 4 {
		t.Fatalf("samples: %v %v", folders, err)
	}
	styles := map[any]bool{}
	for _, app := range folders {
		folder := filepath.Dir(app)
		read := func(name string) []byte {
			t.Helper()
			content, err := os.ReadFile(filepath.Join(folder, name))
			if err != nil {
				t.Fatal(err)
			}
			return content
		}
		has := func(name string) bool {
			info, err := os.Lstat(filepath.Join(folder, name))
			return err == nil && info.Mode().IsRegular()
		}
		result := CheckFiles(map[string]artifacts.VersionFile{EntryPoint: jsonFile(string(read(EntryPoint))), dashboardFile: jsonFile(string(read(dashboardFile)))})
		if problems := append(append(result.Errors, result.Warnings...), result.MissingWarnings(has)...); len(problems) != 0 {
			t.Errorf("%s:\n%s", folder, lines(problems))
		}
		shown := map[string]bool{}
		for _, file := range result.Files {
			shown[file.Path] = true
		}
		data := map[string]map[string]map[string]any{}
		collections, err := artifacts.ParseDashboardCollections(read(dashboardFile))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range collections {
			batch, err := artifacts.DecodeDataBatch(read("rows/" + name + ".json"))
			if err != nil {
				t.Fatalf("%s/%s: %v", folder, name, err)
			}
			data[name] = map[string]map[string]any{}
			for _, document := range batch.Documents {
				var row map[string]any
				if err := json.Unmarshal(document.Value, &row); err != nil {
					t.Fatal(err)
				}
				data[name][document.ID] = row
				for _, value := range row {
					if text, ok := value.(string); ok {
						shown[text] = true
					}
				}
			}
		}
		checkAttached(t, folder, shown)
		var root map[string]any
		if err := json.Unmarshal(read(EntryPoint), &root); err != nil {
			t.Fatal(err)
		}
		styles[root["theme"].(map[string]any)["style"]] = true
		eachBlock(root["screens"], func(block map[string]any) {
			source, ok := block["source"].(map[string]any)
			if !ok {
				return
			}
			for id, row := range data[source["collection"].(string)] {
				if document, ok := source["document"]; ok && document != id {
					continue
				}
				for _, name := range blockDataFields(block, source) {
					if _, ok := row[name]; !ok {
						t.Errorf("%s: block %v shows %q, which %v/%s does not have", folder, block["id"], name, source["collection"], id)
					}
				}
			}
			if done, ok := block["done"].(string); ok {
				for id := range data[done] {
					if data[source["collection"].(string)][id] == nil {
						t.Errorf("%s: block %v has the missing task %q done", folder, block["id"], id)
					}
				}
			}
			if document, ok := source["document"].(string); ok && data[source["collection"].(string)][document] == nil {
				t.Errorf("%s: block %v reads the missing document %q", folder, block["id"], document)
			}
		})
	}
	if len(styles) != 3 {
		t.Errorf("the samples use the styles %v, want all three", styles)
	}
}

// checkAttached reads every picture, document and model of a sample as the
// server does when it is attached, and finds those that nothing shows.
func checkAttached(t *testing.T, folder string, shown map[string]bool) {
	t.Helper()
	err := filepath.WalkDir(folder, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(folder, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		// The Czech garden is checked as a template.
		if name == EntryPoint || name == dashboardFile || strings.HasPrefix(name, "rows/") || strings.HasPrefix(name, "cs/") {
			return nil
		}
		if !shown[name] {
			t.Errorf("%s: nothing shows %s", folder, name)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		switch filepath.Ext(name) {
		case ".glb":
			err = glb.Check(bytes.NewReader(content), int64(len(content)))
		case ".png":
			_, err = png.Decode(bytes.NewReader(content))
		case ".pdf":
			if !bytes.HasPrefix(content, []byte("%PDF-")) || !bytes.HasSuffix(bytes.TrimSpace(content), []byte("%%EOF")) {
				err = errors.New("is not a whole PDF")
			}
		default:
			err = errors.New("is a kind of file this test does not read")
		}
		if err != nil {
			t.Errorf("%s/%s: %v", folder, name, err)
		}
		return nil
	})
	if err != nil {
		t.Error(err)
	}
}

func eachBlock(v any, visit func(map[string]any)) {
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			eachBlock(item, visit)
		}
	case map[string]any:
		if _, ok := v["type"]; ok {
			visit(v)
		}
		for _, name := range []string{"blocks", "columns", "tabs"} {
			eachBlock(v[name], visit)
		}
	}
}

func blockDataFields(block, source map[string]any) []string {
	var out []string
	add := func(v any) {
		if name, ok := v.(string); ok {
			out = append(out, strings.TrimPrefix(name, "-"))
		}
	}
	add(source["sort"])
	if block["type"] == "chart" {
		add(block["label"])
	}
	if fields, ok := block["fields"].(map[string]any); ok {
		for _, name := range fields {
			add(name)
		}
	}
	for _, list := range []string{"columns", "series"} {
		items, _ := block[list].([]any)
		for _, item := range items {
			add(item.(map[string]any)["field"])
		}
	}
	return out
}

// What the agent guide shows is accepted as it stands, and it names every
// block and every language.
func TestAgentGuideShowsAValidApp(t *testing.T) {
	guide, err := kindguide.Lookup("app")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(guide.Content, "```json\n")
	app, _, ok := strings.Cut(rest, "\n```")
	if !ok {
		t.Fatal("the guide has no example")
	}
	result := CheckFiles(map[string]artifacts.VersionFile{
		EntryPoint: jsonFile(app), dashboardFile: jsonFile(`{"schema_version":1,"collections":["totals","months","deals"]}`),
	})
	if len(result.Errors)+len(result.Warnings) != 0 {
		t.Errorf("example in the guide:\n%s\n%s", lines(result.Errors), lines(result.Warnings))
	}
	for _, kind := range blockTypes {
		if !strings.Contains(guide.Content, "`"+kind+"`") {
			t.Errorf("the guide does not name the block %s", kind)
		}
	}
	flat := strings.Join(strings.Fields(guide.Content), " ")
	for _, want := range []string{"`lang` is " + strings.Join(languages, " or "), "can open every attached file of the version", "Only a person sets it"} {
		if !strings.Contains(flat, want) {
			t.Errorf("the guide lacks %q", want)
		}
	}
}
