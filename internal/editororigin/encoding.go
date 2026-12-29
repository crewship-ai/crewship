package editororigin

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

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
	packaged func([]byte) []byte
	once     sync.Once
	body     atomic.Pointer[[]byte] // nil: serve the file as is
}

// smallerSlot lets one file at a time be compressed harder: it takes seconds of
// a core and some memory, and nobody waits for it.
var smallerSlot = make(chan struct{}, 1)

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
		if out := e.zstd.get(body, compressZstd, compressZstdSmaller); out != nil {
			return "zstd", out
		}
	}
	if acceptsEncoding(r, "gzip") {
		if out := e.gzip.get(body, compressGzip, nil); out != nil {
			return "gzip", out
		}
	}
	return "", body
}

// get returns the compressed file. The first request makes it with compress and,
// for a file of a megabyte or more, starts smaller in the background: an editor
// gets about 15 % shorter for everyone who comes later.
func (e *encodedBody) get(body []byte, compress, smaller func([]byte) []byte) []byte {
	e.once.Do(func() {
		if e.packaged != nil {
			out := e.packaged(body)
			e.packaged = nil
			if out != nil {
				e.body.Store(&out)
				return
			}
		}
		if out := compress(body); len(out) > 0 && len(out) < len(body) {
			e.body.Store(&out)
		}
		fast := e.body.Load()
		if smaller == nil || fast == nil || len(body) < 1<<20 {
			return
		}
		go func() {
			smallerSlot <- struct{}{}
			defer func() { <-smallerSlot }()
			if out := smaller(body); len(out) > 0 && len(out) < len(*fast) {
				e.body.Store(&out)
			}
		}()
	})
	if out := e.body.Load(); out != nil {
		return *out
	}
	return nil
}

// Only retain the bytes we actually verified. The package can change on
// disk after activation. Stream the decode to avoid a second copy of WASM.
// Limit both ordinary and single-segment windows to the browser's 8 MiB.
func verifiedZstd(f fs.File, body []byte) []byte {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() >= int64(len(body)) {
		return nil
	}
	raw := make([]byte, info.Size())
	if _, err := io.ReadFull(f, raw); err != nil {
		return nil
	}
	d, err := zstd.NewReader(bytes.NewReader(raw), zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxWindow(8<<20), zstd.WithDecoderMaxMemory(8<<20))
	if err != nil {
		return nil
	}
	defer d.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(d, int64(len(body))+1))
	want := sha256.Sum256(body)
	if err != nil || n != int64(len(body)) || !bytes.Equal(h.Sum(nil), want[:]) {
		return nil
	}
	return raw
}

func compressZstd(body []byte) []byte { return zstdAt(body, zstd.SpeedDefault) }

func compressZstdSmaller(body []byte) []byte { return zstdAt(body, zstd.SpeedBestCompression) }

func zstdAt(body []byte, level zstd.EncoderLevel) []byte {
	// Browsers accept windows up to 8 MB (RFC 9659).
	w, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(level), zstd.WithWindowSize(8<<20), zstd.WithEncoderConcurrency(1))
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
