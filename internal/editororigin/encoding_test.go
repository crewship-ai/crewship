package editororigin

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func TestEditorFilesAreCompressedForBrowsersThatAcceptIt(t *testing.T) {
	t.Parallel()
	digest := "0000000000000000000000000000000000000000000000000000000000000000"
	program, small := bytes.Repeat([]byte("\x00asm editor "), 10_000), []byte("let a")
	add := func(name string, body []byte) file {
		return file{body: body, contentType: contentType(name), encoded: newEncodings(name, body)}
	}
	h := &Handler{bundles: map[string]bundle{digest: {files: map[string]file{
		"app.wasm": add("app.wasm", program), "small.js": add("small.js", small), "font.woff2": add("font.woff2", program),
	}}}}
	for _, tc := range []struct{ name, accept, want, vary string }{
		{"app.wasm", "gzip, deflate, br, zstd", "zstd", "Accept-Encoding"},
		{"app.wasm", "gzip, deflate, br", "gzip", "Accept-Encoding"},
		{"app.wasm", "zstd;q=0, gzip;q=0.5", "gzip", "Accept-Encoding"},
		{"app.wasm", "", "", "Accept-Encoding"},
		{"app.wasm", "*", "", "Accept-Encoding"},
		{"small.js", "gzip, zstd", "", ""},
		{"font.woff2", "gzip, zstd", "", ""},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			r := httptest.NewRequest(method, BundlePrefix+digest+"/"+tc.name, nil)
			if tc.accept != "" {
				r.Header.Set("Accept-Encoding", tc.accept)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			got := w.Header()
			if w.Code != 200 || got.Get("Content-Encoding") != tc.want || got.Get("Vary") != tc.vary || got.Get("Content-Type") != contentType(tc.name) {
				t.Fatalf("%s %s, accepting %q: %d %v", method, tc.name, tc.accept, w.Code, got)
			}
			if method == http.MethodHead {
				if w.Body.Len() != 0 {
					t.Fatalf("HEAD %s has a body", tc.name)
				}
				continue
			}
			if got.Get("Content-Length") != strconv.Itoa(w.Body.Len()) {
				t.Fatalf("%s: Content-Length %s, body %d", tc.name, got.Get("Content-Length"), w.Body.Len())
			}
			var body io.Reader = w.Body
			switch tc.want {
			case "zstd":
				d, err := zstd.NewReader(body)
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()
				body = d
			case "gzip":
				z, err := gzip.NewReader(body)
				if err != nil {
					t.Fatal(err)
				}
				body = z
			}
			want := program
			if tc.name == "small.js" {
				want = small
			}
			if raw, err := io.ReadAll(body); err != nil || !bytes.Equal(raw, want) {
				t.Fatalf("%s as %q: %d bytes, %v", tc.name, tc.want, len(raw), err)
			}
		}
	}
}

func TestALargeEditorFileGetsSmallerWhileNobodyWaits(t *testing.T) {
	t.Parallel()
	body := bytes.Repeat([]byte("\x00asm editor "), 100_000)
	made, release := make(chan struct{}), make(chan struct{})
	var e encodedBody
	fast := func([]byte) []byte { return []byte("fast form") }
	smaller := func([]byte) []byte { close(made); <-release; return []byte("small") }
	if got := e.get(body, fast, smaller); string(got) != "fast form" {
		t.Fatalf("the first browser got %q", got)
	}
	<-made
	if got := e.get(body, fast, smaller); string(got) != "fast form" {
		t.Fatalf("a browser waited or got %q", got)
	}
	close(release)
	for deadline := time.Now().Add(5 * time.Second); string(e.get(body, fast, smaller)) != "small"; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the smaller form was never served")
		}
	}
	d, err := zstd.NewReader(bytes.NewReader(compressZstdSmaller(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got, err := io.ReadAll(d); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("the smaller form does not hold the file: %v", err)
	}
}
