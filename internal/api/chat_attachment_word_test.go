package api

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// wordConvertEngine stands in for the pinned wordcraft-cli: `convert x.docx
// out.json` writes the document it was given for that file, and `convert
// x.json out.json` (the validation of every Word save) writes the model back
// and `convert x.json out.docx` (the export) writes a .docx made from it.
type wordConvertEngine struct {
	mu       sync.Mutex
	model    string
	imports  int
	validate int
	exports  int
}

func (*wordConvertEngine) Application() string { return "wordcraft" }
func (*wordConvertEngine) Runtime() string     { return "wasm" }
func (*wordConvertEngine) SHA256() string      { return strings.Repeat("d", 64) }
func (*wordConvertEngine) Root(string) string  { return "/work" }

func (e *wordConvertEngine) Run(_ context.Context, dir string, args []string, stdout, _ io.Writer) error {
	if len(args) != 3 || args[0] != "convert" {
		return fmt.Errorf("unexpected WordCraft command %v", args)
	}
	in, err := os.ReadFile(filepath.Join(dir, filepath.Base(args[1])))
	if err != nil {
		return err
	}
	e.mu.Lock()
	out := in
	switch filepath.Ext(args[1]) {
	case ".docx", ".doc":
		e.imports++
		magic := map[string]string{".docx": "PK\x03\x04word", ".doc": "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1word"}
		_, zipErr := zip.NewReader(bytes.NewReader(in), int64(len(in)))
		if !bytes.HasPrefix(in, []byte(magic[filepath.Ext(args[1])])) && zipErr != nil {
			e.mu.Unlock()
			return fmt.Errorf("not a Word document")
		}
		out = []byte(e.model)
	case ".json":
		if filepath.Ext(args[2]) == ".docx" {
			e.exports++
			out = append([]byte("PK\x03\x04docx:"), in...)
			break
		}
		e.validate++
	}
	e.mu.Unlock()
	if err := os.WriteFile(filepath.Join(dir, filepath.Base(args[2])), out, 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "wrote %s\n", args[2])
	return err
}

const wordChatModel = "{\n  \"body\": [\n    {\n      \"kind\": \"para\",\n      \"text\": \"Meeting notes\",\n      \"runs\": []\n    }\n  ]\n}\n"

// withWord runs Word on the rig with engine: the profile new Word documents
// are created with, validated by that engine as every Word save is.
func (g *crewDocRig) withWord(engine *wordConvertEngine) {
	bundle := strings.Repeat("f", 64)
	cfg := mooring.NativeStoreConfig{Application: "wordcraft", EngineRevision: strings.Repeat("e", 40), EngineSHA256: engine.SHA256(), EditorBundle: bundle,
		Validate: mooring.NativeCLIValidator{Application: "wordcraft", Engine: engine}.Validate}
	g.d.mu.Lock()
	g.d.applications["wordcraft"] = craftNativeApplication{Store: cfg, EditorURL: "/_editor/b/" + bundle + "/index.html"}
	g.d.profiles["wordcraft"] = CraftNativeDocumentProfile{Application: "wordcraft", EngineRevision: cfg.EngineRevision, Engine: engine, CLISHA256: engine.SHA256(), EditorBundle: bundle}
	g.d.mu.Unlock()
}

// wordAttachment attaches a Word file to the chat and makes storage serve it.
func (g *crewDocRig) wordAttachment(t *testing.T, id, filename string, data []byte) {
	t.Helper()
	g.chatAttachment(t, id, filename, data)
	g.mu.Lock()
	g.serve = data
	g.mu.Unlock()
}

