package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// withPDF runs PdfCraft on the rig as the server profile of an installed
// package does: a file application that keeps the PDF itself as each version.
func (g *crewDocRig) withPDF() {
	app, _ := craftapps.Lookup(craftapps.PDF)
	kinds := craftNativeFileKinds(app)
	bundle := strings.Repeat("9", 64)
	cfg := mooring.NativeStoreConfig{Application: craftapps.PDF, Format: mooring.NativeFormatFile, FileKinds: kinds, Validate: mooring.ValidateNativeFile(kinds),
		EngineRevision: strings.Repeat("8", 40), EngineSHA256: strings.Repeat("7", 64), EditorBundle: bundle}
	g.d.mu.Lock()
	g.d.applications[craftapps.PDF] = craftNativeApplication{Store: cfg, EditorURL: "/_editor/b/" + bundle + "/index.html"}
	g.d.mu.Unlock()
}

// A PDF clicked in the chat opens in PdfCraft once its package runs: the
// stored file, byte for byte, becomes version 1 of the chat's own PDF
// document, private to the chat's person, kept with its agent and out of
// Artifacts until shared. A file that only claims to be a PDF is refused and
// leaves nothing behind.
func TestChatAttachmentPDFOpensInPdfCraft(t *testing.T) {
	g := newCrewDocRig(t)
	pdf := []byte("%PDF-1.7\n1 0 obj << /Type /Catalog >> endobj\ntrailer << /Root 1 0 R >>\n%%EOF\n")
	g.wordAttachment(t, "att-pdf", "Smlouva.pdf", pdf)
	if w := g.openInChat(g.upload, "att-pdf"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "PDF isn't available on this server.") {
		t.Fatalf("PdfCraft not installed: %d %s", w.Code, w.Body)
	}

	g.withPDF()
	w := g.openInChat(g.upload, "att-pdf")
	if w.Code != http.StatusCreated {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	var got craftNativeInitializeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Version != "1" || got.PageID == "" || got.ApplicationID != craftapps.PDF || !got.ChatRef {
		t.Fatalf("response %+v %v", got, err)
	}
	var private bool
	var state, name, application string
	if err := g.f.db.QueryRow(`SELECT p.private_audience, p.name, d.state, d.application FROM chat_attachment_documents d JOIN pages p ON p.id=d.page_id WHERE d.attachment_id='att-pdf'`).
		Scan(&private, &name, &state, &application); err != nil {
		t.Fatal(err)
	}
	if !private || state != "ready" || name != "Smlouva" || application != craftapps.PDF {
		t.Fatalf("document: private=%v state=%s name=%q app=%s", private, state, name, application)
	}
	v := artifacts.NewVersionStore(g.f.db, artifacts.VersionOptions{Enabled: true, ContentType: craftapps.PDF})
	m, err := v.ReadVersion(t.Context(), artifacts.VersionKey{WorkspaceID: g.f.wsID, PageID: got.PageID}, 1, func(context.Context, *sql.Tx) (string, error) { return "user:" + g.f.userID, nil })
	if err != nil || !bytes.Equal(m.Files[m.EntryPoint].Content, pdf) {
		t.Fatalf("version 1 is not the attached PDF: %v", err)
	}
	if n := g.count(t, `SELECT count(*) FROM agent_files WHERE agent_id='agent-doc' AND page_id=? AND removed_at IS NULL`, got.PageID); n != 1 {
		t.Fatalf("agent file: %d", n)
	}
	again := g.openInChat(g.upload, "att-pdf")
	var doc chatAttachmentDocumentResponse
	if again.Code != http.StatusOK || json.Unmarshal(again.Body.Bytes(), &doc) != nil || doc.PageID != got.PageID || doc.Application != craftapps.PDF {
		t.Fatalf("asking again: %d %s", again.Code, again.Body)
	}
	if g.libraryLists(t, got.PageID) {
		t.Fatal("the library lists a chat's PDF that was not shared")
	}

	g.wordAttachment(t, "att-fake", "Fake.pdf", []byte("PK\x03\x04 not a PDF"))
	if w := g.openInChat(g.upload, "att-fake"); w.Code < 400 || w.Code == http.StatusInternalServerError {
		t.Fatalf("a file that is not a PDF: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM chat_attachment_documents WHERE attachment_id='att-fake'`); n != 0 {
		t.Fatalf("a refused file left a document: %d", n)
	}
}
