package mooring

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

var testPDFKinds = []NativeFileKind{{Extension: "pdf", MediaType: "application/pdf", Magic: "%PDF-"}}
var testCADKinds = []NativeFileKind{{Extension: "dxf", MediaType: "image/vnd.dxf"}}

func fileStoreFixture(t *testing.T, app string, kinds []NativeFileKind) (*NativeStore, EditLeaseScope, EditLeasePrincipal) {
	t.Helper()
	_, db, clock, key := ownerFixture(t)
	scope := EditLeaseScope{key.WorkspaceID, key.ArtifactID}
	p := EditLeasePrincipal{"u", "native-tab-a"}
	leases := NewEditLeaseStore(db.DB, EditLeaseConfig{Enabled: true, Clock: clock, TTL: 5 * time.Second, Authority: func(context.Context, *sql.Tx, EditLeaseAccess) error { return nil }})
	s := NewNativeStore(db.DB, NativeStoreConfig{
		Enabled: true, Application: app, Format: NativeFormatFile, FileKinds: kinds, EngineRevision: strings.Repeat("a", 40), EngineSHA256: strings.Repeat("b", 64), EditorBundle: strings.Repeat("c", 64), Leases: leases,
		Authorize:       func(context.Context, *sql.Tx, EditLeaseScope, string) (EditLeasePrincipal, error) { return p, nil },
		Validate:        ValidateNativeFile(kinds),
		MaxHistoryBytes: 512 << 20,
	})
	return s, scope, p
}

// A file application keeps the uploaded file byte for byte as version 1 and every save as the next.
func TestFileStoreKeepsTheFileAsTheVersion(t *testing.T) {
	s, scope, p := fileStoreFixture(t, "pdfcraft", testPDFKinds)
	original := []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n")
	l, r, err := s.Initialize(t.Context(), scope, p, original)
	if err != nil || r.Version != 1 {
		t.Fatalf("initialize: %+v %v", r, err)
	}
	state, err := s.Read(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.DocumentFile(state.Manifest)
	if err != nil || f.Name != "document.pdf" || f.Format != "pdf" || f.MediaType != "application/pdf" || !bytes.Equal(f.Content, original) {
		t.Fatalf("v1 file %+v %v", f.Name, err)
	}
	edited := append(append([]byte(nil), original...), []byte("% edited\n")...)
	r2, err := s.SaveAttempt(t.Context(), l, 1, "pdf:2", nativeReceiptHash(edited), edited, "pdf-attempt")
	if err != nil || r2.Version != "2" {
		t.Fatalf("save: %+v %v", r2, err)
	}
	state, err = s.Read(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if f, err = s.DocumentFile(state.Manifest); err != nil || !bytes.Equal(f.Content, edited) {
		t.Fatalf("v2 file %v", err)
	}
	v1, _, err := s.ReadVersion(t.Context(), scope, 1)
	if err != nil {
		t.Fatal(err)
	}
	if f, err = s.DocumentFile(v1); err != nil || !bytes.Equal(f.Content, original) {
		t.Fatalf("version 1 is not the original: %v", err)
	}
	// Bringing version 1 back adds a version with its exact bytes, and the next save goes on from there.
	r3, err := s.Restore(t.Context(), l, 2, 1)
	if err != nil || r3.Version != 3 {
		t.Fatalf("restore: %+v %v", r3, err)
	}
	if state, err = s.Read(t.Context(), scope); err != nil {
		t.Fatal(err)
	}
	if f, err = s.DocumentFile(state.Manifest); err != nil || !bytes.Equal(f.Content, original) {
		t.Fatalf("the restored version is not the original: %v", err)
	}
	if r4, err := s.SaveAttempt(t.Context(), l, 3, "pdf:4", nativeReceiptHash(edited), edited, "pdf-attempt-4"); err != nil || r4.Version != "4" {
		t.Fatalf("save after a restore: %+v %v", r4, err)
	}
	// A save that is not a PDF is refused and stores nothing.
	if _, err := s.SaveAttempt(t.Context(), l, 4, "pdf:3", nativeReceiptHash([]byte("{}")), []byte("{}"), "pdf-attempt-3"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a JSON save into a PDF: %v", err)
	}
}

// A text kind (DXF) takes text and refuses binary; nothing is created for a refused file.
func TestFileStoreRefusesOtherKinds(t *testing.T) {
	s, scope, p := fileStoreFixture(t, "cadcraft", testCADKinds)
	for name, raw := range map[string][]byte{"empty": nil, "binary": {0, 1, 2, 3}, "too large": bytes.Repeat([]byte("0\n"), (MaxNativeFileBytes/2)+1)} {
		if _, _, err := s.Initialize(t.Context(), scope, p, raw); err == nil {
			t.Errorf("%s: admitted", name)
		}
	}
	if _, err := s.Read(t.Context(), scope); err == nil {
		t.Fatal("a refused file created a document")
	}
	if _, r, err := s.Initialize(t.Context(), scope, p, []byte("0\nSECTION\n2\nENTITIES\n0\nENDSEC\n0\nEOF\n")); err != nil || r.Version != 1 {
		t.Fatalf("dxf: %+v %v", r, err)
	}
}

// A file store's configuration must name a file application and at least one well-formed kind.
func TestFileStoreConfiguration(t *testing.T) {
	for name, c := range map[string]NativeStoreConfig{
		"word as a file app": {Application: "wordcraft", FileKinds: testPDFKinds},
		"no kinds":           {Application: "pdfcraft"},
		"bad extension":      {Application: "pdfcraft", FileKinds: []NativeFileKind{{Extension: "p.df", MediaType: "application/pdf"}}},
		"repeated kind":      {Application: "pdfcraft", FileKinds: append(append([]NativeFileKind(nil), testPDFKinds...), testPDFKinds...)},
		"not an app id":      {Application: "pdf", FileKinds: testPDFKinds},
	} {
		if fileConfigValid(c) {
			t.Errorf("%s: accepted", name)
		}
	}
	if !fileConfigValid(NativeStoreConfig{Application: "figcraft", FileKinds: []NativeFileKind{{Extension: "figcraft", MediaType: "application/vnd.figcraft", Magic: "PK\x03\x04"}}}) {
		t.Fatal("figcraft refused")
	}
}
