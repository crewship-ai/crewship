package craftapps

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

func TestBlankDocuments(t *testing.T) {
	for _, a := range Apps() {
		name, data, ok := Blank(a.ID)
		if !ok {
			t.Errorf("%s has no empty document", a.ID)
			continue
		}
		if got := ChatFileApplication(name); got != a.ID {
			t.Errorf("%s opens in %q, want %s", name, got, a.ID)
		}
		switch filepath.Ext(name) {
		case ".pdf":
			if !bytes.HasPrefix(data, []byte("%PDF-")) {
				t.Errorf("%s is not a PDF", name)
			}
		case ".dxf":
			if !bytes.Contains(data, []byte("ENTITIES")) || !bytes.HasSuffix(bytes.TrimSpace(data), []byte("EOF")) {
				t.Errorf("%s is not a whole DXF", name)
			}
		default:
			z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Errorf("%s: %v", name, err)
			} else if main := officeMain[filepath.Ext(name)]; main != "" {
				checkOfficePackage(t, name, main, z)
			}
		}
	}
	if _, _, ok := Blank("unknowncraft"); ok {
		t.Error("an unknown application has an empty document")
	}
}

// The empty presentation is the one the web offers.
func TestBlankPresentationIsTheSample(t *testing.T) {
	sample, err := os.ReadFile("../../public/craft-samples/blank.pptx")
	if err != nil {
		t.Fatal(err)
	}
	if _, data, _ := Blank(Deck); !bytes.Equal(data, sample) {
		t.Fatal("blank.pptx differs from public/craft-samples/blank.pptx; run scripts/make-blank-documents.py")
	}
}

var officeMain = map[string]string{".docx": "word/document.xml", ".xlsx": "xl/workbook.xml", ".pptx": "ppt/presentation.xml"}

// checkOfficePackage: every XML part is well formed, the main part is there and
// every relationship inside the package leads to a part of it.
func checkOfficePackage(t *testing.T, name, main string, z *zip.Reader) {
	t.Helper()
	parts := map[string][]byte{}
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			t.Fatalf("%s, %s: %v", name, f.Name, err)
		}
		data, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatalf("%s, %s: %v", name, f.Name, err)
		}
		parts[f.Name] = data
	}
	for _, needed := range []string{"[Content_Types].xml", "_rels/.rels", main} {
		if parts[needed] == nil {
			t.Errorf("%s has no %s", name, needed)
		}
	}
	for part, data := range parts {
		if ext := path.Ext(part); ext != ".xml" && ext != ".rels" {
			continue
		}
		for d := xml.NewDecoder(bytes.NewReader(data)); ; {
			if _, err := d.Token(); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Errorf("%s, %s: %v", name, part, err)
				break
			}
		}
		if path.Ext(part) != ".rels" {
			continue
		}
		var rels struct {
			Items []struct {
				Target string `xml:"Target,attr"`
				Mode   string `xml:"TargetMode,attr"`
			} `xml:"Relationship"`
		}
		if err := xml.Unmarshal(data, &rels); err != nil {
			t.Errorf("%s, %s: %v", name, part, err)
		}
		for _, r := range rels.Items {
			target := strings.TrimPrefix(r.Target, "/")
			if !strings.HasPrefix(r.Target, "/") {
				target = path.Join(path.Dir(path.Dir(part)), r.Target)
			}
			if r.Mode != "External" && parts[target] == nil {
				t.Errorf("%s, %s: no part %s", name, part, target)
			}
		}
	}
}
