package api

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
)

func TestUploadLimitLive(t *testing.T) {
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	store := ratelimitcfg.New(db)
	key := ratelimitcfg.KeyUploadFileMiB
	if err := store.Set(t.Context(), key, 33, user); err == nil {
		t.Fatal("accepted over hard ceiling")
	}
	if err := store.Set(t.Context(), key, 0, user); err == nil {
		t.Fatal("accepted zero")
	}
	const mib = 1 << 20
	files := "/api/v1/crews/c/files/save"
	agent := "/api/v1/agents/a/files/save"
	start := "/api/v1/agents/a/chats/start"
	attach := "/api/v1/agents/a/chats/c/attachments"
	handler := withUploadLimit(store, BodyCap(maxAPIBodyBytes)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			if !parseChatMultipart(w, r, maxChatBatchBytes+chatFormOverhead) {
				return
			}
			defer r.MultipartForm.RemoveAll()
		} else if _, err := io.Copy(io.Discard, r.Body); err != nil {
			http.Error(w, err.Error(), 413)
			return
		}
		w.WriteHeader(204)
	})))
	send := func(route string, size int, known bool, limit string, want int) {
		t.Helper()
		method := "PUT"
		contentType := "application/octet-stream"
		data := make([]byte, size)
		if route == start || route == attach {
			method = "POST"
			var b bytes.Buffer
			mw := multipart.NewWriter(&b)
			part, err := mw.CreateFormFile("file", "book.xlsx")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = part.Write(data); err != nil {
				t.Fatal(err)
			}
			if err = mw.Close(); err != nil {
				t.Fatal(err)
			}
			data = b.Bytes()
			contentType = mw.FormDataContentType()
		}
		r := httptest.NewRequest(method, route, bytes.NewReader(data))
		if !known {
			r.ContentLength = -1
		}
		r.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if got := w.Header().Get("X-Crewship-Upload-Limit-MiB"); got != limit || w.Code != want {
			t.Fatalf("%s size %d announced %t: status %d header %q want %d %q", route, size, known, w.Code, got, want, limit)
		}
	}
	send(files, 30*mib, true, "32", 204)
	for _, other := range []string{files + "/more", "/api/v1/crews/a/b/files/save", "/api/v1/agents//files/save", "/api/v1/agents/a/files/delete"} {
		send(other, 17*mib, true, "32", 413)
	}
	if err := store.Set(t.Context(), key, 1, user); err != nil {
		t.Fatal(err)
	}
	reloaded := ratelimitcfg.New(db)
	if err := reloaded.Load(t.Context()); err != nil || reloaded.Value(key) != 1 {
		t.Fatalf("persisted value %d: %v", reloaded.Value(key), err)
	}
	for _, route := range []string{files, agent, start, attach} {
		for _, known := range []bool{false, true} {
			send(route, mib, known, "1", 204)
			send(route, mib+1, known, "1", 413)
		}
	}
	if err := store.Reset(t.Context(), key, user); err != nil {
		t.Fatal(err)
	}
	send(agent, 2*mib, true, "32", 204)
}

// Exercise the rate-limited path used by the browser through the real router.
func TestUploadLimitLiveRouter(t *testing.T) {
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	store := ratelimitcfg.New(db)
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithRateLimitStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Shutdown()
	if err := store.Set(t.Context(), ratelimitcfg.KeyUploadFileMiB, 2, user); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/crews/test/files/save", nil)
	req.ContentLength = 2<<20 + 1
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if got := w.Header().Get("X-Crewship-Upload-Limit-MiB"); got != "2" || w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("browser upload limit %q, status %d", got, w.Code)
	}
}
