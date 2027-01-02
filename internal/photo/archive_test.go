package photo

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
)

// zipOf is an archive of these entries, each a name and its bytes.
func zipOf(t *testing.T, entries ...string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for i := 0; i+1 < len(entries); i += 2 {
		f, err := w.Create(entries[i])
		if err == nil {
			_, err = f.Write([]byte(entries[i+1]))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestEmbeddedInArchives(t *testing.T) {
	plain := string(asJPEG(t, corners(40, 30)))
	place := string(inJPEG([]byte(plain), segment(0xe1, "Exif\x00\x00"+string(exifPlace(1, 2)))))
	const video = "\x00\x00\x00\x14ftypqt  \x00\x00\x00\x00qt  "
	office := func(entries ...string) []byte {
		return zipOf(t, append([]string{"[Content_Types].xml", "<Types/>", "word/document.xml", "<w:t>GPSLatitude</w:t>"}, entries...)...)
	}
	encrypted := zipOf(t, "a.txt", "secret")
	for _, header := range []struct {
		start string
		flags int
	}{{"PK\x03\x04", 6}, {"PK\x01\x02", 8}} {
		encrypted[bytes.Index(encrypted, []byte(header.start))+header.flags] |= 1
	}
	many := make([]string, 0, 2*maxEntries+2)
	for i := range maxEntries + 1 {
		many = append(many, fmt.Sprint(i), "")
	}
	for name, c := range map[string]struct {
		file []byte
		want Finding
	}{
		"document":                         {office(), NoLocation},
		"with a photo":                     {office("word/media/image1.jpeg", plain, "docProps/thumbnail.jpeg", plain), NoLocation},
		"Word with a place":                {office("word/media/image1.jpeg", plain, "word/media/image2.jpeg", place), HasLocation},
		"Excel with a place":               {office("xl/media/image1.jpeg", place), HasLocation},
		"PowerPoint with a place":          {office("ppt/media/image1.bin", place), HasLocation},
		"with a chart":                     {office("word/embeddings/table.xlsx", string(office())), NoLocation},
		"with a place in a table":          {office("word/embeddings/table.xlsx", string(office("xl/media/image1.jpeg", place))), HasLocation},
		"with an object":                   {office("word/embeddings/oleObject1.bin", "x"), Unchecked},
		"with a drawing":                   {office("word/media/image1.emf", "x"), Unchecked},
		"with JPEG XL":                     {office("word/media/image1.jxl", "\xff\x0a\xfa"), Unchecked},
		"with a video":                     {office("ppt/media/media1.mp4", video), Unchecked},
		"with printer settings":            {office("xl/printerSettings/printerSettings1.bin", "x"), NoLocation},
		"OpenDocument":                     {zipOf(t, "mimetype", "application/vnd.oasis.opendocument.text", "Thumbnails/thumbnail.jpg", plain), NoLocation},
		"OpenDocument with a place":        {zipOf(t, "mimetype", "application/vnd.oasis.opendocument.text", "Pictures/1.jpg", place), HasLocation},
		"ZIP of texts":                     {zipOf(t, "texts/", "", "texts/a.txt", "a", "plan.pdf", string(pdfOf("", "x"))), NoLocation},
		"ZIP of a photo":                   {zipOf(t, "a.txt", "a", "a.jpg", plain), Unchecked},
		"ZIP of a photo by another name":   {zipOf(t, "a.dat", place), Unchecked},
		"ZIP of a video":                   {zipOf(t, "a.dat", video), Unchecked},
		"ZIP of a PDF with a place":        {zipOf(t, "a.pdf", string(pdfOf("/Filter/DCTDecode", place))), HasLocation},
		"ZIP in a ZIP":                     {zipOf(t, "a.zip", string(zipOf(t, "a.jpg", plain))), Unchecked},
		"ZIP in many":                      {zipOf(t, "a", string(zipOf(t, "a", string(zipOf(t, "a", string(zipOf(t, "a", ""))))))), Unchecked},
		"empty ZIP":                        {zipOf(t), NoLocation},
		"encrypted ZIP":                    {encrypted, Unchecked},
		"damaged ZIP":                      {office()[:60], Unchecked},
		"ZIP of more than can be read":     {zipOf(t, many...), Unchecked},
		"small ZIP that is large unpacked": {office("word/media/image1.jpeg", plain+strings.Repeat("\x00", MaxBytes+HeadBytes)), Unchecked},
	} {
		if got := Embedded(t.Context(), c.file); got != c.want || !IsDocument(c.file) {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}

	// All entries share the limit, and the search ends with the request.
	large := []string{}
	for i := range 6 {
		large = append(large, fmt.Sprintf("word/media/%d.jpeg", i), plain+strings.Repeat("\x00", MaxBytes-HeadBytes-len(plain)))
	}
	if got := Embedded(t.Context(), office(large...)); got != Unchecked {
		t.Errorf("large pictures: %d", got)
	}
	ctx := &looked{t.Context(), 0, 5}
	if got := Embedded(ctx, zipOf(t, many[:2000]...)); got != Unchecked || ctx.times > 10 {
		t.Errorf("after the request ended: %d, %d looks", got, ctx.times)
	}
}

// What other programs wrote passes when it has no picture.
func TestEmbeddedPassesOrdinaryDocuments(t *testing.T) {
	for _, name := range []string{
		"../craftagent/wordcraft/testdata/formatted-brief.docx", "../craftagent/wordcraft/testdata/project-brief.docx", "../craftagent/wordcraft/testdata/rich.docx",
		"../api/testdata/craft-chart-add/chart.xlsx", "../../cmd/crewship/seeddata/showcase/sheet/crew-cost-plan.xlsx", "../../cmd/crewship/seeddata/showcase/sheet/nabidka.xlsx",
	} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := Embedded(t.Context(), b); got != NoLocation {
			t.Errorf("%s: %d", name, got)
		}
	}
}
