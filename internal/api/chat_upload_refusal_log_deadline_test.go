package api

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The refusal log wraps every chat upload. The read deadline must still move
// forward through it, or a large file on a slow line ends at ReadTimeout.
func TestRefusalLogKeepsTheUploadReadDeadlineMoving(t *testing.T) {
	received := make(chan int64, 1)
	handler := logRefusedUploads(newTestLogger(), withUploadLimit(nil, BodyCap(maxAPIBodyBytes)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !parseChatMultipart(w, r, maxChatBatchBytes+chatFormOverhead) {
			return
		}
		defer r.MultipartForm.RemoveAll()
		received <- r.MultipartForm.File["file"][0].Size
		w.WriteHeader(http.StatusNoContent)
	}))))
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()

	const size = 2 << 20
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	part, _ := mw.CreateFormFile("file", "book.xlsx")
	_, _ = part.Write(make([]byte, size))
	_ = mw.Close()
	body := b.Bytes()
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
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/agents/a/chats/c/attachments", pr)
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("slow chat upload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("slow chat upload = %d", resp.StatusCode)
	}
	if n := <-received; n != size {
		t.Fatalf("received %d bytes, want %d", n, size)
	}
}
