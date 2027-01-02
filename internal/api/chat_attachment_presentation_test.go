package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func testPresentation(t *testing.T) []byte {
	t.Helper()
	app, _ := craftapps.Lookup(craftapps.Deck)
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, p := range [][2]string{
		{"[Content_Types].xml", `<Types><Override PartName="/ppt/presentation.xml" ContentType="` + app.Files[0].MainType + `"/></Types>`},
		{"ppt/presentation.xml", "<p/>"},
	} {
		f, err := w.Create(p[0])
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte(p[1]))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Without its package a .pptx in a chat says the application is not available
// and nothing is made. With a profile the same file becomes version 1, and a
// ZIP that only carries the name is refused.
func TestChatAttachmentPresentation(t *testing.T) {
	g := newCrewDocRig(t)
	deck := testPresentation(t)
	g.wordAttachment(t, "att-deck", "Review.pptx", deck)
	if w := g.openInChat(g.upload, "att-deck"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Presentation isn't available on this server.") {
		t.Fatalf("no package: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM chat_attachment_documents`); n != 0 {
		t.Fatalf("documents without a package: %d", n)
	}

	app, _ := craftapps.Lookup(craftapps.Deck)
	kinds, bundle := craftNativeFileKinds(app), strings.Repeat("9", 64)
	g.d.mu.Lock()
	g.d.applications[craftapps.Deck] = craftNativeApplication{EditorURL: "/_editor/b/" + bundle + "/index.html",
		Store: mooring.NativeStoreConfig{Application: craftapps.Deck, Format: mooring.NativeFormatFile, FileKinds: kinds, Validate: mooring.ValidateNativeFile(kinds),
			EngineRevision: strings.Repeat("8", 40), EngineSHA256: strings.Repeat("7", 64), EditorBundle: bundle}}
	g.d.mu.Unlock()
	// The rig's agent serves one stored file at a time.
	g.wordAttachment(t, "att-fake", "Fake.pptx", []byte("PK\x03\x04 not a presentation"))
	if w := g.openInChat(g.upload, "att-fake"); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a ZIP named .pptx: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM chat_attachment_documents`); n != 0 {
		t.Fatalf("documents after a refused file: %d", n)
	}
	g.wordAttachment(t, "att-deck-2", "Plan.pptx", deck)
	w := g.openInChat(g.upload, "att-deck-2")
	var got craftNativeInitializeResponse
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Version != "1" || got.ApplicationID != craftapps.Deck {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
}

// The documents status tells a file application that is on but not installed
// (open, not creatable) from one that can create a file.
func TestDocumentAvailabilityNamesPresentationWithoutDeckCraft(t *testing.T) {
	human := &craftNativeHTTP{enabled: true}
	documents := newCraftNativeDocumentsHTTP(human, nil)
	documents.applications[craftapps.PDF] = craftNativeApplication{}
	r := &Router{pages: &PageHandler{}, craftNativeHTTP: human, craftNativeDocuments: documents}
	got := r.documentAvailability(httptest.NewRequest("GET", "/api/v1/documents/status", nil))
	if can, known := got.CraftFiles[craftapps.Deck]; can || !known || !got.CraftFiles[craftapps.PDF] {
		t.Fatalf("craft_files %v", got.CraftFiles)
	}
	if got.Applications[craftapps.Deck] != craftapps.ModeOpen {
		t.Fatalf("applications %v", got.Applications)
	}
}
