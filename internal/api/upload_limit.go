package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
)

type uploadLimitKey struct{}

// Snapshot the instance policy once per request. The composer learns it on
// normal API responses, including a refusal after an administrator lowers it.
func withUploadLimit(store *ratelimitcfg.Store, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mib := ratelimitcfg.MaxUploadFileMiB
		if store != nil {
			mib = min(mib, max(1, store.Value(ratelimitcfg.KeyUploadFileMiB)))
		}
		w.Header().Set("X-Crewship-Upload-Limit-MiB", strconv.Itoa(mib))
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			r = r.WithContext(context.WithValue(r.Context(), uploadLimitKey{}, int64(mib)<<20))
		}
		next.ServeHTTP(w, r)
	})
}

func uploadLimit(r *http.Request) int64 {
	if n, ok := r.Context().Value(uploadLimitKey{}).(int64); ok {
		return n
	}
	return maxChatAttachmentBytes
}

// Both Files routes stream one raw file. No multipart overhead applies here.
func fileSaveUpload(r *http.Request) bool {
	if r.Method != http.MethodPut {
		return false
	}
	path := r.URL.EscapedPath()
	for _, prefix := range []string{"/api/v1/agents/", "/api/v1/crews/"} {
		if rest, ok := strings.CutPrefix(path, prefix); ok {
			id, ok := strings.CutSuffix(rest, "/files/save")
			return ok && chatUploadSegment(id)
		}
	}
	return false
}

// uploadReadWindow is how long an authenticated upload may take to arrive.
// The server reads every other request within its short ReadTimeout, which an
// 80 MiB file over an ordinary office uplink cannot meet: 80 MiB at 2 Mbit/s
// takes about six minutes. The size limit, not this window, bounds the body.
const uploadReadWindow = 15 * time.Minute

// extendUploadRead lifts the connection read deadline for the body of this
// one request. Callers have already authenticated the request.
func extendUploadRead(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(uploadReadWindow))
}

// spoolFileSave receives a Files upload at the client's pace into a private
// temporary file, so the hop to crewshipd, whose IPC server and client allow
// 30 seconds, carries the bytes from local disk. The caller closes and
// removes the file. The body is already capped by BodyCap at the upload limit.
func spoolFileSave(w http.ResponseWriter, r *http.Request) (*os.File, int64, error) {
	extendUploadRead(w)
	f, err := os.CreateTemp("", "crewship-files-save-*")
	if err != nil {
		return nil, 0, fmt.Errorf("create upload spool: %w", err)
	}
	n, err := io.Copy(f, r.Body)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, 0, err
	}
	return f, n, nil
}

// isBodyTooLarge reports an upload refused by its size cap.
func isBodyTooLarge(err error) bool {
	var tooLarge *http.MaxBytesError
	return errors.As(err, &tooLarge)
}
