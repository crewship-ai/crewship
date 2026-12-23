package appkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

func jsonFile(content string) artifacts.VersionFile {
	return artifacts.VersionFile{Content: []byte(content), MediaType: "application/json"}
}

// checkBlocks checks an App with one screen of these blocks and the
// collections deals and totals.
func checkBlocks(blocks string) Result {
	return checkApp(`{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[` + blocks + `]}]}`)
}

func checkApp(app string) Result {
	return CheckFiles(map[string]artifacts.VersionFile{
		EntryPoint: jsonFile(app), dashboardFile: jsonFile(`{"schema_version":1,"collections":["deals","totals"]}`),
	})
}

func lines(problems []Problem) string {
	out := make([]string, len(problems))
	for i, p := range problems {
		out[i] = p.String()
	}
	return strings.Join(out, "\n")
}

// A saved version 1 App has to stay valid in every later release.
func TestSavedAppsStayValid(t *testing.T) {
	folders, err := filepath.Glob("testdata/v1/*")
	if err != nil || len(folders) < 2 {
		t.Fatalf("no saved Apps: %v %v", folders, err)
	}
	used := map[string]bool{}
	for _, folder := range folders {
		files := map[string]artifacts.VersionFile{}
		for _, name := range []string{EntryPoint, dashboardFile} {
			content, err := os.ReadFile(filepath.Join(folder, name))
			if err != nil {
				t.Fatal(err)
			}
			files[name] = jsonFile(string(content))
		}
		result := CheckFiles(files)
		if len(result.Errors)+len(result.Warnings) != 0 {
			t.Errorf("%s:\n%s\n%s", folder, lines(result.Errors), lines(result.Warnings))
		}
		for _, kind := range blockTypes {
			if strings.Contains(string(files[EntryPoint].Content), `"type": "`+kind+`"`) {
				used[kind] = true
			}
		}
	}
	for _, kind := range blockTypes {
		if !used[kind] {
			t.Errorf("no saved App has a %s block", kind)
		}
	}
}

// The browser checks the same blocks and has to find the same place
// (lib/pages/app-kit/check.ts).
func TestProblemsNameThePlaceAndTheFix(t *testing.T) {
	raw, err := os.ReadFile("testdata/refused.json")
	if err != nil {
		t.Fatal(err)
	}
	var tests []struct {
		Name, At, Says string
		Block          json.RawMessage
	}
	if err := json.Unmarshal(raw, &tests); err != nil || len(tests) == 0 {
		t.Fatal(len(tests), err)
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			result := checkBlocks(string(test.Block))
			if len(result.Errors) == 0 || result.Errors[0].Path != test.At || !strings.Contains(result.Errors[0].Message, test.Says) {
				t.Errorf("got\n%s\nwant\n%s: %s", lines(result.Errors), test.At, test.Says)
			}
		})
	}
}

func TestAcceptedSpellings(t *testing.T) {
	for _, block := range []string{
		`{"id":"2026-sales","type":"heading","text":"a","level":1}`,
		`{"id":"h","type":"hero","title":"H","image":{"file":"a.png","alt":"","decorative":true}}`,
		`{"id":"f","type":"file","title":"F","file":"docs/Plan: spring 2026.pdf"}`,
	} {
		if result := checkBlocks(block); result.Err() != nil {
			t.Error(result.Err())
		}
	}
}

func TestLogo(t *testing.T) {
	const app = `{"schema_version":1,"title":"T","logo":%s,"screens":[{"id":"s","title":"S","blocks":[{"id":"h","type":"heading","text":"a","level":1}]}]}`
	for logo, want := range map[string]string{
		`{"file":"brand/logo.png","alt":"Lake"}`:                  "",
		`{"file":"brand/logo.png","alt":"","decorative":true}`:    "",
		`{"file":"brand/logo.png"}`:                               "logo.alt",
		`{"file":"https://evil.example/a.png","alt":"Lake"}`:      "logo.file",
		`{"file":"brand/logo.png","alt":"Lake","caption":"Lake"}`: `logo: unknown property "caption"`,
		`"brand/logo.png"`: "logo",
	} {
		result := checkApp(fmt.Sprintf(app, logo))
		if want == "" && len(result.Errors) == 0 {
			continue
		}
		if want == "" || len(result.Errors) == 0 || !strings.HasPrefix(result.Errors[0].String(), want) {
			t.Errorf("%s: got\n%s\nwant %s", logo, lines(result.Errors), want)
		}
	}
}

