package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
)

// Why a chat upload was refused, for the server log. A closed set: the log
// never repeats the answer, a file name or anything else from the request.
const (
	uploadRefusedRole         = "role"
	uploadRefusedNotMember    = "not_workspace_member"
	uploadRefusedRestricted   = "restricted_member"
	uploadRefusedChat         = "chat_not_found"
	uploadRefusedAgentNoCrew  = "agent_without_crew"
	uploadRefusedShareNoCrew  = "share_without_crew"
	uploadRefusedCrewMembers  = "crew_members_only"
	uploadRefusedShareValue   = "invalid_share"
	uploadRefusedFilename     = "invalid_filename"
	uploadRefusedForm         = "invalid_form"
	uploadRefusedFileCount    = "file_count"
	uploadRefusedSize         = "too_large"
	uploadRefusedLargeFile    = "large_file_not_a_workbook"
	uploadRefusedBusy         = "other_large_uploads"
	uploadRefusedDisconnected = "client_disconnected"
)

// uploadRefusalByStatus names a refusal nobody explained.
var uploadRefusalByStatus = map[int]string{
	http.StatusUnauthorized:          "not_signed_in",
	http.StatusForbidden:             "forbidden",
	http.StatusNotFound:              "not_found",
	http.StatusRequestEntityTooLarge: uploadRefusedSize,
}

type uploadRefusalKey struct{}

// uploadRefusal is what the handlers tell the log about one upload.
type uploadRefusal struct {
	reason string
	// member is set once the caller is a member of the workspace. Until then
	// the ids in the path are whatever anyone typed, and are not logged.
	member bool
}

// noteUploadByMember records that the sender of the upload r belongs to the
// workspace. It does nothing for any other request.
func noteUploadByMember(r *http.Request) {
	if note, ok := r.Context().Value(uploadRefusalKey{}).(*uploadRefusal); ok {
		note.member = true
	}
}

// loggableUploadID reports whether id has the shape of our own ids.
func loggableUploadID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// noteUploadRefusal records why the upload r is about to be refused. It does
// nothing for any other request.
func noteUploadRefusal(r *http.Request, reason string) {
	if note, ok := r.Context().Value(uploadRefusalKey{}).(*uploadRefusal); ok {
		note.reason = reason
	}
}

// logRefusedUploads writes one line for each chat upload that was not
// accepted, wherever it was refused. A refusal by the rate limiter or by a
// proxy never gets here.
func logRefusedUploads(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if logger == nil || !chatMultipartUpload(r) {
			next.ServeHTTP(w, r)
			return
		}
		note := new(uploadRefusal)
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), uploadRefusalKey{}, note)))
		status := rec.statusOrDefault()
		if status < 400 {
			return
		}
		reason := note.reason
		if reason == "" {
			reason = uploadRefusalByStatus[status]
		}
		if reason == "" {
			reason = "other"
		}
		attrs := []any{"status", status, "reason", reason}
		// The path has the shape chatMultipartUpload checked.
		agent, tail, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/api/v1/agents/"), "/chats/")
		chat := strings.TrimSuffix(tail, "/attachments")
		if note.member && loggableUploadID(agent) && loggableUploadID(chat) {
			attrs = append(attrs, "agent_id", agent, "chat_id", chat)
		}
		logger.Warn("chat upload refused", attrs...)
	})
}
