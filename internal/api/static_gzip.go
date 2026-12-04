package api

import (
	"bytes"
	"compress/gzip"
	"io/fs"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// staticGzipMinBytes is the smallest file worth compressing: below it the
// gzip header and a round of CPU buy nothing.
const staticGzipMinBytes = 1024

// staticGzipExts are the export's text formats. Images, fonts and media are
// already compressed.
var staticGzipExts = map[string]bool{
	".js": true, ".mjs": true, ".css": true, ".html": true, ".json": true,
	".txt": true, ".svg": true, ".map": true, ".xml": true, ".webmanifest": true,
}

// staticGzip serves the gzip encoding of the web export's text files.
//
// The export is embedded and never changes while the process runs, so each
// file is compressed once, on its first request, and kept. The cache is
// bounded by the export itself: an entry is created only for a regular file
// the caller has already found in the export, never for a requested name.
// The files are the public, static build (no per-user content), so the
// compressed size says nothing about a person's data.
//
// Without this every chunk travelled uncompressed: the chat route alone
// loads about 13 MB of JavaScript.
type staticGzip struct {
	fsys    fs.FS
	entries sync.Map // name -> *staticGzipEntry
}

type staticGzipEntry struct {
	once sync.Once
	body []byte // nil: serve the file as is
}

func newStaticGzip(fsys fs.FS) *staticGzip { return &staticGzip{fsys: fsys} }

// acceptsGzip uses an explicit gzip preference ahead of the wildcard,
// regardless of order or the number of Accept-Encoding header lines.
func acceptsGzip(r *http.Request) bool {
	explicit, wildcard := false, false
	gzipAllowed := true
	for _, header := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(header, ",") {
			coding, params, _ := strings.Cut(part, ";")
			coding = strings.ToLower(strings.TrimSpace(coding))
			if coding != "gzip" && coding != "*" {
				continue
			}
			allowed := true
			if name, value, ok := strings.Cut(params, "="); ok && strings.EqualFold(strings.TrimSpace(name), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				allowed = err == nil && q > 0 && q <= 1
			}
			if coding == "gzip" {
				explicit = true
				gzipAllowed = gzipAllowed && allowed
			} else {
				wildcard = wildcard || allowed
			}
		}
	}
	if explicit {
		return gzipAllowed
	}
	return wildcard
}

// compressible reports whether name is a text format worth compressing.
func (g *staticGzip) compressible(name string) bool {
	return staticGzipExts[strings.ToLower(filepath.Ext(name))]
}

// encoded returns the gzip body of name, or nil when the file is too small,
// does not shrink, or cannot be read. name must be a regular file of the
// export (the caller has stat'ed it).
func (g *staticGzip) encoded(name string) []byte {
	v, _ := g.entries.LoadOrStore(name, &staticGzipEntry{})
	e := v.(*staticGzipEntry)
	e.once.Do(func() {
		data, err := fs.ReadFile(g.fsys, name)
		if err != nil || len(data) < staticGzipMinBytes {
			return
		}
		var buf bytes.Buffer
		zw, err := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
		if err != nil {
			return
		}
		if _, err := zw.Write(data); err != nil || zw.Close() != nil {
			return
		}
		if buf.Len() < len(data) {
			e.body = buf.Bytes()
		}
	})
	return e.body
}

// serve writes the gzip encoding of name and reports whether it did. When it
// does not, the caller serves the file as is; Vary is set either way for a
// compressible file so a shared cache keeps the two encodings apart.
// Range requests are left to the plain path (byte ranges of the file).
func (g *staticGzip) serve(w http.ResponseWriter, r *http.Request, name string) bool {
	if !g.compressible(name) {
		return false
	}
	w.Header().Add("Vary", "Accept-Encoding")
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || r.Header.Get("Range") != "" || !acceptsGzip(r) {
		return false
	}
	body := g.encoded(name)
	if body == nil {
		return false
	}
	ct := mime.TypeByExtension(filepath.Ext(name))
	if ct == "" {
		ct = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Content-Encoding", "gzip")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
	return true
}
