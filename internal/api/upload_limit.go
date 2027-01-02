package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
)

type uploadLimitKey struct{}

// Snapshot the instance policy once per request. The composer learns it on
// normal API responses, including a refusal after an administrator lowers it.
func withUploadLimit(store *ratelimitcfg.Store, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mib := ratelimitcfg.DefaultUploadFileMiB
		if store != nil {
			mib = min(ratelimitcfg.MaxUploadFileMiB, max(1, store.Value(ratelimitcfg.KeyUploadFileMiB)))
		}
		w.Header().Set("X-Crewship-Upload-Limit-MiB", strconv.Itoa(mib))
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			r = r.WithContext(context.WithValue(r.Context(), uploadLimitKey{}, int64(mib)<<20))
		}
		if chatMultipartUpload(r) || fileSaveUpload(r) || entryPhotoUpload(r) || artifactFilesUpload(r) || issueAttachmentUpload(r) {
			n := uploadReservation(r)
			if !reserveUpload(n) {
				noteUploadRefusal(r, uploadRefusedBusy)
				w.Header().Set("Retry-After", "60")
				replyError(w, http.StatusServiceUnavailable, "Other large uploads are in progress. Try again in a minute.")
				return
			}
			defer releaseUpload(n)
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

// An attachment of an issue has its own fixed limit, above the one of an
// ordinary request.
func issueAttachmentUpload(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/api/v1/crews/")
	if !ok {
		return false
	}
	crew, tail, ok := strings.Cut(rest, "/issues/")
	if !ok || !chatUploadSegment(crew) {
		return false
	}
	issue, ok := strings.CutSuffix(tail, "/attachments")
	return ok && chatUploadSegment(issue)
}

// An authenticated upload arrives at the client's pace. The server reads every
// other request within its short ReadTimeout, which an 80 MiB file over an
// ordinary office uplink cannot meet (80 MiB at 2 Mbit/s takes about six
// minutes). The read deadline moves forward while bytes arrive, as for backup
// uploads, and never past an absolute end: 160 MiB at 2 Mbit/s is 11 minutes.
var (
	uploadIdleWindow  = 2 * time.Minute
	uploadTotalWindow = 15 * time.Minute
)

type uploadProgressReader struct {
	body       io.ReadCloser
	controller *http.ResponseController
	end        time.Time
}

func (u *uploadProgressReader) Read(p []byte) (int, error) {
	deadline := time.Now().Add(uploadIdleWindow)
	if deadline.After(u.end) {
		deadline = u.end
	}
	if err := u.controller.SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	return u.body.Read(p)
}

func (u *uploadProgressReader) Close() error { return u.body.Close() }

// uploadBody wraps an upload body that the caller has authorized and capped.
func uploadBody(w http.ResponseWriter, body io.ReadCloser) io.ReadCloser {
	return &uploadProgressReader{body: body, controller: http.NewResponseController(w), end: time.Now().Add(uploadTotalWindow)}
}

// Large uploads are held in memory and on temporary disk while they are
// stored, so the bytes of uploads in flight share one budget: four files at
// the default size. Over it, an upload is refused at once with 503 rather than
// queued behind a connection the server cannot see the end of.
const uploadInFlightBudget = 4 * (ratelimitcfg.DefaultUploadFileMiB << 20)

var uploadInFlight struct {
	sync.Mutex
	bytes int64
}

func reserveUpload(n int64) bool {
	uploadInFlight.Lock()
	defer uploadInFlight.Unlock()
	if uploadInFlight.bytes+n > uploadInFlightBudget {
		return false
	}
	uploadInFlight.bytes += n
	return true
}

func releaseUpload(n int64) {
	uploadInFlight.Lock()
	uploadInFlight.bytes -= n
	uploadInFlight.Unlock()
}

// uploadReservation is what an upload route reserves: the announced length,
// or the most the route accepts when the length is not announced.
func uploadReservation(r *http.Request) int64 {
	most := uploadLimit(r)
	if entryPhotoUpload(r) {
		most = maxEntryPhotoForm
	} else if issueAttachmentUpload(r) {
		most = maxAttachmentBytes + maxAttachmentEnvelope
	} else if artifactFilesUpload(r) {
		most = maxArtifactFilesImportBytes + artifactFilesFormOverhead
	} else if chatMultipartUpload(r) {
		most += chatFormOverhead
		if strings.HasSuffix(r.URL.EscapedPath(), "/chats/start") {
			most = chatBatchLimit(r) + chatFormOverhead
		}
	}
	if r.ContentLength >= 0 && r.ContentLength < most {
		return r.ContentLength
	}
	return most
}

// spoolFileSave receives a Files upload at the client's pace into a private
// temporary file, so the hop to crewshipd, whose IPC server and client allow
// 30 seconds, carries the bytes from local disk. The caller uses closeUploadSpool.
// The body is already capped by BodyCap at the upload limit.
func spoolFileSave(w http.ResponseWriter, r *http.Request) (*os.File, int64, error) {
	r.Body = uploadBody(w, r.Body)
	return spoolUpload(r.Body)
}

// spoolUpload copies body into a private temporary file. The caller uses
// closeUploadSpool.
func spoolUpload(body io.Reader) (*os.File, int64, error) {
	f, err := os.CreateTemp("", "crewship-files-save-*")
	if err != nil {
		return nil, 0, fmt.Errorf("create upload spool: %w", err)
	}
	// Unlink before the first byte. A crash then leaves no named copy,
	// and cleanup must never delete a different file that reused the name.
	if runtime.GOOS != "windows" {
		if err := os.Remove(f.Name()); err != nil {
			_ = f.Close()
			return nil, 0, fmt.Errorf("unlink upload spool: %w", err)
		}
	}
	n, err := io.Copy(f, body)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		closeUploadSpool(f)
		return nil, 0, err
	}
	return f, n, nil
}

func closeUploadSpool(f *os.File) {
	_ = f.Close()
	if runtime.GOOS == "windows" {
		_ = os.Remove(f.Name())
	}
}

// isBodyTooLarge reports an upload refused by its size cap.
func isBodyTooLarge(err error) bool {
	var tooLarge *http.MaxBytesError
	return errors.As(err, &tooLarge)
}
