package api

import (
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
)

const (
	maxChatAttachmentBytes = 32 << 20
	maxChatBatchBytes      = 2 * maxChatAttachmentBytes
	chatFormOverhead       = 1 << 20
)

// Only multipart uploads need a larger body. JSON chat starts retain the API cap.
func chatMultipartUpload(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/api/v1/agents/")
	if !ok {
		return false
	}
	agent, tail, ok := strings.Cut(rest, "/chats/")
	if !ok || !chatUploadSegment(agent) {
		return false
	}
	if tail != "start" {
		chat, ok := strings.CutSuffix(tail, "/attachments")
		if !ok || !chatUploadSegment(chat) {
			return false
		}
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && media == "multipart/form-data"
}

func chatUploadSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/%")
}

// Validate every part before creating a chat or publishing the first file.
// The caller removes the temporary files even on later validation failures.
func parseChatMultipart(w http.ResponseWriter, r *http.Request, maxBody int64) bool {
	if r.ContentLength > maxBody {
		replyError(w, http.StatusRequestEntityTooLarge, "chat upload body too large")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, multipart.ErrMessageTooLarge) {
			replyError(w, http.StatusRequestEntityTooLarge, "chat upload body too large")
		} else {
			replyError(w, http.StatusBadRequest, "invalid multipart form")
		}
		return false
	}
	var total int64
	for _, files := range r.MultipartForm.File {
		for _, file := range files {
			total += file.Size
			if file.Size > maxChatAttachmentBytes || total > maxChatBatchBytes {
				_ = r.MultipartForm.RemoveAll()
				replyError(w, http.StatusRequestEntityTooLarge, "chat attachments allow 32 MiB per file and 64 MiB per request")
				return false
			}
		}
	}
	return true
}

// Storage needs the digest before it reserves a row. Allocate once for the
// current file using the size measured by the multipart parser.
func readChatUpload(header *multipart.FileHeader) ([]byte, error) {
	// Enforce the hard ceiling here too, independently of form validation.
	size := header.Size
	if size < 0 || size > maxChatAttachmentBytes {
		return nil, multipart.ErrMessageTooLarge
	}
	f, err := header.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data := make([]byte, size)
	_, err = io.ReadFull(f, data)
	return data, err
}