// A .docx clicked in the chat opens in Word: Word's own engine converts it,
// the result is validated as every Word save is and becomes version 1 of the
// chat's Word document — private to the chat's person, referenced by the
// chat, kept with its agent, out of Artifacts until shared, the same document
// every time.
func TestChatAttachmentDocxOpensAsTheChatsWordDocument(t *testing.T) {
	g := newCrewDocRig(t)
	engine := &wordConvertEngine{model: wordChatModel}
	g.withWord(engine)
	var file bytes.Buffer // read by the import's own check too, so a real package
	z := zip.NewWriter(&file)
	part, err := z.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"/>`))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	docx := file.Bytes()
	g.wordAttachment(t, "att-word", "Meeting notes.docx", docx)

	w := g.openInChat(g.upload, "att-word")
	if w.Code != http.StatusCreated {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	var got craftNativeInitializeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Version != "1" || got.PageID == "" || got.ApplicationID != "wordcraft" || !got.ChatRef {
		t.Fatalf("response %+v %v", got, err)
	}
	engine.mu.Lock()
	imports, validations := engine.imports, engine.validate
	engine.mu.Unlock()
	if imports != 1 || validations < 1 {
		t.Fatalf("engine: %d conversions, %d validations", imports, validations)
	}
	var private bool
	var state, name, application string
	if err := g.f.db.QueryRow(`SELECT p.private_audience, p.name, d.state, d.application FROM chat_attachment_documents d JOIN pages p ON p.id=d.page_id WHERE d.attachment_id='att-word'`).
		Scan(&private, &name, &state, &application); err != nil {
		t.Fatal(err)
	}
	if !private || state != "ready" || name != "Meeting notes" || application != "wordcraft" {
		t.Fatalf("document: private=%v state=%s name=%q app=%s", private, state, name, application)
	}
	var appID string
	if err := g.f.db.QueryRow(`SELECT application_id FROM craft_native_documents WHERE page_id=?`, got.PageID).Scan(&appID); err != nil || appID != "wordcraft" {
		t.Fatalf("native document: %q %v", appID, err)
	}
	v := artifacts.NewVersionStore(g.f.db, artifacts.VersionOptions{Enabled: true, ContentType: "wordcraft"})
	m, err := v.ReadVersion(t.Context(), artifacts.VersionKey{WorkspaceID: g.f.wsID, PageID: got.PageID}, 1, func(context.Context, *sql.Tx) (string, error) { return "user:" + g.f.userID, nil })
	if err != nil || string(m.Files[m.EntryPoint].Content) != `{"body":[{"kind":"para","text":"Meeting notes","runs":[]}]}` {
		t.Fatalf("version 1 is not the converted document: %v", err)
	}
	if n := g.count(t, `SELECT count(*) FROM agent_files WHERE agent_id='agent-doc' AND page_id=? AND removed_at IS NULL`, got.PageID); n != 1 {
		t.Fatalf("agent file: %d", n)
	}

	again := g.openInChat(g.upload, "att-word")
	var doc chatAttachmentDocumentResponse
	if again.Code != http.StatusOK || json.Unmarshal(again.Body.Bytes(), &doc) != nil || doc.PageID != got.PageID || doc.Application != "wordcraft" {
		t.Fatalf("asking again: %d %s", again.Code, again.Body)
	}
	if engine.imports != 1 {
		t.Fatalf("converted again: %d", engine.imports)
	}
	if g.libraryLists(t, got.PageID) {
		t.Fatal("the library lists a chat's Word document that was not shared")
	}
	// Someone outside the chat gets the chat's 404.
	if w := g.openInChat(g.colleague, "att-word"); w.Code != http.StatusNotFound {
		t.Fatalf("non-member: %d %s", w.Code, w.Body)
	}
}

// A Word file the engine cannot read says so, and nothing is made; with Word
// off the chat is told Word isn't on (and shows its preview).
func TestChatAttachmentDocxRefusals(t *testing.T) {
	g := newCrewDocRig(t)
	g.wordAttachment(t, "att-off", "Off.docx", []byte("PK\x03\x04word off"))
	if w := g.openInChat(g.upload, "att-off"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"app_off"`) || !strings.Contains(w.Body.String(), "Word isn't available on this server.") {
		t.Fatalf("Word off: %d %s", w.Code, w.Body)
	}

	engine := &wordConvertEngine{model: wordChatModel}
	g.withWord(engine)
	g.wordAttachment(t, "att-bad", "Broken.docx", []byte("PK\x03\x04 not really a document"))
	w := g.openInChat(g.upload, "att-bad")
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"conversion_failed"`) || !strings.Contains(w.Body.String(), "Word couldn't read this file") {
		t.Fatalf("bad docx: %d %s", w.Code, w.Body)
	}
	// The engine's model must itself pass Word's validation.
	engine.model = `["not a document"]`
	g.wordAttachment(t, "att-odd", "Odd.docx", []byte("PK\x03\x04word odd"))
	if w := g.openInChat(g.upload, "att-odd"); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "conversion_failed") {
		t.Fatalf("not a native model: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM chat_attachment_documents`); n != 0 {
		t.Fatalf("made: %d", n)
	}
	if n := g.count(t, `SELECT count(*) FROM pages WHERE slug LIKE 'chat-%'`); n != 0 {
		t.Fatalf("pages left: %d", n)
	}
}

// The person who shared a .docx with the crew opens it as the crew's Word
// document, converted by the same engine.
func TestCrewSharedDocxOpensInWord(t *testing.T) {
	g := newCrewDocRig(t)
	engine := &wordConvertEngine{model: wordChatModel}
	g.withWord(engine)
	docx := []byte("PK\x03\x04word crew notes")
	g.wordAttachment(t, "att-crew-word", "Crew notes.docx", docx)
	mustExec(t, g.f.db, `UPDATE attachments SET shared_crew_id=? WHERE id='att-crew-word'`, g.crew)
	w := g.openShared(g.upload, "att-crew-word")
	if w.Code != http.StatusCreated {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	var got craftNativeInitializeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.ApplicationID != "wordcraft" || got.Version != "1" {
		t.Fatalf("response %+v %v", got, err)
	}
	var state, application string
	if err := g.f.db.QueryRow(`SELECT state, application FROM crew_shared_documents WHERE attachment_id='att-crew-word'`).Scan(&state, &application); err != nil || state != "ready" || application != "wordcraft" {
		t.Fatalf("crew document: %s %s %v", state, application, err)
	}
	if engine.imports != 1 {
		t.Fatalf("conversions: %d", engine.imports)
	}
}

func (g *crewDocRig) openShared(ctx context.Context, attachmentID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/crews/"+g.crew+"/shared-files/"+attachmentID+"/document", nil).WithContext(ctx)
	req.SetPathValue("crewId", g.crew)
	req.SetPathValue("attachmentId", attachmentID)
	w := httptest.NewRecorder()
	g.d.crewSharedDocument(w, req)
	return w
}