// Nothing that decides access, runs, styles or loads has a place in the format.
func TestForeignPropertiesAreRefused(t *testing.T) {
	for _, property := range []string{"href", "url", "src", "html", "css", "className", "style", "onClick", "expression", "tool", "role", "roles", "owner", "visible_to", "slug", "__proto__"} {
		for place, app := range map[string]string{
			"app":    `{%q:"x","schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[{"id":"h","type":"heading","text":"a","level":1}]}]}`,
			"screen": `{"schema_version":1,"title":"T","screens":[{%q:"x","id":"s","title":"S","blocks":[{"id":"h","type":"heading","text":"a","level":1}]}]}`,
			"block":  `{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[{%q:"x","id":"h","type":"heading","text":"a","level":1}]}]}`,
		} {
			result := checkApp(fmt.Sprintf(app, property))
			if len(result.Errors) != 1 || !strings.Contains(result.Errors[0].Message, fmt.Sprintf("unknown property %q", property)) {
				t.Errorf("%s in %s: %s", property, place, lines(result.Errors))
			}
		}
	}
}

func TestWholeFileProblems(t *testing.T) {
	const good = `{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[{"id":"h","type":"heading","text":"a","level":1}]}]}`
	if result := checkApp(good); result.Err() != nil {
		t.Fatal(result.Err())
	}
	for name, test := range map[string]struct{ app, want string }{
		"syntax":         {"{\n\"schema_version\": 1,\n\"title\": tru\n}", "not valid JSON (line 3: syntax error)"},
		"duplicate":      {`{"title":"a","title":"b"}`, "a name is used twice in one object"},
		"second value":   {good + `{}`, "not valid JSON"},
		"array":          {`[]`, "must be an object"},
		"size":           {`{"title":"` + strings.Repeat("a", MaxBytes) + `"}`, "the limit is 131072"},
		"version text":   {strings.Replace(good, `"schema_version":1`, `"schema_version":"1"`, 1), "schema_version: must be 1"},
		"version absent": {strings.Replace(good, `"schema_version":1,`, "", 1), "schema_version: is missing"},
	} {
		if got := lines(checkApp(test.app).Errors); !strings.Contains(got, test.want) {
			t.Errorf("%s: %s", name, got)
		}
	}

	// A later format is refused as a whole; its other rules are unknown here.
	later := checkApp(`{"schema_version":2,"pages":[],"title":7}`)
	if len(later.Errors) != 1 || !strings.Contains(later.Errors[0].String(), "schema_version: 2 is newer than this Crewship supports") {
		t.Errorf("later version: %s", lines(later.Errors))
	}

	files := map[string]artifacts.VersionFile{EntryPoint: jsonFile(good), "interactive.json": jsonFile(`{"schema_version":1}`)}
	if got := lines(CheckFiles(files).Errors); !strings.Contains(got, "runs no scripts") {
		t.Errorf("interactive: %s", got)
	}
	for name, mediaType := range map[string]string{"index.html": "text/html", "old/Page.HTM": "text/plain", "page": "text/html; charset=utf-8", "deck.json": "application/json"} {
		files = map[string]artifacts.VersionFile{EntryPoint: jsonFile(good), name: {Content: []byte("x"), MediaType: mediaType}}
		if got := lines(CheckFiles(files).Errors); !strings.Contains(got, name+`" would be a second way to show the App`) {
			t.Errorf("%s: %s", name, got)
		}
	}
	files = map[string]artifacts.VersionFile{EntryPoint: {Content: []byte(good), MediaType: "text/html"}}
	if got := lines(CheckFiles(files).Errors); !strings.Contains(got, "media type") {
		t.Errorf("media type: %s", got)
	}
	files = map[string]artifacts.VersionFile{EntryPoint: jsonFile(strings.Replace(good, `"type":"heading","text":"a","level":1`, `"type":"cards","source":{"collection":"deals"},"fields":{"title":"a"}`, 1))}
	if got := lines(CheckFiles(files).Errors); !strings.Contains(got, "add dashboard.json with") {
		t.Errorf("no dashboard.json: %s", got)
	}
}

