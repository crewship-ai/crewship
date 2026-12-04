package api

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

// A chunk large enough to compress, shaped like minified JavaScript.
var gzipChunk = []byte(strings.Repeat(`function a(b){return b.map(function(c){return c*2})}`, 200))

func gzipFS() fstest.MapFS {
	fs := nextStaticFS()
	fs["_next/static/chunks/big-0123abcd.js"] = &fstest.MapFile{Data: gzipChunk}
	fs["_next/static/media/logo-99.png"] = &fstest.MapFile{Data: bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 1000)}
	fs["chat/_.html"] = &fstest.MapFile{Data: []byte("<!doctype html>" + strings.Repeat("<div class=\"x\">chat</div>", 200))}
	return fs
}

func request(t *testing.T, h http.Handler, method, path string, header map[string]string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Result()
}

func gunzip(t *testing.T, body io.Reader) []byte {
	t.Helper()
	zr, err := gzip.NewReader(body)
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return out
}

func TestStaticGzip_ChunkIsCompressedWhenAccepted(t *testing.T) {
	h := StaticFileHandler(gzipFS())
	for i := 0; i < 2; i++ { // the second read comes from the cache
		res := request(t, h, "GET", "/_next/static/chunks/big-0123abcd.js", map[string]string{"Accept-Encoding": "br, gzip;q=0.8"})
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("status %d encoding %q", res.StatusCode, res.Header.Get("Content-Encoding"))
		}
		if !strings.Contains(res.Header.Get("Vary"), "Accept-Encoding") {
			t.Fatalf("Vary %q", res.Header.Get("Vary"))
		}
		if cc := res.Header.Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
			t.Fatalf("Cache-Control %q", cc)
		}
		if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "javascript") {
			t.Fatalf("Content-Type %q", ct)
		}
		raw, _ := io.ReadAll(res.Body)
		if res.Header.Get("Content-Length") != strconv.Itoa(len(raw)) {
			t.Fatalf("Content-Length %q for %d bytes", res.Header.Get("Content-Length"), len(raw))
		}
		if len(raw)*5 > len(gzipChunk) {
			t.Fatalf("compressed %d of %d bytes", len(raw), len(gzipChunk))
		}
		if got := gunzip(t, bytes.NewReader(raw)); !bytes.Equal(got, gzipChunk) {
			t.Fatal("the compressed chunk does not decode to the file")
		}
	}
}

func TestStaticGzip_PlainWhenNotAccepted(t *testing.T) {
	h := StaticFileHandler(gzipFS())
	for _, ae := range []string{"", "identity", "gzip;q=0", "br"} {
		res := request(t, h, "GET", "/_next/static/chunks/big-0123abcd.js", map[string]string{"Accept-Encoding": ae})
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Encoding") != "" || !bytes.Equal(body, gzipChunk) {
			t.Fatalf("Accept-Encoding %q: status %d encoding %q, %d bytes", ae, res.StatusCode, res.Header.Get("Content-Encoding"), len(body))
		}
		if !strings.Contains(res.Header.Get("Vary"), "Accept-Encoding") {
			t.Fatalf("Accept-Encoding %q: Vary %q", ae, res.Header.Get("Vary"))
		}
	}
}

func TestStaticGzip_RangeSmallAndBinaryStayPlain(t *testing.T) {
	h := StaticFileHandler(gzipFS())
	accept := map[string]string{"Accept-Encoding": "gzip"}

	res := request(t, h, "GET", "/_next/static/chunks/big-0123abcd.js", map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-9"})
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusPartialContent || res.Header.Get("Content-Encoding") != "" || !bytes.Equal(body, gzipChunk[:10]) {
		t.Fatalf("range: status %d encoding %q body %q", res.StatusCode, res.Header.Get("Content-Encoding"), body)
	}
	for _, path := range []string{"/_next/static/chunks/main-abc123.js", "/_next/static/media/logo-99.png"} {
		res := request(t, h, "GET", path, accept)
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Encoding") != "" {
			t.Fatalf("%s: status %d encoding %q", path, res.StatusCode, res.Header.Get("Content-Encoding"))
		}
	}
	if res := request(t, h, "GET", "/_next/static/chunks/missing-1.js", accept); res.StatusCode != http.StatusNotFound {
		t.Fatalf("missing chunk: %d", res.StatusCode)
	}
}

// Pages go through the same encoding and keep their revalidation header.
func TestStaticGzip_PageIsCompressedAndRevalidated(t *testing.T) {
	h := StaticFileHandler(gzipFS())
	res := request(t, h, "GET", "/chat/filip", map[string]string{"Accept-Encoding": "gzip"})
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("status %d encoding %q", res.StatusCode, res.Header.Get("Content-Encoding"))
	}
	if cc := res.Header.Get("Cache-Control"); cc != "no-cache, must-revalidate" {
		t.Fatalf("Cache-Control %q", cc)
	}
	if got := gunzip(t, res.Body); !strings.HasPrefix(string(got), "<!doctype html>") {
		t.Fatalf("page body %q", got[:20])
	}
	head := request(t, h, "HEAD", "/chat/filip", map[string]string{"Accept-Encoding": "gzip"})
	if b, _ := io.ReadAll(head.Body); head.StatusCode != http.StatusOK || len(b) != 0 || head.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("HEAD: status %d encoding %q body %d", head.StatusCode, head.Header.Get("Content-Encoding"), len(b))
	}
}

func TestAcceptsGzip(t *testing.T) {
	for header, want := range map[string]bool{
		"":                    false,
		"gzip":                true,
		"GZIP":                true,
		"deflate, gzip":       true,
		"gzip;q=0":            false,
		"gzip; q=0.0":         false,
		"gzip;q=0.5":          true,
		"*":                   true,
		"br, deflate":         false,
		"identity;q=1, *;q=0": false,
		"*;q=1, gzip;q=0":     false,
		"gzip;q=0, *;q=1":     false,
		"*;q=0, gzip;q=0.5":   true,
		"gzip;q=0.5, *;q=0":   true,
	} {
		req := httptest.NewRequest("GET", "/", nil)
		if header != "" {
			req.Header.Set("Accept-Encoding", header)
		}
		if got := acceptsGzip(req); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", header, got, want)
		}
	}
}

func TestAcceptsGzipAcrossHeaderLines(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Add("Accept-Encoding", "*;q=1")
	req.Header.Add("Accept-Encoding", "gzip;q=0")
	if acceptsGzip(req) {
		t.Fatal("the wildcard overrode the explicit gzip refusal")
	}
}
