package craftapps

import "testing"

// Word and Sheet keep their ids and formats; each file application names at least one kind and
// resolves by id and alias.
func TestRegistry(t *testing.T) {
	want := map[string]string{Word: FormatNative, Sheet: FormatWorkbook, PDF: FormatFile, CAD: FormatFile, Fig: FormatFile, Deck: FormatFile}
	if len(Apps()) != len(want) || len(Applications) != len(want) {
		t.Fatalf("registry %v", Applications)
	}
	for _, a := range Apps() {
		if want[a.ID] != a.Format || a.Label == "" || a.MemoryMiB <= 0 {
			t.Errorf("%+v", a)
		}
		if (a.Format == FormatFile) != (len(a.Files) > 0) || IsFileApp(a.ID) != (a.Format == FormatFile) {
			t.Errorf("%s: file kinds %v", a.ID, a.Files)
		}
		if got, ok := ByAlias(a.Alias); !ok || got.ID != a.ID {
			t.Errorf("alias %s", a.Alias)
		}
		if !IsApplication(a.ID) || !IsSubject(a.ID) || Label(a.ID) != a.Label {
			t.Errorf("%s: policy does not know it", a.ID)
		}
	}
	if IsApplication(Agents) || !IsSubject(Agents) {
		t.Fatal("agents is a subject, not an application")
	}
	pdf, _ := Lookup(PDF)
	if k, ok := pdf.FileKindOf("Report.PDF"); !ok || k.Extension != "pdf" {
		t.Fatalf("kind of Report.PDF: %+v", k)
	}
}
