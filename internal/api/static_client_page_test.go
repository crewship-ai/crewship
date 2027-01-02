package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// A client has no account, so nothing under /c/ may end at the signed-in app.
func TestStaticFileHandler_ClientPage(t *testing.T) {
	files := fstest.MapFS{
		"index.html":             {Data: []byte("member app")},
		"c/index.html":           {Data: []byte("client page")},
		"c/assets/index-abc.js":  {Data: []byte("client script")},
		"_next/static/chunk.js":  {Data: []byte("member script")},
		"pages/_.html":           {Data: []byte("member page")},
		"c/assets/index-abc.css": {Data: []byte("client style")},
		"pdfjs/wasm/a.wasm":      {Data: []byte("pdf part")},
	}
	h := StaticFileHandler(files)
	for _, tt := range []struct {
		path, body, cache string
		status            int
	}{
		{"/c/ckabc123", "client page", "no-cache, must-revalidate", http.StatusOK},
		{"/c/ckabc123/", "client page", "no-cache, must-revalidate", http.StatusOK},
		{"/c/another-one", "client page", "no-cache, must-revalidate", http.StatusOK},
		{"/c", "client page", "no-cache, must-revalidate", http.StatusOK},
		{"/c/", "client page", "no-cache, must-revalidate", http.StatusOK},
		{"/c/a/b", "client page", "no-cache, must-revalidate", http.StatusOK},
		{"/c/assets/index-abc.js", "client script", "public, max-age=31536000, immutable", http.StatusOK},
		{"/c/assets/index-old.js", "", "", http.StatusNotFound},
		{"/c/assets/", "", "", http.StatusNotFound},
		{"/c/pdfjs/wasm/a.wasm", "pdf part", "public, max-age=300", http.StatusOK},
		{"/c/pdfjs/wasm", "", "", http.StatusNotFound},
		{"/c/pdfjs/../index.html", "", "", http.StatusNotFound},
		{"/crews", "member app", "no-cache, must-revalidate", http.StatusOK},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tt.path, nil))
		if w.Code != tt.status || tt.body != "" && w.Body.String() != tt.body || strings.Contains(w.Body.String(), "index-abc") {
			t.Errorf("%s: %d %q, want %d %q", tt.path, w.Code, w.Body.String(), tt.status, tt.body)
		}
		if got := w.Header().Get("Cache-Control"); got != tt.cache {
			t.Errorf("%s: Cache-Control %q, want %q", tt.path, got, tt.cache)
		}
	}

	delete(files, "c/index.html")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/c/ckabc123", nil))
	if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "member") {
		t.Errorf("without the client page: %d %q", w.Code, w.Body.String())
	}
}
