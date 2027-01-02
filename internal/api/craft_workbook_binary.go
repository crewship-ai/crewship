package api

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

const workbookBinary = "application/octet-stream"

func wantsWorkbookBinary(r *http.Request) bool {
	return r.Header.Get("Accept") == workbookBinary
}

// Keep the metadata and file in one response so a concurrent save cannot
// pair the metadata of one version with the content of another.
func writeWorkbookBinary(w http.ResponseWriter, metadata any, data []byte) {
	meta, err := json.Marshal(metadata)
	if err != nil {
		replyError(w, 500, "cannot encode workbook metadata")
		return
	}
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], uint32(len(meta)))
	w.Header().Set("Content-Type", workbookBinary)
	w.Header().Set("Content-Length", strconv.Itoa(len(prefix)+len(meta)+len(data)))
	w.Header().Set("Cache-Control", "no-store")
	if _, err = w.Write(prefix[:]); err != nil {
		return
	}
	if _, err = w.Write(meta); err != nil {
		return
	}
	_, _ = w.Write(data)
}

func workbookBinaryRequest(r *http.Request) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && media == workbookBinary
}

// Only the metadata is encoded. Never accept a second copy of the file
// from the header, including when a client supplies a differently cased key.
func decodeWorkbookMetadata(r *http.Request, dst any) error {
	headers := r.Header.Values("X-Craft-Metadata")
	if len(headers) != 1 || len(headers[0]) > 16<<10 || len(r.Header.Values("Content-Encoding")) != 0 {
		return errCraftNativeBody
	}
	meta, err := base64.RawURLEncoding.Strict().DecodeString(headers[0])
	if err != nil {
		return errCraftNativeBody
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(meta, &fields) != nil || fields == nil {
		return errCraftNativeBody
	}
	for k := range fields {
		if strings.EqualFold(k, "bytes") {
			return errCraftNativeBody
		}
	}
	dec := json.NewDecoder(bytes.NewReader(meta))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

// Allocate once for a known length and enforce the cap even on chunked input.
func readWorkbookBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	if r.ContentLength > limit {
		replyCode(w, 413, "too_large", "workbook exceeds the file size limit")
		return nil, false
	}
	reader := http.MaxBytesReader(w, r.Body, limit)
	// Keep each idle window inside the storage reservation, including any
	// shorter deadline inherited from the request.
	if end, ok := r.Context().Deadline(); ok {
		reader = &uploadProgressReader{body: reader, controller: http.NewResponseController(w), end: end}
	}
	var data []byte
	var err error
	if r.ContentLength > 0 {
		data = make([]byte, r.ContentLength)
		_, err = io.ReadFull(reader, data)
		if err == nil {
			var tail [1]byte
			if n, e := reader.Read(tail[:]); n != 0 || e != io.EOF {
				err = errCraftNativeBody
			}
		}
	} else {
		data, err = io.ReadAll(reader)
	}
	if isBodyTooLarge(err) {
		replyCode(w, 413, "too_large", "workbook exceeds the file size limit")
		return nil, false
	}
	if err != nil || len(data) == 0 {
		replyError(w, 400, "incomplete workbook upload")
		return nil, false
	}
	return data, true
}

// Unknown lengths reserve the whole permitted file until publication.
func admitWorkbookBody(w http.ResponseWriter, r *http.Request, limit int64) (int64, bool) {
	n := r.ContentLength
	if n < 0 {
		n = limit
	}
	if n > limit {
		replyCode(w, 413, "too_large", "workbook exceeds the file size limit")
		return 0, false
	}
	if n == 0 {
		replyError(w, 400, "empty workbook upload")
		return 0, false
	}
	if !reserveUpload(n) {
		w.Header().Set("Retry-After", "60")
		replyError(w, 503, "Other large uploads are in progress. Try again in a minute.")
		return 0, false
	}
	return n, true
}
