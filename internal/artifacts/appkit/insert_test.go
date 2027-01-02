package appkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

func insertApp(screens string) []byte {
	return []byte(`{ "schema_version": 1,  "title": "Zahrada", "lang": "cs",
  "screens": [` + screens + `]
}`)
}

func TestInsertPutsAFileBehindItsBlock(t *testing.T) {
	text := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"text","content":[{"paragraph":"} ] , \" <b>"}]}`, id)
	}
	file := func(id string) string { return fmt.Sprintf(`{"id":%q,"type":"file","title":"T","file":"a.pdf"}`, id) }
	gallery := `{"id":"g","type":"gallery","images":[{"file":"a.png","alt":"A"}]}`
	model := `{"id":"m","type":"model","title":"M","file":"a.glb"}`
	screen := func(id string, blocks ...string) string {
		return fmt.Sprintf(`{"id":%q,"title":"S","blocks":[%s]}`, id, strings.Join(blocks, ", "))
	}
	section := `{"id":"box","type":"section","blocks":[` + file("inner") + `]}`
	columns := `{"id":"cols","type":"columns","columns":[{"blocks":[` + text("l") + `]},{"blocks":[` + file("right") + `]}]}`
	tabs := `{"id":"tabs","type":"tabs","tabs":[{"id":"one","title":"1","blocks":[` + text("x") + `]},{"id":"two","title":"2","blocks":[` + file("tab") + `]}]}`
	const added = ",\n" + `{"id":"file","type":"file","title":"Nabídka & <b>","file":"docs/n.pdf"}`
	for name, c := range map[string]struct{ screens, after, behind, screen string }{
		"behind the named block":    {screen("home", file("one"), text("t")) + "," + screen("two", file("three")), "one", file("one"), "home"},
		"behind the last one":       {screen("home", file("one"), text("t")) + "," + screen("two", text("u")), "", file("one"), "home"},
		"behind a gallery":          {screen("home", file("one"), gallery, text("t")), "", gallery, "home"},
		"behind a model":            {screen("home", file("one"), model, text("t")), "", model, "home"},
		"in a section":              {screen("home", section, text("t")), "inner", file("inner"), "home"},
		"in a column":               {screen("home", columns), "", file("right"), "home"},
		"in a tab":                  {screen("home", tabs), "tab", file("tab"), "home"},
		"behind a block of another": {screen("home", text("t"), text("u")), "t", text("t"), "home"},
	} {
		t.Run(name, func(t *testing.T) {
			source := insertApp(c.screens)
			next, at, err := Insert(source, Placement{After: c.after, Title: "Nabídka & <b>", Path: "docs/n.pdf"})
			if err != nil || at != c.screen {
				t.Fatalf("screen %q: %v", at, err)
			}
			if want := strings.Replace(string(source), c.behind, c.behind+added, 1); string(next) != want {
				t.Fatalf("got\n%s\nwant\n%s", next, want)
			}
			if err := CheckFiles(map[string]artifacts.VersionFile{EntryPoint: {Content: next, MediaType: "application/json"}}).Err(); err != nil {
				t.Fatal(err)
			}
		})
	}

	// No block shows files: a screen of its own, with names nothing has yet.
	source := insertApp(screen("documents", text("drawing")))
	next, at, err := Insert(source, Placement{Title: "Půdorys", Path: "drawings/P.DXF"})
	if err != nil || at != "documents-2" {
		t.Fatalf("screen %q: %v", at, err)
	}
	if want := `,` + "\n" + `{"id":"documents-2","title":"Dokumenty","blocks":[{"id":"drawing-2","type":"drawing","title":"Půdorys","file":"drawings/P.DXF"}]}`; !strings.Contains(string(next), want) {
		t.Fatalf("no new screen: %s", next)
	}
	// A 3D model is drawn, unless it is known that it cannot be.
	for download, want := range map[bool]string{false: `{"id":"model","type":"model","title":"Bench","file":"models/b.GLB"}`, true: `{"id":"file","type":"file","title":"Bench","file":"models/b.GLB"}`} {
		next, _, err = Insert(source, Placement{Title: "Bench", Path: "models/b.GLB", Download: download})
		if err != nil || !strings.Contains(string(next), want) {
			t.Errorf("download %v: %v %s", download, err, next)
		}
		if err := CheckFiles(map[string]artifacts.VersionFile{EntryPoint: {Content: next, MediaType: "application/json"}}).Err(); err != nil {
			t.Error(err)
		}
	}
	if _, _, err = Insert(source, Placement{After: "gone", Title: "T", Path: "a.pdf"}); !errors.Is(err, ErrNoPlace) {
		t.Errorf("a missing place: %v", err)
	}
	// Only a block is a place: not a screen or a tab.
	for _, id := range []string{"home", "two"} {
		if _, _, err = Insert(insertApp(screen("home", tabs)), Placement{After: id, Title: "T", Path: "a.pdf"}); !errors.Is(err, ErrNoPlace) {
			t.Errorf("behind %s: %v", id, err)
		}
	}
	// With every screen used it goes to the end of the last one.
	all := make([]string, MaxScreens)
	for i := range all {
		all[i] = screen(fmt.Sprintf("s%d", i), text(fmt.Sprintf("t%d", i)))
	}
	if _, at, err = Insert(insertApp(strings.Join(all, ",")), Placement{Title: "T", Path: "a.pdf"}); err != nil || at != fmt.Sprintf("s%d", MaxScreens-1) {
		t.Errorf("screen %q: %v", at, err)
	}
}

func TestInsertRefusesAFullApp(t *testing.T) {
	blocks := func(prefix string, n int) string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf(`{"id":"%s%d","type":"heading","text":"T","level":1}`, prefix, i)
		}
		return strings.Join(out, ",")
	}
	screen := func(id string, n int) string {
		return fmt.Sprintf(`{"id":%q,"title":"S","blocks":[%s]}`, id, blocks(id, n))
	}
	most := MaxBlocksPerScreen
	for name, c := range map[string]struct {
		source []byte
		after  string
		says   string
	}{
		"a full screen": {insertApp(screen("a", most) + "," + screen("b", 1)), "a0", "A screen holds"},
		"a full App":    {insertApp(screen("a", most) + "," + screen("b", most) + "," + screen("c", most) + "," + screen("d", MaxBlocks-3*most)), "d0", "An App holds"},
		"a long file":   {insertApp(screen("a", 1) + strings.Repeat(" ", MaxBytes-300)), "a0", "KiB"},
	} {
		var full *FullError
		if _, _, err := Insert(c.source, Placement{After: c.after, Title: strings.Repeat("t", 120), Path: "docs/" + strings.Repeat("p", 80)}); !errors.As(err, &full) || !strings.Contains(full.Message, c.says) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var one any
	next, _, err := Insert(insertApp(screen("a", most)+","+screen("b", most-1)), Placement{After: "b0", Title: "T", Path: "a.pdf"})
	if err != nil || json.Unmarshal(next, &one) != nil {
		t.Errorf("the last free place: %v", err)
	}
}

func TestInsertAddsAPictureToTheGalleryItFollows(t *testing.T) {
	image := func(n int) string { return fmt.Sprintf(`{"file":"photos/%d.png","alt":"A"}`, n) }
	gallery := func(n int) string {
		images := make([]string, n)
		for i := range images {
			images[i] = image(i)
		}
		return `{"id":"g","type":"gallery","images":[ ` + strings.Join(images, ", ") + ` ]}`
	}
	screen := func(blocks string) []byte { return insertApp(`{"id":"home","title":"S","blocks":[` + blocks + `]}`) }
	p := Placement{Title: `Nový "záhon"`, Path: "photos/n.jpg", Picture: true}
	const added = `{"file":"photos/n.jpg","alt":"Nový \"záhon\""}`

	source := screen(gallery(2))
	next, at, err := Insert(source, p)
	if want := strings.Replace(string(source), image(1), image(1)+",\n"+added, 1); err != nil || at != "home" || string(next) != want {
		t.Errorf("screen %q, %v: %s", at, err, next)
	}
	// A gallery filled from data has no list to join, and a file is no gallery.
	for _, block := range []string{
		`{"id":"g","type":"gallery","source":{"collection":"rows"},"fields":{"image":"a","alt":"b"}}`,
		`{"id":"g","type":"file","title":"T","file":"a.pdf"}`,
	} {
		if next, _, err = Insert(screen(block), p); err != nil || !strings.Contains(string(next), block+",\n"+`{"id":"gallery","type":"gallery","images":[`+added+`]}`) {
			t.Errorf("behind %s: %v %s", block, err, next)
		}
	}
	var full *FullError
	if _, _, err = Insert(screen(gallery(MaxImages)), p); !errors.As(err, &full) || !strings.Contains(full.Message, "A gallery holds") {
		t.Errorf("a full gallery: %v", err)
	}
	// It needs no room for another block.
	blocks := []string{gallery(1)}
	for i := 1; i < MaxBlocksPerScreen; i++ {
		blocks = append(blocks, fmt.Sprintf(`{"id":"h%d","type":"heading","text":"T","level":1}`, i))
	}
	if _, _, err = Insert(screen(strings.Join(blocks, ",")), p); err != nil {
		t.Errorf("a full screen with a gallery: %v", err)
	}
}