func TestLimitsOnBlocksAndNesting(t *testing.T) {
	heading := func(id int) string {
		return fmt.Sprintf(`{"id":"h%d","type":"heading","text":"a","level":1}`, id)
	}
	many := func(from, count int) string {
		out := make([]string, count)
		for i := range out {
			out[i] = heading(from + i)
		}
		return strings.Join(out, ",")
	}
	if result := checkBlocks(many(0, MaxBlocksPerScreen)); result.Err() != nil {
		t.Error(result.Err())
	}
	if got := lines(checkBlocks(`{"id":"a","type":"section","blocks":[` + many(0, MaxBlocksPerScreen) + `]}`).Errors); !strings.Contains(got, "at most 60 blocks, nested ones included") {
		t.Errorf("nested blocks do not count: %s", got)
	}

	nest := func(depth int) string {
		inner := heading(0)
		for i := range depth {
			inner = fmt.Sprintf(`{"id":"n%d","type":"section","blocks":[%s]}`, i, inner)
		}
		return inner
	}
	if result := checkBlocks(nest(MaxDepth)); result.Err() != nil {
		t.Error(result.Err())
	}
	if got := lines(checkBlocks(nest(MaxDepth + 1)).Errors); !strings.Contains(got, "nest at most 3 deep") {
		t.Errorf("depth: %s", got)
	}

	screens := make([]string, 4)
	for i := range screens {
		screens[i] = fmt.Sprintf(`{"id":"s%d","title":"S","blocks":[%s]}`, i, many(i*100, 51))
	}
	if got := lines(checkApp(`{"schema_version":1,"title":"T","screens":[` + strings.Join(screens, ",") + `]}`).Errors); !strings.Contains(got, "at most 200 blocks") {
		t.Errorf("App blocks: %s", got)
	}
}

func TestEveryErrorIsReportedUpToTheLimit(t *testing.T) {
	bad := make([]string, 25)
	for i := range bad {
		bad[i] = fmt.Sprintf(`{"id":"b%d","type":"nope"}`, i)
	}
	result := checkBlocks(strings.Join(bad, ","))
	if len(result.Errors) != MaxProblems || result.More != 5 {
		t.Fatalf("%d errors, %d more", len(result.Errors), result.More)
	}
	err := result.Err()
	if !errors.Is(err, artifacts.ErrVersionInvalid) || !strings.Contains(err.Error(), "and 5 more") {
		t.Fatal(err)
	}
}

func TestLanguageIsOneTheAppCanBeDrawnIn(t *testing.T) {
	const rest = `,"screens":[{"id":"s","title":"S","blocks":[{"id":"a","type":"heading","text":"A","level":1}]}]}`
	if result := checkApp(`{"schema_version":1,"title":"T","lang":"cs"` + rest); result.Err() != nil {
		t.Fatal(result.Err())
	}
	if result := checkApp(`{"schema_version":1,"title":"T","lang":"xx"` + rest); len(result.Errors) != 1 || result.Errors[0].Path != "lang" {
		t.Fatalf("%v", result.Errors)
	}
}

func TestMissingFilesAndContrastOnlyWarn(t *testing.T) {
	result := checkApp(`{"schema_version":1,"title":"T","theme":{"accent":"#FFEE00"},"screens":[{"id":"s","title":"S","blocks":[
		{"id":"a","type":"file","title":"A","file":"docs/a.pdf"},{"id":"b","type":"file","title":"A","file":"docs/a.pdf"},{"id":"c","type":"file","title":"B","file":"docs/b.pdf"}]}]}`)
	if result.Err() != nil || len(result.Warnings) != 1 || result.Warnings[0].Path != "theme.accent" {
		t.Fatalf("%v %v", result.Err(), result.Warnings)
	}
	missing := result.MissingWarnings(func(path string) bool { return path == "docs/b.pdf" })
	if len(missing) != 1 || missing[0].Path != "screens[0].blocks[0].file" {
		t.Fatalf("%v", missing)
	}
	shown := checkApp(`{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[
		{"id":"a","type":"hero","title":"A","image":{"file":"a.png","alt":"A"}},{"id":"b","type":"hero","title":"B","image":{"file":"b.png","alt":"B"}},
		{"id":"c","type":"hero","title":"C","image":{"file":"c.png","alt":"C"}},{"id":"d","type":"file","title":"D","file":"d.png"}]}]}`)
	types := map[string]string{"a.png": "image/png", "b.png": "application/octet-stream", "d.png": "application/octet-stream"}
	if got := shown.TypeWarnings(func(path string) string { return types[path] }); len(got) != 1 || got[0].Path != "screens[0].blocks[1].image.file" {
		t.Fatalf("%v", got)
	}
	model := checkBlocks(`{"id":"m","type":"model","title":"M","file":"a.glb","image":{"file":"a.png","alt":"A"}}`)
	for kind, want := range map[string]int{"model/gltf-binary": 0, "application/octet-stream": 1} {
		if got := model.TypeWarnings(func(path string) string { return map[string]string{"a.glb": kind, "a.png": "image/png"}[path] }); len(got) != want {
			t.Errorf("a model stored as %s: %v", kind, got)
		}
	}
	paths := []string{}
	for _, f := range Files([]byte(`{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[{"id":"c","type":"cards","source":{"collection":"any"},"fields":{"title":"a"}},{"id":"a","type":"file","title":"A","file":"a.pdf"}]}]}`)).Files {
		paths = append(paths, f.Path)
	}
	if !slices.Equal(paths, []string{"a.pdf"}) {
		t.Fatal(paths)
	}
}
