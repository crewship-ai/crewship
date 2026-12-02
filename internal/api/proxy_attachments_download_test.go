package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func downloadChatAttachment(t *testing.T, h *ProxyHandler, userID, wsID, agentID, chatID, attachmentID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/agents/"+agentID+"/chats/"+chatID+"/attachments/"+attachmentID, nil)
	req.SetPathValue("agentId", agentID)
	req.SetPathValue("chatId", chatID)
	req.SetPathValue("attachmentId", attachmentID)
	req = withWorkspaceUser(req, userID, wsID, "MANAGER")
	rr := httptest.NewRecorder()
	h.DownloadAgentChatAttachment(rr, req)
	return rr
}

// V15: the saved message's preview URL serves the bytes to a reader of the
// chat; images inline, anything else as a download.
func TestDownloadChatAttachment_ServesStoredBytes(t *testing.T) {
	h, _, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)
	code, resp, body := uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "screen.png", "png-bytes")
	if code != http.StatusCreated {
		t.Fatalf("upload: %d %s", code, body)
	}
	id := attachmentIDForPath(t, h, chatID, resp.Path)
	if _, err := h.db.Exec(`UPDATE attachments SET content_type = 'image/png' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	rr := downloadChatAttachment(t, h, userID, wsID, agentID, chatID, id)
	if rr.Code != http.StatusOK || rr.Body.String() != "png-bytes" {
		t.Fatalf("download %d %q", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Content-Type") != "image/png" || !strings.HasPrefix(rr.Header().Get("Content-Disposition"), "inline") ||
		rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("image headers %v", rr.Header())
	}

	code, resp, body = uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "page.html", "<script>alert(1)</script>")
	if code != http.StatusCreated {
		t.Fatalf("upload html: %d %s", code, body)
	}
	id = attachmentIDForPath(t, h, chatID, resp.Path)
	if _, err := h.db.Exec(`UPDATE attachments SET content_type = 'text/html' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	rr = downloadChatAttachment(t, h, userID, wsID, agentID, chatID, id)
	if rr.Header().Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(rr.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("html must download, not render: %v", rr.Header())
	}
}

// Another workspace, another chat or an unknown id is 404, never bytes.
func TestDownloadChatAttachment_Refusals(t *testing.T) {
	h, _, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)
	code, resp, body := uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "secret.txt", "secret")
	if code != http.StatusCreated {
		t.Fatalf("upload: %d %s", code, body)
	}
	id := attachmentIDForPath(t, h, chatID, resp.Path)

	foreignUser, foreignWS := seedForeignTenant(t, h)
	if rr := downloadChatAttachment(t, h, foreignUser, foreignWS, agentID, chatID, id); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "secret") {
		t.Fatalf("cross-tenant %d %s", rr.Code, rr.Body.String())
	}
	other := seedSecondChatForAttachment(t, h, wsID, userID, agentID)
	if rr := downloadChatAttachment(t, h, userID, wsID, agentID, other, id); rr.Code != http.StatusNotFound {
		t.Fatalf("other chat %d %s", rr.Code, rr.Body.String())
	}
	if rr := downloadChatAttachment(t, h, userID, wsID, agentID, chatID, "nope"); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown id %d", rr.Code)
	}
}

// The row names the bytes, and the door checks the row before any IPC: a
// stored key outside this chat's attachment directory, or one naming a
// protected generated config file, is 404 even for a reader of the chat.
func TestDownloadChatAttachment_RefusesKeyOutsideTheChat(t *testing.T) {
	h, _, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)
	code, resp, body := uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "notes.txt", "notes")
	if code != http.StatusCreated {
		t.Fatalf("upload: %d %s", code, body)
	}
	id := attachmentIDForPath(t, h, chatID, resp.Path)
	var key string
	if err := h.db.QueryRow(`SELECT storage_key FROM attachments WHERE id = ?`, id).Scan(&key); err != nil {
		t.Fatal(err)
	}
	root := key[:strings.Index(key, "/attachments/")+1]
	for _, tampered := range []string{
		root + ".codex/auth.json",
		root + "attachments/other-chat/" + id + "/notes.txt",
		root + "attachments/" + chatID + "/../../.codex/auth.json",
		"other-crew/x/attachments/" + chatID + "/" + id + "/notes.txt",
	} {
		if _, err := h.db.Exec(`UPDATE attachments SET storage_key = ? WHERE id = ?`, tampered, id); err != nil {
			t.Fatal(err)
		}
		if rr := downloadChatAttachment(t, h, userID, wsID, agentID, chatID, id); rr.Code != http.StatusNotFound {
			t.Fatalf("key %q: %d %s", tampered, rr.Code, rr.Body.String())
		}
	}
	if _, err := h.db.Exec(`UPDATE attachments SET storage_key = ? WHERE id = ?`, key, id); err != nil {
		t.Fatal(err)
	}
	if rr := downloadChatAttachment(t, h, userID, wsID, agentID, chatID, id); rr.Code != http.StatusOK || rr.Body.String() != "notes" {
		t.Fatalf("restored key: %d %q", rr.Code, rr.Body.String())
	}
}

func TestChatAttachmentKeyInChat(t *testing.T) {
	scope := chatAttachmentScope{crewID: "crew", slug: "agent"}
	for key, want := range map[string]bool{
		"crew/agent/attachments/chat/att/a.png":   true,
		"crew/agent/attachments/chat/a.png":       true, // legacy two-segment key
		"crew/renamed/attachments/chat/att/a.png": true, // slug changed since upload
		"crew/agent/attachments/other/att/a.png":  false,
		"crew/agent/.codex/auth.json":             false,
		"crew/agent/attachments/chat/../../x":     false,
		"other/agent/attachments/chat/att/a.png":  false,
		"":                                        false,
	} {
		if got := chatAttachmentKeyInChat(key, "chat", scope); got != want {
			t.Errorf("chatAttachmentKeyInChat(%q) = %v, want %v", key, got, want)
		}
	}
}
