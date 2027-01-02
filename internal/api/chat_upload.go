package api

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
)

const (
	maxChatAttachmentBytes = ratelimitcfg.DefaultUploadFileMiB << 20
	maxChatBatchBytes      = 2 * maxChatAttachmentBytes
	chatFormOverhead       = 1 << 20
)

func chatBatchLimit(r *http.Request) int64 {
	return max(maxChatBatchBytes, uploadLimit(r))
}

// Only multipart uploads need a larger body. JSON chat starts retain the API cap.
func chatMultipartUpload(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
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
	tooBig := fmt.Sprintf("chat upload exceeds %d MiB per file or %d MiB for the form", uploadLimit(r)>>20, maxBody>>20)
	if r.ContentLength > maxBody {
		replyError(w, http.StatusRequestEntityTooLarge, tooBig)
		return false
	}
	r.Body = uploadBody(w, http.MaxBytesReader(w, r.Body, maxBody))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, multipart.ErrMessageTooLarge) {
			replyError(w, http.StatusRequestEntityTooLarge, tooBig)
		} else {
			reason := uploadRefusedForm
			if r.Context().Err() != nil {
				reason = uploadRefusedDisconnected
			}
			noteUploadRefusal(r, reason)
			replyError(w, http.StatusBadRequest, "invalid multipart form")
		}
		return false
	}
	var total, ordinary int64
	for _, files := range r.MultipartForm.File {
		for _, file := range files {
			total += file.Size
			if file.Size <= maxChatAttachmentBytes {
				ordinary += file.Size
			}
			if file.Size > uploadLimit(r) || total > chatBatchLimit(r) || ordinary > maxChatBatchBytes {
				_ = r.MultipartForm.RemoveAll()
				replyError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("chat attachments allow %d MiB per file and %d MiB per request", uploadLimit(r)>>20, chatBatchLimit(r)>>20))
				return false
			}
			if file.Size > maxChatAttachmentBytes {
				f, err := file.Open()
				valid := err == nil && validLargeWorkbook(file.Filename, f, file.Size)
				if err == nil {
					_ = f.Close()
				}
				if !valid {
					_ = r.MultipartForm.RemoveAll()
					noteUploadRefusal(r, uploadRefusedLargeFile)
					replyCode(w, 413, "too_large", "Only valid Excel workbooks can exceed 80 MiB.")
					return false
				}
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
	if size < 0 || size > ratelimitcfg.MaxWorkbookMiB<<20 || size > maxChatAttachmentBytes && !workbookFilename(header.Filename) {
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
