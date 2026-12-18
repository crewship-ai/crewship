package api

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
)

func TestUploadLimitLive(t *testing.T) {
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	store := ratelimitcfg.New(db)
	key := ratelimitcfg.KeyUploadFileMiB
	if err := store.Set(t.Context(), key, 81, user); err == nil {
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
	send(files, 70*mib, true, "80", 204)
	for _, other := range []string{files + "/more", "/api/v1/crews/a/b/files/save", "/api/v1/agents//files/save", "/api/v1/agents/a/files/delete"} {
		send(other, 17*mib, true, "80", 413)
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
	send(agent, 2*mib, true, "80", 204)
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

// An upload arrives at the client's pace. Under a server ReadTimeout far
// shorter than the transfer, both upload doors must still receive it whole.
func TestUploadOutlastsServerReadTimeout(t *testing.T) {
	handler := withUploadLimit(nil, BodyCap(maxAPIBodyBytes)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if !parseChatMultipart(w, r, maxChatBatchBytes+chatFormOverhead) {
				return
			}
			defer r.MultipartForm.RemoveAll()
			if got := r.MultipartForm.File["file"][0].Size; got != 3<<20 {
				http.Error(w, "short multipart", 500)
				return
			}
			w.WriteHeader(204)
			return
		}
		spool, n, err := spoolFileSave(w, r)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		defer closeUploadSpool(spool)
		if n != 3<<20 {
			http.Error(w, "short spool", 500)
			return
		}
		w.WriteHeader(204)
	})))
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()

	slow := func(body []byte) io.Reader {
		pr, pw := io.Pipe()
		go func() {
			for off := 0; off < len(body); off += 256 << 10 {
				time.Sleep(100 * time.Millisecond)
				if _, err := pw.Write(body[off:min(off+256<<10, len(body))]); err != nil {
					return
				}
			}
			_ = pw.Close()
		}()
		return pr
	}
	data := make([]byte, 3<<20)

	put, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/v1/crews/c/files/save", slow(data))
	put.ContentLength = int64(len(data))
	put.Header.Set("Content-Type", "application/octet-stream")
	if resp, err := srv.Client().Do(put); err != nil || resp.StatusCode != 204 {
		t.Fatalf("slow Files upload: %v %v", resp, err)
	}

	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	part, _ := mw.CreateFormFile("file", "book.xlsx")
	_, _ = part.Write(data)
	_ = mw.Close()
	post, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/agents/a/chats/c/attachments", slow(b.Bytes()))
	post.ContentLength = int64(b.Len())
	post.Header.Set("Content-Type", mw.FormDataContentType())
	if resp, err := srv.Client().Do(post); err != nil || resp.StatusCode != 204 {
		t.Fatalf("slow chat upload: %v %v", resp, err)
	}
}

// A stalled upload ends after the idle window, and a moving one at the
// absolute end; neither holds the connection open on the window alone.
func TestUploadReadWindowEndsStalledAndEndlessUploads(t *testing.T) {
	idle, total := uploadIdleWindow, uploadTotalWindow
	t.Cleanup(func() { uploadIdleWindow, uploadTotalWindow = idle, total })
	handler := withUploadLimit(nil, BodyCap(maxAPIBodyBytes)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		spool, _, err := spoolFileSave(w, r)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		defer closeUploadSpool(spool)
		w.WriteHeader(204)
	})))
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()
	put := func(pause time.Duration, chunks int) (int, error) {
		pr, pw := io.Pipe()
		go func() {
			for i := 0; i < chunks; i++ {
				time.Sleep(pause)
				if _, err := pw.Write(make([]byte, 64<<10)); err != nil {
					return
				}
			}
			_ = pw.Close()
		}()
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/v1/crews/c/files/save", pr)
		req.ContentLength = int64(chunks) * 64 << 10
		resp, err := srv.Client().Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	}

	uploadIdleWindow, uploadTotalWindow = 200*time.Millisecond, time.Minute
	if code, err := put(50*time.Millisecond, 10); err != nil || code != 204 {
		t.Fatalf("moving upload: %d %v", code, err)
	}
	if code, err := put(600*time.Millisecond, 2); err == nil && code == 204 {
		t.Fatal("an upload stalled past the idle window was kept")
	}
	uploadIdleWindow, uploadTotalWindow = time.Second, 400*time.Millisecond
	if code, err := put(100*time.Millisecond, 10); err == nil && code == 204 {
		t.Fatal("an upload past the absolute window was kept")
	}
}

// Uploads in flight share one byte budget; over it the next is refused at
// once, and a finished upload returns its share.
func TestUploadInFlightBudget(t *testing.T) {
	if !reserveUpload(uploadInFlightBudget) {
		t.Fatal("empty budget refused")
	}
	handler := withUploadLimit(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	r := httptest.NewRequest(http.MethodPut, "/api/v1/crews/c/files/save", bytes.NewReader([]byte("x")))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("over budget: %d", w.Code)
	}
	releaseUpload(uploadInFlightBudget)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/v1/crews/c/files/save", bytes.NewReader([]byte("x"))))
	if w.Code != 204 || !reserveUpload(uploadInFlightBudget) {
		t.Fatalf("after release: %d", w.Code)
	}
	releaseUpload(uploadInFlightBudget)
	// A request that is not an upload never touches the budget.
	if !reserveUpload(uploadInFlightBudget) {
		t.Fatal("budget leaked")
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/crews/c/files", nil))
	releaseUpload(uploadInFlightBudget)
	if w.Code != 204 {
		t.Fatalf("non-upload refused: %d", w.Code)
	}
}

func TestUploadSpoolUnlinkedBeforeCopy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows removes the spool on close")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	body := io.MultiReader(strings.NewReader("private bytes"), spoolCheckReader{t, dir})
	r := httptest.NewRequest(http.MethodPut, "/", body)
	f, n, err := spoolFileSave(httptest.NewRecorder(), r)
	if err != nil {
		t.Fatal(err)
	}
	defer closeUploadSpool(f)
	got, err := io.ReadAll(f)
	if err != nil || string(got) != "private bytes" || int64(len(got)) != n {
		t.Fatalf("spool read failed: %v", err)
	}
	if _, err := os.Stat(f.Name()); !os.IsNotExist(err) {
		t.Fatal("spool still has a directory entry")
	}
}

type spoolCheckReader struct {
	t   *testing.T
	dir string
}

func (r spoolCheckReader) Read([]byte) (int, error) {
	if entries, err := os.ReadDir(r.dir); err != nil || len(entries) != 0 {
		r.t.Fatalf("named files during upload: %v %v", entries, err)
	}
	return 0, io.EOF
}
