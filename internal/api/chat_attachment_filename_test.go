package api

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
)

// controlCharDisposition names the file through RFC 2231 filename*, which
// Go's multipart parser decodes into raw ESC, LF and BEL bytes. A plain
// filename="…" header could not carry the line break at all.
const controlCharDisposition = `form-data; name="file"; filename*=UTF-8''evil%1B%5B2J%0Aname%07.png`

// writeControlCharFilePart adds a file part whose decoded name carries
// control characters.
func writeControlCharFilePart(t *testing.T, mw *multipart.Writer) {
	t.Helper()
	hdr := textproto.MIMEHeader{}
	hdr.Set("Content-Disposition", controlCharDisposition)
	hdr.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatalf("create part: %v", err)
	}
	if _, err := part.Write([]byte("\x89PNG\r\n\x1a\n")); err != nil {
		t.Fatalf("write part: %v", err)
	}
}

func TestChatAttachmentFilename_RefusesControlCharacters(t *testing.T) {
	refused := []string{
		"evil\x1b[2Jname.png",
		"line\nbreak.txt",
		"carriage\rreturn.txt",
		"bell\a.txt",
		"nul\x00.txt",
		"del\x7f.txt",
		"c1\u0085.txt",
		"bad\xffutf8.txt",
		".",
		"..",
		`win\name.txt`,
		strings.Repeat("a", 256) + ".txt",
	}
	for _, name := range refused {
		if got, msg := chatAttachmentFilename(name); msg == "" {
			t.Errorf("chatAttachmentFilename(%q) = %q, want a refusal", name, got)
		}
	}
	for _, name := range []string{"Loan book.xlsx", "photo.png", "Zpráva – léto.pdf", "a.txt"} {
		if got, msg := chatAttachmentFilename(name); msg != "" || got != name {
			t.Errorf("chatAttachmentFilename(%q) = %q, %q; want the name back", name, got, msg)
		}
	}
}

func TestChatAttachment_RefusesControlCharacterFilename(t *testing.T) {
	h := newProxyHandlerForTest(t, "/tmp/cov-no-socket")
	userID := seedTestUser(t, h.db)
	wsID := seedTestWorkspace(t, h.db, userID)
	covWPMSeedAttachmentAgent(t, h, wsID, "ag", "ag-slug", "crew-att")
	covWPMSeedChat(t, h, "ch", "ag", wsID, userID)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	writeControlCharFilePart(t, mw)
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := covWPMAttachmentRequest("ag", "ch", mw.FormDataContentType(), &buf, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.AgentChatAttachment(rr, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "invalid filename") {
		t.Fatalf("status = %d body = %s; want 400 invalid filename", rr.Code, rr.Body.String())
	}
	var n int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE chat_id = 'ch'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("refused upload stored %d attachment rows", n)
	}
}

func TestChatStart_RefusesControlCharacterFilename(t *testing.T) {
	h, _, _, wsID, agentID := newChatStartFixture(t, nil)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("client_request_id", "key-control-name")
	_ = mw.WriteField("content", "hello")
	writeControlCharFilePart(t, mw)
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/chats/start", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.SetPathValue("agentId", agentID)
	r = withWorkspaceUser(r, "test-user-id", wsID, "MANAGER")
	rr := httptest.NewRecorder()
	h.Start(rr, r)

	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "invalid filename") {
		t.Fatalf("status = %d body = %s; want 400 invalid filename", rr.Code, rr.Body.String())
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM attachments`); n != 0 {
		t.Fatalf("refused upload stored %d attachment rows", n)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chats WHERE agent_id = ?`, agentID); n != 0 {
		t.Fatalf("refused upload left %d chats behind", n)
	}
}
