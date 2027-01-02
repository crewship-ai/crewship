package deckcraft

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

func testFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// edited is the presentation with fn applied to every part; fn returns nil to drop one.
func edited(t *testing.T, raw []byte, fn func(name, content string) *string) []byte {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		content := fn(f.Name, string(b))
		if content == nil {
			continue
		}
		p, err := w.Create(f.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(p, *content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// replaced changes one text of one part and fails when it is not there.
func replaced(t *testing.T, raw []byte, part, old, text string) []byte {
	t.Helper()
	found := false
	out := edited(t, raw, func(name, content string) *string {
		if name == part {
			found = strings.Contains(content, old)
			content = strings.Replace(content, old, text, 1)
		}
		return &content
	})
	if !found {
		t.Fatalf("%s has no %q", part, old)
	}
	return out
}

// cut removes what stands between from and to, both included.
func cut(t *testing.T, raw []byte, part, from, to string) []byte {
	t.Helper()
	old := ""
	edited(t, raw, func(name, content string) *string {
		if name == part {
			if i := strings.Index(content, from); i >= 0 {
				if j := strings.Index(content[i:], to); j >= 0 {
					old = content[i : i+j+len(to)]
				}
			}
		}
		return &content
	})
	if old == "" {
		t.Fatalf("%s has no %q … %q", part, from, to)
	}
	return replaced(t, raw, part, old, "")
}

func lossesOf(t *testing.T, base, saved []byte) string {
	t.Helper()
	losses, err := Losses(context.Background(), base, saved)
	if err != nil {
		t.Fatal(err)
	}
	lines := make([]string, len(losses))
	for i, l := range losses {
		lines[i] = l.Part + ": " + l.Reason
	}
	return strings.Join(lines, "\n")
}

func TestNothingLostWhenOnlyThePackagingChanged(t *testing.T) {
	for _, name := range []string{
		"testdata/numbers.pptx", "testdata/notes.pptx", "testdata/czech.pptx", "testdata/equation.pptx", "testdata/extras.pptx", "testdata/animated.pptx",
		"../../../public/craft-samples/blank.pptx", "../../../cmd/crewship/seeddata/showcase/file/meet-crewship.pptx",
	} {
		base := testFile(t, name)
		again := edited(t, base, func(_, content string) *string { return &content })
		if bytes.Equal(base, again) {
			t.Fatalf("%s: the package was not written anew", name)
		}
		if got := lossesOf(t, base, again); got != "" {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestInventoryReadsWhatTheFilesHold(t *testing.T) {
	for _, c := range []struct {
		file  string
		slide int // from 1; 0 is the presentation itself
		kind  kind
		want  int
	}{
		{"numbers", 1, kindTable, 1}, {"numbers", 1, kindText, 14}, {"numbers", 2, kindChart, 1}, {"numbers", 2, kindWorkbook, 1},
		{"notes", 0, kindSection, 2}, {"notes", 1, kindNotes, 1}, {"notes", 1, kindTransition, 1}, {"notes", 1, kindHidden, 0},
		{"notes", 2, kindHidden, 1}, {"notes", 2, kindNotes, 1}, {"notes", 3, kindAnimation, 1}, {"notes", 3, kindNotes, 0},
		{"czech", 0, kindSize, 1}, {"czech", 1, kindText, 3}, {"czech", 2, kindLink, 1}, {"equation", 1, kindEquation, 1},
		{"animated", 0, kindNotesPage, 1}, {"animated", 1, kindAnimation, 5}, {"animated", 2, kindNotesLink, 1}, {"animated", 2, kindNotes, 1},
		{"extras", 1, kindComment, 1}, {"extras", 2, kindDiagram, 1}, {"extras", 3, kindMedia, 1}, {"extras", 3, kindPicture, 1}, {"extras", 4, kindEmbedded, 1}, {"extras", 4, kindPicture, 1},
	} {
		inv, err := inspect(context.Background(), testFile(t, "testdata/"+c.file+".pptx"))
		if err != nil {
			t.Fatal(c.file, err)
		}
		in := inv.whole
		if c.slide > 0 {
			in = inv.slides[c.slide-1]
		}
		got := 0
		for f, n := range in {
			if f.kind == c.kind {
				got += n
			}
		}
		if got != c.want {
			t.Errorf("%s, slide %d: %d %s, want %d", c.file, c.slide, got, c.kind.many, c.want)
		}
	}
}

func TestLossesNameWhatIsGone(t *testing.T) {
	numbers, notes, czech, equation := testFile(t, "testdata/numbers.pptx"), testFile(t, "testdata/notes.pptx"), testFile(t, "testdata/czech.pptx"), testFile(t, "testdata/equation.pptx")
	extras := testFile(t, "testdata/extras.pptx")
	const slide1, slide2, slide3 = "ppt/slides/slide1.xml", "ppt/slides/slide2.xml", "ppt/slides/slide3.xml"
	const comments = "ppt/comments/comment1.xml"
	twice := replaced(t, extras, comments, "</p:cmLst>", `<p:cm authorId="0" idx="2"><p:text>Doplnit čísla za prosinec.</p:text></p:cm></p:cmLst>`)
	locked := replaced(t, notes, "ppt/presentation.xml", "<p:extLst>", `<p:modifyVerifier algorithmName="SHA-512" hashData="x" saltData="y" spinCount="1"/><p:extLst>`)
	handout := related(t, notes, "ppt/_rels/presentation.xml.rels", office+"handoutMaster", "handoutMasters/handoutMaster1.xml", "ppt/handoutMasters/handoutMaster1.xml", "<x/>")
	labelled := related(t, notes, "_rels/.rels", "http://schemas.microsoft.com/office/2020/02/relationships/classificationlabels", "docMetadata/LabelInfo.xml", "docMetadata/LabelInfo.xml", `<l:labelList xmlns:l="x"><l:label id="{A}"/></l:labelList>`)
	owned := related(t, notes, "_rels/.rels", office+"custom-properties", "docProps/custom.xml", "docProps/custom.xml", `<Properties xmlns:vt="x"><property name="Label"><vt:lpwstr>Internal</vt:lpwstr></property><property name="Case"><vt:i4>7</vt:i4></property></Properties>`)
	for _, c := range []struct {
		name        string
		base, saved []byte
		want        string
	}{
		{"text", czech, replaced(t, czech, slide1, "žluťoučký", "zlutoucky"), "Slide 1: would lose 1 text"},
		{"table cell", numbers, replaced(t, numbers, slide1, "Hotové", ""), "Slide 1: would lose 1 text"},
		{"merged cell", numbers, replaced(t, numbers, slide1, ` gridSpan="3"`, ""), "Slide 1: would lose 1 table layout (rows, columns, merged cells)"},
		{"chart value", numbers, replaced(t, numbers, "ppt/charts/chart1.xml", "<c:v>24</c:v>", "<c:v>0</c:v>"), "Slide 2: would lose 1 chart's data"},
		{"chart workbook", numbers, cut(t, numbers, "ppt/charts/_rels/chart1.xml.rels", "<Relationship ", "/>"), "Slide 2: would lose 1 workbook behind a chart"},
		{"speaker notes", notes, replaced(t, notes, "ppt/notesSlides/notesSlide1.xml", "Přivítat všechny.", ""), "Slide 1: would lose 1 speaker note"},
		{"hidden slide shown", notes, replaced(t, notes, slide2, ` show="0"`, ""), "Slide 2: would lose 1 “hide slide” setting"},
		{"transition", notes, cut(t, notes, slide1, "<p:transition", "</p:transition>"), "Slide 1: would lose 1 transition"},
		{"animation", notes, cut(t, notes, slide3, "<p:timing>", "</p:timing>"), "Slide 3: would lose 1 animation"},
		{"sections", notes, cut(t, notes, "ppt/presentation.xml", "<p:extLst>", "</p:extLst>"), "The presentation: would lose 2 sections"},
		{"slide", notes, cut(t, notes, "ppt/presentation.xml", `<p:sldId id="258"`, "/>"), "The presentation: has 3 slides, the save has 2"},
		{"slide size", notes, cut(t, notes, "ppt/presentation.xml", "<p:sldSz", "/>"), "The presentation: would lose 1 slide size"},
		{"link", czech, cut(t, czech, slide2, "<a:hlinkClick", "/>"), "Slide 2: would lose 1 link or action"},
		{"comment", extras, replaced(t, extras, "ppt/comments/comment1.xml", "prosinec", "leden"), "Slide 1: would lose 1 comment"},
		{"one of two same comments", twice, extras, "Slide 1: would lose 1 comment"},
		{"password against editing", locked, notes, "The presentation: would lose 1 password against editing"},
		{"handout template", handout, notes, "The presentation: would lose 1 handout template"},
		{"sensitivity label", labelled, notes, "The presentation: would lose 1 sensitivity label"},
		{"organization's properties", owned, notes, "The presentation: would lose 2 document properties of your organization"},
		{"organization's property changed", owned, replaced(t, owned, "docProps/custom.xml", "Internal", "Public"), "The presentation: would lose 1 document property of your organization"},
		{"properties that are not there", related(t, notes, "_rels/.rels", office+"custom-properties", "docProps/none.xml", "docProps/other.xml", "<x/>"), notes, "The presentation: would lose 1 part Crewship does not know"},
		{"a broken label", related(t, notes, "_rels/.rels", "http://schemas.microsoft.com/office/2020/02/relationships/classificationlabels", "docMetadata/LabelInfo.xml", "docMetadata/LabelInfo.xml", "<l"), notes, "The presentation: would lose 1 part Crewship does not know"},
		{"digital signature", signed(t, notes), notes, "The presentation: would lose 1 digital signature"},
		{"unknown part of the package", related(t, notes, "_rels/.rels", "http://example.com/relationships/strange", "x.xml", "x.xml", "<x/>"), notes, "The presentation: would lose 1 part Crewship does not know"},
		{"unknown part of the presentation", related(t, notes, "ppt/_rels/presentation.xml.rels", "http://example.com/relationships/strange", "x.xml", "ppt/x.xml", "<x/>"), notes, "The presentation: would lose 1 part Crewship does not know"},
		{"unknown part of a slide", related(t, notes, "ppt/slides/_rels/slide1.xml.rels", "http://example.com/relationships/strange", "x.xml", "ppt/slides/x.xml", "<x/>"), notes, "Slide 1: would lose 1 part Crewship does not know"},
		{"objects numbered anew", notes, replaced(t, replaced(t, notes, slide3, `<p:cNvPr id="3"`, `<p:cNvPr id="77"`), slide3, `<p:spTgt spid="3"/>`, `<p:spTgt spid="77"/>`), ""},
		{"animation of another object", notes, replaced(t, notes, slide3, `<p:spTgt spid="3"/>`, `<p:spTgt spid="2"/>`), "Slide 3: would lose 1 animation"},
		{"comments left out", extras, cut(t, extras, "ppt/slides/_rels/slide1.xml.rels", `<Relationship Id="rId2"`, "/>"), "Slide 1: would lose 1 comment"},
		{"SmartArt text", extras, replaced(t, extras, "ppt/diagrams/data1.xml", "Zkontrolovat", ""), "Slide 2: would lose 1 SmartArt diagram"},
		{"notes page object", replaced(t, notes, "ppt/notesSlides/notesSlide1.xml", "</p:spTree>", `<p:sp><p:nvSpPr><p:cNvPr id="9" name="Box"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr><p:spPr/></p:sp></p:spTree>`), notes, "Slide 1: would lose 1 extra object on a notes page"},
		{"notes page number", replaced(t, notes, "ppt/notesSlides/notesSlide1.xml", "</p:spTree>", `<p:sp><p:nvSpPr><p:cNvPr id="9" name="No"/><p:cNvSpPr/><p:nvPr><p:ph type="sldNum"/></p:nvPr></p:nvSpPr><p:spPr/></p:sp></p:spTree>`), notes, ""},
		{"SmartArt runs", replaced(t, extras, "ppt/diagrams/data1.xml", "Zkontrolovat", `Zkontro</a:t></a:r><a:r><a:t>lovat`), extras, ""},
		{"link colour", replaced(t, czech, slide1, "</p:spTree>", `<p:sp><p:nvSpPr><p:cNvPr id="9" name="x"/></p:nvSpPr><a:extLst><a:ext uri="{A}"><ahyp:hlinkClr xmlns:ahyp="x" val="tx"/></a:ext></a:extLst></p:sp></p:spTree>`), replaced(t, czech, slide1, "</p:spTree>", `<p:sp/></p:spTree>`), ""},
		{"video", extras, replaced(t, extras, "ppt/media/film1.mp4", "mp42isom", "mp42"), "Slide 3: would lose 1 video or sound"},
		{"video as a picture", extras, cut(t, extras, slide3, "<a:videoFile", "</p:extLst>"), "Slide 3: would lose 1 video or sound"},
		{"embedded file", extras, replaced(t, extras, "ppt/embeddings/book1.xlsx", "Šroub", "Matka"), "Slide 4: would lose 1 embedded file"},
		{"equation as text", equation, edited(t, equation, func(name, content string) *string {
			if name == slide1 {
				before, rest, _ := strings.Cut(content, "<mc:AlternateContent>")
				_, rest, _ = strings.Cut(rest, "<mc:Fallback>")
				content = before + strings.Replace(rest, "</mc:Fallback></mc:AlternateContent>", "", 1)
			}
			return &content
		}), "Slide 1: would lose 1 equation"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := lossesOf(t, c.base, c.saved); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestLossOfAPicture(t *testing.T) {
	base := testFile(t, "../../../cmd/crewship/seeddata/showcase/file/meet-crewship.pptx")
	changed := false
	saved := edited(t, base, func(name, content string) *string {
		if !changed && strings.HasPrefix(name, "ppt/media/") {
			changed, content = true, content+"x"
		}
		return &content
	})
	if got := lossesOf(t, base, saved); !changed || !strings.Contains(got, "would lose 1 picture") {
		t.Errorf("got %q", got)
	}
}

// Whatever the save adds is no loss, and a refusal lists a bounded number of them.
func TestLossesAreOneWayAndBounded(t *testing.T) {
	small := testFile(t, "testdata/czech.pptx")
	big := replaced(t, small, "ppt/slides/slide1.xml", "</p:spTree>", `<p:pic/></p:spTree>`)
	if got := lossesOf(t, small, big); got != "" {
		t.Errorf("an addition is reported: %q", got)
	}
	full, none := &inventory{whole: facts{}}, &inventory{whole: facts{}}
	for i := range 30 {
		full.slides, none.slides = append(full.slides, facts{fact{kindText, fmt.Sprint(i)}: 2}), append(none.slides, facts{})
	}
	got := full.lost(none)
	if len(got) != maxLosses+1 || got[0].Reason != "would lose 2 texts" || got[maxLosses].Reason != "and 10 more" {
		t.Errorf("got %v", got)
	}
}

const office = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/"

// related is the presentation with one more part, named by a relationship in rels.
func related(t *testing.T, raw []byte, rels, kind, target, part, content string) []byte {
	t.Helper()
	raw = replaced(t, raw, rels, "</Relationships>", `<Relationship Id="rIdMore" Type="`+kind+`" Target="`+target+`"/></Relationships>`)
	order, parts := []string{}, map[string]string{}
	edited(t, raw, func(name, content string) *string {
		order, parts[name] = append(order, name), content
		return &content
	})
	parts[part] = content
	return zipped(t, append(order, part), parts)
}

func signed(t *testing.T, raw []byte) []byte {
	return related(t, raw, "_rels/.rels", "http://schemas.openxmlformats.org/package/2006/relationships/digital-signature/origin", "_xmlsignatures/origin.sigs", "_xmlsignatures/origin.sigs", "")
}

// The decoder keeps a tag with all its attributes in memory, so the limit has to come before it: a small file
// would otherwise take a gigabyte.
func TestOneHugeTagDoesNotFillTheMemory(t *testing.T) {
	base := testFile(t, "testdata/czech.pptx")
	const slide = "ppt/slides/slide1.xml"
	var many strings.Builder
	for i := range 1_000_000 {
		fmt.Fprintf(&many, ` a%d=""`, i)
	}
	for name, raw := range map[string][]byte{
		"attributes": replaced(t, base, slide, "<p:sld ", "<p:sld"+many.String()+" "),
		"one value":  replaced(t, base, slide, "<p:sld ", `<p:sld a="`+strings.Repeat("x", 8<<20)+`" `),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := inspect(t.Context(), raw)
		runtime.ReadMemStats(&after)
		if !errors.Is(err, errTooMuch) {
			t.Errorf("%s: %v", name, err)
		}
		if took := (after.TotalAlloc - before.TotalAlloc) >> 20; took > 32 {
			t.Errorf("%s: took %d MiB", name, took)
		}
	}
}

func TestOrdinaryTagsPassTheLimit(t *testing.T) {
	const slide = "ppt/slides/slide1.xml"
	base := testFile(t, "testdata/czech.pptx")
	long := strings.Repeat(` it's <b a='1' "=> `, maxTag/8)
	for name, more := range map[string]string{
		"comment": "<!--" + long + "-->",
		"CDATA":   "<x><![CDATA[" + long + "]]></x>",
		"quotes":  `<x a=">'=" b='">="'/>`,
		"PI":      "<?x " + long + "?>",
		"edges":   "<x><!----><![CDATA[]]><![CDATA[]]]]></x>",
	} {
		if _, err := inspect(t.Context(), replaced(t, base, slide, "</p:sld>", more+"</p:sld>")); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// An attribute limit counted past a comment that only looks like one.
	if _, err := inspect(t.Context(), replaced(t, base, slide, "</p:sld>", "<!--><x"+strings.Repeat(` a=""`, maxAttrs+1)+"/>--></p:sld>")); err != nil {
		t.Errorf("inside a comment: %v", err)
	}
}

// largeDeck is a large company presentation, made by testdata/make.py because it is too large to keep.
func largeDeck(t *testing.T) []byte {
	t.Helper()
	file := filepath.Join(t.TempDir(), "large.pptx")
	if out, err := exec.CommandContext(t.Context(), "python3", "testdata/make.py", "--large", file).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return testFile(t, file)
}

// The limits are for hostile files: a large ordinary presentation is read and changed.
func TestALargeCompanyPresentationPassesTheLimits(t *testing.T) {
	raw := largeDeck(t)
	started := time.Now()
	inv, err := inspect(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	pictures, charts, animations := 0, 0, 0
	for _, s := range inv.slides {
		pictures, charts, animations = pictures+total(s, kindPicture), charts+total(s, kindChart), animations+total(s, kindAnimation)
	}
	t.Logf("%d bytes, %d slides, read in %s", len(raw), len(inv.slides), time.Since(started).Round(time.Millisecond))
	if len(inv.slides) != 140 || pictures != 280 || charts != 28 || animations != 140 {
		t.Fatalf("%d slides, %d pictures, %d charts, %d animations", len(inv.slides), pictures, charts, animations)
	}
	r := rigOf(t, raw)
	if _, is := r.saved("slide.notes", `{"slide":100,"text":"Krátce."}`); !has(is.slides[99], kindNotes, "Krátce.") {
		t.Error("the notes were not changed")
	}
}

func TestInspectingWaitsForItsTurn(t *testing.T) {
	for range cap(inspecting) {
		inspecting <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	base := testFile(t, "testdata/czech.pptx")
	_, err := Losses(ctx, base, base)
	for range cap(inspecting) {
		<-inspecting
	}
	if r := craftagent.AsRefusal(err); r == nil || r.Reason != craftagent.ReasonBusy {
		t.Errorf("got %v", err)
	}
	if _, err := Losses(t.Context(), base, base); err != nil {
		t.Error(err)
	}
}

func TestOneWorkspaceHasOnePlace(t *testing.T) {
	base := testFile(t, "testdata/czech.pptx")
	of := func(ctx context.Context, workspace string) error {
		_, err := inspect(forWorkspace(ctx, craftagent.Document{WorkspaceID: workspace}), base)
		return err
	}
	leave, err := ofOne.take(t.Context(), "one")
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := of(short, "one"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a second place: %v", err)
	}
	if err := of(t.Context(), "two"); err != nil {
		t.Errorf("another workspace waits: %v", err)
	}
	leave()
	if err := of(t.Context(), "one"); err != nil {
		t.Error(err)
	}
	if len(ofOne.by) != 0 {
		t.Errorf("%d places are kept", len(ofOne.by))
	}
}

func TestHostilePresentationsAreRefused(t *testing.T) {
	base := testFile(t, "testdata/czech.pptx")
	const slide = "ppt/slides/slide1.xml"
	many := func(t *testing.T) []byte {
		var out bytes.Buffer
		w := zip.NewWriter(&out)
		for i := range 10_001 {
			if _, err := w.Create(fmt.Sprintf("p%d", i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	for _, c := range []struct {
		name   string
		raw    []byte
		reason string
	}{
		{"not a package", []byte("PK\x03\x04 nothing"), craftagent.ReasonNotSavable},
		{"document type with entities", replaced(t, base, slide, "<p:sld ", `<!DOCTYPE x [<!ENTITY a "aaaa"><!ENTITY b SYSTEM "file:///etc/passwd">]><p:sld `), craftagent.ReasonNotSavable},
		{"undefined entity", replaced(t, base, slide, "žluťoučký", "&b;"), craftagent.ReasonNotSavable},
		{"nesting", replaced(t, base, slide, "</p:spTree>", strings.Repeat("<p:grpSp>", maxDepth)+strings.Repeat("</p:grpSp>", maxDepth)+"</p:spTree>"), craftagent.ReasonTooLarge},
		{"unpacks to too much", replaced(t, base, slide, "</p:spTree>", strings.Repeat(" ", maxPartXML)+"</p:spTree>"), craftagent.ReasonTooLarge},
		{"too many parts", many(t), craftagent.ReasonTooLarge},
		{"part outside the package", replaced(t, base, "ppt/_rels/presentation.xml.rels", "slides/slide1.xml", "../../../etc/passwd"), craftagent.ReasonNotSavable},
		{"same slide twice", replaced(t, base, "ppt/_rels/presentation.xml.rels", "slides/slide2.xml", "slides/slide1.xml"), craftagent.ReasonNotSavable},
		{"cut off", replaced(t, base, slide, "</p:sld>", ""), craftagent.ReasonNotSavable},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, pair := range [][2][]byte{{c.raw, base}, {base, c.raw}} {
				_, err := Losses(context.Background(), pair[0], pair[1])
				if err == nil {
					t.Fatal("accepted")
				}
				if r := craftagent.AsRefusal(err); r.Reason != c.reason {
					t.Errorf("refused with %s, want %s", r.Reason, c.reason)
				}
			}
		})
	}
}

func TestCheckStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	base := testFile(t, "testdata/czech.pptx")
	if _, err := inspect(ctx, base); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if _, err := Losses(ctx, base, base); craftagent.AsRefusal(err).Reason != craftagent.ReasonBusy {
		t.Errorf("got %v", err)
	}
}

// A refusal goes to the agent and the logs: it never quotes the presentation.
func TestLossesNeverQuoteTheContent(t *testing.T) {
	base := testFile(t, "testdata/notes.pptx")
	saved := edited(t, base, func(name, content string) *string {
		if strings.HasPrefix(name, "ppt/slides/slide") || strings.HasPrefix(name, "ppt/notesSlides/notesSlide") {
			for _, s := range []string{"Přivítat", "skrytý", "animací", "Připomenout"} {
				content = strings.ReplaceAll(content, s, "")
			}
		}
		return &content
	})
	got := lossesOf(t, base, saved)
	if got == "" {
		t.Fatal("no loss found")
	}
	for _, s := range []string{"všechny", "snímek", "Text s", "porada"} {
		if strings.Contains(got, s) {
			t.Errorf("%q is quoted in %q", s, got)
		}
	}
}

func zipped(t *testing.T, order []string, parts map[string]string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for _, name := range order {
		p, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(p, parts[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
