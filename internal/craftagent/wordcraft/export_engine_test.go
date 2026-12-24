//go:build real_craft_engines

package wordcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// The PDFs of an invoice, an offer with a picture, a document of two pages and
// one with a comment and tracked changes. WORDCRAFT_PDF_OUT keeps the files to
// look at.
func TestExportPDF(t *testing.T) {
	e := realEngine(t)
	a := &Adapter{Engine: func(context.Context, craftagent.Document) (craftengine.Engine, error) { return e, nil }}
	_, blank, _ := craftapps.Blank(App)
	empty, err := mooring.ImportWordDocument(t.Context(), e, blank, "docx")
	if err != nil {
		t.Fatal(err)
	}
	pic := image.NewRGBA(image.Rect(0, 0, 320, 120))
	for x := range 320 {
		for y := range 120 {
			pic.Set(x, y, color.RGBA{uint8(40 + x/2), 90, uint8(200 - y), 255})
		}
	}
	var logo, photo bytes.Buffer
	if png.Encode(&logo, pic) != nil || jpeg.Encode(&photo, pic, nil) != nil {
		t.Fatal("not encoded")
	}
	// 480 × 640 as a phone stores it: on its side, with a note to turn it. Upright
	// it has sky above, grass below and a red sun on the left.
	side := image.NewRGBA(image.Rect(0, 0, 640, 480))
	for x := range 480 {
		for y := range 640 {
			c := color.RGBA{120, 180, 240, 255}
			if y > 400 {
				c = color.RGBA{60, 150, 60, 255}
			}
			if x > 40 && x < 160 && y > 40 && y < 160 {
				c = color.RGBA{220, 40, 40, 255}
			}
			side.Set(y, 479-x, c)
		}
	}
	var phone bytes.Buffer
	if jpeg.Encode(&phone, side, nil) != nil {
		t.Fatal("not encoded")
	}
	turned := []byte("\xff\xd8\xff\xe1\x00\x22Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00" + phone.String()[2:])
	ctx := pictureFiles(t, map[string][]byte{"attachment:logo": logo.Bytes(), "/output/eva/photo.jpg": photo.Bytes(), "attachment:phone": turned})
	var warnings []string
	blocks := func(on []byte, params string) []byte {
		t.Helper()
		call := craftagent.Call{Tool: "insert_blocks", Params: json.RawMessage(params)}
		c, err := a.Write(ctx, craftagent.Document{}, call, on)
		if err != nil || len(c.Losses) != 0 {
			raw, _ := json.Marshal(craftagent.AsRefusal(err))
			t.Fatalf("%s %+v", raw, c.Losses)
		}
		if err := a.Verify(ctx, craftagent.Document{}, craftagent.Tool{Name: call.Tool}, call, on, c.Bytes); err != nil {
			t.Fatalf("%+v %s", err, mustText(t, craftagent.AsRefusal(err)))
		}
		warnings = c.Warnings
		return c.Bytes
	}
	person := func(on []byte, commands ...string) []byte {
		t.Helper()
		x, err := a.exec(t.Context(), e, on, "result.json", func(input, output string) []string {
			args := []string{"run", "--file", input}
			for _, c := range commands {
				args = append(args, "--cmd", c)
			}
			return append(args, "--save", output)
		})
		if err != nil || x.failed || len(x.file) == 0 {
			t.Fatalf("%v %s", err, x.stderr)
		}
		return x.file
	}
	long := strings.TrimSpace(strings.Repeat("Druhá strana navazuje na první a drží stejné záhlaví i číslo. ", 12))
	invoice := `{"after":0,"page_header":"Příklad s. r. o.","page_footer":"IČO 00000000","page_number":"center","blocks":[
{"text":"Faktura č. 2026-118","style":"Title"},{"text":"Splatnost: 7. 1. 2027","align":"right"},
{"text":"Odběratel","style":"Heading 2"},{"text":"Žluťoučký kůň a. s., Úzká 3, 602 00 Brno"},
{"text":"Položky","style":"Heading 2"},
{"rows":[["Položka","Množství","Celkem"],["Návrh řešení","10 h","12 000 Kč"],["Školení","1","5 500 Kč"],["Celkem","","17 500 Kč"]],"header":true,"columns":["left","right","right"]},
{"text":"Děkujeme za spolupráci."},{"items":["Platba převodem","Variabilní symbol 2026118"]}]}`
	two := `{"after":0,"page_header":"Zpráva","page_number":"right","blocks":[{"text":"Zpráva o projektu","style":"Title"}`
	for i := range 6 {
		two += `,{"text":"Kapitola ` + string(rune('1'+i)) + `","style":"Heading 1"},{"text":"` + long + `"}`
	}
	two += `]}`
	const secret = "VYNECHAT"
	doc := blocks(empty, `{"after":0,"blocks":[{"text":"Smlouva","style":"Title"},{"text":"`+secret+` Cena je pevná."},{"text":"Podpis"}]}`)
	offer := blocks(empty, `{"after":0,"page_header":"Příklad s. r. o.","blocks":[{"picture":"attachment:logo","alt":"Logo Příklad","width":4,"align":"right"},
{"text":"Nabídka zahrady","style":"Title"},{"text":"Návrh, výsadba a péče na jeden rok."},
{"picture":"/output/eva/photo.jpg","alt":"Návrh záhonu","width":40,"align":"center","caption":"Obrázek 1: Návrh záhonu"},
{"rows":[["Položka","Cena"],["Celkem","48 000 Kč"]],"header":true,"columns":["left","right"]},{"picture":"attachment:logo","alt":"Logo po tabulce"},{"text":"Platí 30 dní."}]}`)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "The picture in block 3 is 1") {
		t.Errorf("a picture wider than the text: %q", warnings)
	}
	phoneDoc := blocks(empty, `{"after":0,"blocks":[{"text":"Zahrada dnes","style":"Heading 1"},{"picture":"attachment:phone","alt":"Zahrada","width":6,"align":"right","caption":"Obrázek 1: Stav v prosinci"},{"text":"Text po popisku má zase běžné písmo a zarovnání."}]}`)
	if len(warnings) != 0 {
		t.Errorf("a phone photo: %q", warnings)
	}
	files := map[string]struct {
		doc               []byte
		comments, changes int
		has               string
	}{
		"faktura":    {blocks(empty, invoice), 0, 0, "17 500 Kč"},
		"nabidka":    {offer, 0, 0, "Obrázek 1: Návrh záhonu"},
		"fotka":      {phoneDoc, 0, 0, "Stav v prosinci"},
		"dve-strany": {blocks(empty, two), 0, 0, "Kapitola 6"},
		"zmeny": {person(doc, `review.trackChanges={"value":true}`, `select.range={"anchor":{"story":"body","path":[1],"off":0},"focus":{"story":"body","path":[1],"off":9}}`, `text.delete`,
			`caret.set={"pos":{"block":2,"off":0}}`, `text.insert={"text":"Vložený ","raw":true}`, `review.trackChanges={"value":false}`,
			`caret.set={"pos":{"block":0,"off":0}}`, `select.paragraph`, `review.newComment={"text":"KOMENTAR"}`), 1, 2, "Vložený Podpis"},
	}
	for name, f := range files {
		out, err := a.ExportPDF(t.Context(), craftagent.Document{}, f.doc)
		if err != nil {
			t.Errorf("%s: %+v", name, err)
			continue
		}
		text := strings.Join(out.Text, "\n")
		if !strings.Contains(text, f.has) || strings.Contains(text, secret[1:]) || out.Rest || out.Comments != f.comments || (out.Changes != 0) != (f.changes != 0) {
			t.Errorf("%s: %d comments, %d changes, %q", name, out.Comments, out.Changes, text)
		}
		t.Logf("%s: %d bytes, %d comments, %d changes", name, len(out.PDF), out.Comments, out.Changes)
		if dir := os.Getenv("WORDCRAFT_PDF_OUT"); dir != "" {
			if os.WriteFile(filepath.Join(dir, name+".pdf"), out.PDF, 0o600) != nil || os.WriteFile(filepath.Join(dir, name+".txt"), []byte(text), 0o600) != nil {
				t.Error("not written")
			}
		}
	}
	// A character no font here draws is refused with its name, not drawn as a box.
	_, err = a.ExportPDF(t.Context(), craftagent.Document{}, blocks(empty, `{"after":0,"blocks":[{"text":"𒀀 klín"}]}`))
	if r := craftagent.AsRefusal(err); err == nil || r.Reason != craftagent.ReasonNotSavable || !strings.Contains(mustText(t, r.Detail), `{"characters":["U+12000"]}`) {
		t.Errorf("%+v", err)
	}
}

func mustText(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
