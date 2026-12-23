package editororigin

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// An editor is one program of 27 to 53 MB, about a third of that compressed.
// Without compression the first opening of a document waits for all of it.

// encodeMinBytes is the size from which a file is worth compressing.
const encodeMinBytes = 4 << 10

var encodedExts = map[string]bool{".wasm": true, ".js": true, ".mjs": true, ".css": true, ".json": true, ".svg": true}

// encodings holds the compressed forms of one file. Each is made once, for the
// first browser that asks for it, and kept as long as the bundle is.
type encodings struct {
	zstd, gzip encodedBody
}

type encodedBody struct {
	once sync.Once
	body []byte // nil: serve the file as is
}

func newEncodings(name string, body []byte) *encodings {
	if len(body) < encodeMinBytes || !encodedExts[strings.ToLower(path.Ext(name))] {
		return nil
	}
	return &encodings{}
}

// choose returns the encoding this request gets and its body, or "" and body.
func (e *encodings) choose(r *http.Request, body []byte) (string, []byte) {
	if e == nil {
		return "", body
	}
	if acceptsEncoding(r, "zstd") {
		if out := e.zstd.get(body, compressZstd); out != nil {
			return "zstd", out
		}
	}
	if acceptsEncoding(r, "gzip") {
		if out := e.gzip.get(body, compressGzip); out != nil {
			return "gzip", out
		}
	}
	return "", body
}

func (e *encodedBody) get(body []byte, compress func([]byte) []byte) []byte {
	e.once.Do(func() {
		if out := compress(body); len(out) > 0 && len(out) < len(body) {
			e.body = out
		}
	})
	return e.body
}

func compressZstd(body []byte) []byte {
	// Browsers accept windows up to 8 MB (RFC 9659).
	w, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithWindowSize(8<<20))
	if err != nil {
		return nil
	}
	defer func() { _ = w.Close() }()
	return bytes.Clone(w.EncodeAll(body, nil))
}

func compressGzip(body []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write(body); err != nil || w.Close() != nil {
		return nil
	}
	return bytes.Clone(out.Bytes())
}

// acceptsEncoding reports whether the request names coding with a weight above
// zero. A wildcard is not enough: only what a browser names is sent to it.
func acceptsEncoding(r *http.Request, coding string) bool {
	for _, header := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(header, ",") {
			name, params, _ := strings.Cut(part, ";")
			if !strings.EqualFold(strings.TrimSpace(name), coding) {
				continue
			}
			if key, value, ok := strings.Cut(params, "="); ok && strings.EqualFold(strings.TrimSpace(key), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				return err == nil && q > 0 && q <= 1
			}
			return true
		}
	}
	return false
}
