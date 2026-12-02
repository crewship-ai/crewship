package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
)

// RestrictedTextExecutor is host-owned; public requests cannot install builders,
// runtime plans, handles, identities, provider models or token limits.
type RestrictedTextExecutor interface {
	Execute(context.Context, string, string, string, string, func(string, string) error) error
	ExecuteRun(context.Context, string, string, string, string, func(string, string) error) error
}

// RestrictedProjectFileExecutor is implemented only by host-owned native
// dispatchers. A text adapter cannot silently reinterpret a source selection.
type RestrictedProjectFileExecutor interface {
	ExecuteWithProjectFiles(context.Context, string, string, string, string, []string, func(string, string) error) error
	ExecuteRunWithProjectFiles(context.Context, string, string, string, string, []string, func(string, string) error) error
}

// SetRestrictedTextRunner is called once during bootstrap, before serving.
func (r *Router) SetRestrictedTextRunner(executor RestrictedTextExecutor) {
	r.restrictedText = executor
}

func WithRestrictedTextRunner(executor RestrictedTextExecutor) RouterOption {
	return func(r *Router) { r.restrictedText = executor }
}

func (r *Router) restrictedTextRun(w http.ResponseWriter, req *http.Request) {
	r.restrictedTextExecute(w, req, false)
}
func (r *Router) restrictedCLIRun(w http.ResponseWriter, req *http.Request) {
	r.restrictedTextExecute(w, req, true)
}
func (r *Router) restrictedTextExecute(w http.ResponseWriter, req *http.Request, runOperation bool) {
	user := UserFromContext(req.Context())
	workspace := WorkspaceIDFromContext(req.Context())
	if user == nil || workspace == "" {
		replyError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if r.restrictedText == nil {
		replyError(w, http.StatusServiceUnavailable, "restricted text runtime unavailable")
		return
	}
	var body struct {
		Content             string   `json:"content"`
		ProjectFileVersions []string `json:"project_file_versions,omitempty"`
	}
	req.Body = http.MaxBytesReader(w, req.Body, 128<<10)
	decoder := json.NewDecoder(req.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF || body.Content == "" || len(body.Content) > 32768 || len(body.ProjectFileVersions) > 16 {
		replyError(w, http.StatusBadRequest, "invalid text request")
		return
	}
	controller := http.NewResponseController(w)
	started := false
	// A chat run outlives its viewer (chat recovery, PRD 6.0 O4): once the
	// person leaves the conversation, reloads or loses the connection, frames
	// are no longer delivered but the run continues and saves its reply. A
	// credential that ends on its own account (revoked, failed revalidation,
	// expired) while the viewer is attached still stops the run, as before.
	// The CLI run keeps its request-bound lifetime: interrupting the command
	// is how a terminal user stops it.
	detachable := !runOperation
	detached := false
	send := func(kind, text string) error {
		if detached {
			return nil
		}
		if !auth.StreamCredentialCurrent(req.Context()) {
			if !detachable || auth.StreamCredentialRevoked(req.Context()) {
				return context.Canceled
			}
			detached = true
			return nil
		}
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Accel-Buffering", "no")
			started = true
		}
		if err := controller.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		data, _ := json.Marshal(map[string]string{"type": kind, "text": text})
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			if !detachable {
				return err
			}
			detached = true
			return nil
		}
		if err := controller.Flush(); err != nil {
			if !detachable {
				return err
			}
			detached = true
		}
		return nil
	}
	var origin string
	if r.db.QueryRowContext(req.Context(), `SELECT COALESCE(origin,'CHAT') FROM chats WHERE id=? AND workspace_id=?`, req.PathValue("chatId"), workspace).Scan(&origin) != nil || origin == "ROUTINE" {
		replyError(w, http.StatusForbidden, "restricted text run denied or unavailable")
		return
	}
	execute := r.restrictedText.Execute
	if runOperation {
		execute = r.restrictedText.ExecuteRun
	}
	if len(body.ProjectFileVersions) != 0 {
		native, ok := r.restrictedText.(RestrictedProjectFileExecutor)
		if !ok {
			replyError(w, http.StatusBadRequest, "project source selection requires a native runtime")
			return
		}
		execute = func(ctx context.Context, user, workspace, chat, input string, emit func(string, string) error) error {
			if runOperation {
				return native.ExecuteRunWithProjectFiles(ctx, user, workspace, chat, input, body.ProjectFileVersions, emit)
			}
			return native.ExecuteWithProjectFiles(ctx, user, workspace, chat, input, body.ProjectFileVersions, emit)
		}
	}
	// Detach the run from the request: a closed tab or a reload must not
	// cancel it. Only the explicit Stop (restricted_run_registry.go) or a
	// failed access recheck inside the runtime ends it early.
	runCtx := req.Context()
	if detachable {
		key := restrictedRunKey{workspace, req.PathValue("chatId"), user.ID}
		ctx, cancelRun := context.WithCancelCause(context.WithoutCancel(req.Context()))
		defer cancelRun(nil)
		entry, admitted := r.restrictedRuns.begin(key, cancelRun)
		if !admitted {
			replyErrorCode(w, http.StatusConflict, "a message is already being processed", "run_in_progress", "")
			return
		}
		defer r.restrictedRuns.end(key, entry)
		runCtx = ctx
	}
	err := execute(runCtx, user.ID, workspace, req.PathValue("chatId"), body.Content, send)
	if err != nil {
		// No error frame after revocation: it would itself be output delivery.
		if !started && auth.StreamCredentialCurrent(req.Context()) {
			replyError(w, http.StatusForbidden, "restricted text run denied or unavailable")
		}
		return
	}
}

func (r *Router) executionProfile(w http.ResponseWriter, req *http.Request) {
	user := UserFromContext(req.Context())
	workspace := WorkspaceIDFromContext(req.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	ok, err := chataudience.CanReadInWorkspace(req.Context(), r.db, req.PathValue("chatId"), user.ID, workspace)
	if !ok && err == nil {
		var one int
		err = r.db.QueryRowContext(req.Context(), `SELECT 1 FROM chats c JOIN live_access_grants g ON g.agent_id=c.agent_id AND g.resource_kind='agent' AND g.operation='run' JOIN workspace_members wm ON wm.id=g.member_id AND wm.workspace_id=c.workspace_id AND wm.user_id=? WHERE c.id=? AND c.workspace_id=? AND c.created_by=? AND c.visibility='private'`, user.ID, req.PathValue("chatId"), workspace, user.ID).Scan(&one)
		ok = err == nil
	}
	if err != nil || !ok {
		replyError(w, http.StatusNotFound, "chat not found")
		return
	}
	member, err := (access.Store{DB: r.db}).Membership(req.Context(), user.ID, workspace)
	if err != nil {
		replyError(w, http.StatusForbidden, "execution unavailable")
		return
	}
	var visibility string
	if err = r.db.QueryRowContext(req.Context(), `SELECT visibility FROM chats WHERE id=? AND workspace_id=?`, req.PathValue("chatId"), workspace).Scan(&visibility); err != nil {
		replyError(w, http.StatusNotFound, "chat not found")
		return
	}
	writeJSON(w, http.StatusOK, restrictedChatModeResponse{Mode: member.Mode, Audience: visibility})
}
