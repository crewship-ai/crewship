package mooring

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const testDeckType = "application/vnd.openxmlformats-officedocument.presentationml.presentation"

var testDeckKinds = []NativeFileKind{{Extension: "pptx", MediaType: testDeckType, Magic: "PK\x03\x04", MainType: testDeckType + ".main+xml"}}

type zipPart struct{ name, body string }

func zipOf(t *testing.T, parts ...zipPart) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, p := range parts {
		f, err := w.Create(p.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write([]byte(p.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func contentTypes(part, mainType string) zipPart {
	return zipPart{"[Content_Types].xml", `<?xml version="1.0"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/><Override PartName="` + part + `" ContentType="` + mainType + `"/></Types>`}
}

func testDeck(t *testing.T, more ...zipPart) []byte {
	return zipOf(t, append([]zipPart{contentTypes("/ppt/presentation.xml", testDeckType+".main+xml"), {"ppt/presentation.xml", "<p/>"}}, more...)...)
}

// A presentation is kept byte for byte; every other ZIP, whatever its name says, creates nothing.
func TestFileStoreTellsAPresentationFromOtherPackages(t *testing.T) {
	s, scope, p := fileStoreFixture(t, "deckcraft", testDeckKinds)
	many := make([]zipPart, maxPackageEntries)
	for i := range many {
		many[i] = zipPart{fmt.Sprintf("ppt/media/%d", i), ""}
	}
	encrypted := testDeck(t)
	at := bytes.Index(encrypted, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint16(encrypted[at+8:], binary.LittleEndian.Uint16(encrypted[at+8:])|1)
	for name, c := range map[string]struct {
		raw  []byte
		want error
	}{
		"word":            {zipOf(t, contentTypes("/word/document.xml", "application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"), zipPart{"word/document.xml", "<w/>"}), ErrNativeFileKind},
		"sheet":           {zipOf(t, contentTypes("/xl/workbook.xml", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"), zipPart{"xl/workbook.xml", "<workbook/>"}), ErrNativeFileKind},
		"deckcraft zip":   {zipOf(t, zipPart{"document.json", `{"slides":[]}`}), ErrNativeFileKind},
		"deckcraft json":  {[]byte(`{"slides":[]}`), ErrNativeFileKind},
		"plain zip":       {zipOf(t, zipPart{"ppt/presentation.xml", "<p/>"}), ErrNativeFileKind},
		"no main part":    {zipOf(t, contentTypes("/ppt/presentation.xml", testDeckType+".main+xml")), ErrNativeFileKind},
		"macro type":      {zipOf(t, contentTypes("/ppt/presentation.xml", "application/vnd.ms-powerpoint.presentation.macroEnabled.main+xml"), zipPart{"ppt/presentation.xml", "<p/>"}), ErrNativeFileKind},
		"macro part":      {testDeck(t, zipPart{"ppt/vbaProject.bin", "x"}), ErrNativeFileKind},
		"unsafe name":     {testDeck(t, zipPart{"../x", "x"}), ErrNativeFileKind},
		"same name twice": {testDeck(t, zipPart{"PPT/presentation.xml", "x"}), ErrNativeFileKind},
		"truncated":       {testDeck(t)[:60], ErrNativeFileKind},
		"encrypted":       {encrypted, ErrNativeFileKind},
		"ole":             {append([]byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"), make([]byte, 512)...), ErrNativeFileKind},
		"too many parts":  {testDeck(t, many...), ErrNativeFileUnpacks},
		"packed zeros":    {testDeck(t, zipPart{"ppt/media/a.bmp", strings.Repeat("\x00", 4<<20)}), ErrNativeFileUnpacks},
	} {
		if _, _, err := s.Initialize(t.Context(), scope, p, c.raw); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if _, err := s.Read(t.Context(), scope); err == nil {
		t.Fatal("a refused file created a document")
	}

	deck := testDeck(t, zipPart{"ppt/slides/slide1.xml", "<s/>"})
	l, r, err := s.Initialize(t.Context(), scope, p, deck)
	if err != nil || r.Version != 1 {
		t.Fatalf("initialize: %+v %v", r, err)
	}
	state, err := s.Read(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.DocumentFile(state.Manifest)
	if err != nil || f.Name != "document.pptx" || f.MediaType != testDeckType || !bytes.Equal(f.Content, deck) {
		t.Fatalf("version 1 %q %v", f.Name, err)
	}
	for name, other := range map[string][]byte{
		"zip":            zipOf(t, zipPart{"a", "b"}),
		"word":           zipOf(t, contentTypes("/word/document.xml", "application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"), zipPart{"word/document.xml", "<w/>"}),
		"sheet":          zipOf(t, contentTypes("/xl/workbook.xml", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"), zipPart{"xl/workbook.xml", "<workbook/>"}),
		"deckcraft json": []byte(`{"slides":[]}`),
	} {
		if _, err := s.SaveAttempt(t.Context(), l, 1, "deck:2", nativeReceiptHash(other), other, "deck-attempt"); !errors.Is(err, ErrNativeFileKind) {
			t.Errorf("a save that is not a presentation (%s): %v", name, err)
		}
	}
	if state, err := s.Read(t.Context(), scope); err != nil || state.Manifest.Version != 1 {
		t.Fatalf("a refused save moved the document: %+v %v", state.Manifest, err)
	}
}
