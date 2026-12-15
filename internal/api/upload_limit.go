package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"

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
