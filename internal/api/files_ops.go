package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/crewship-ai/crewship/internal/files/authz"
)

// Folder operations, trash and activity on a crew's files. Every operation is
// decided by internal/files/authz on each item it touches: a move needs
// Organize on the source and Write where it lands, a copy Read and Write, a
// restore Write on today's destination. What happened is recorded in
// crew_file_events with who did it and through which door; a request repeated
// with the same Idempotency-Key after a lost answer returns the first answer
// and records nothing twice.

const maxFileOpBody = 64 << 10

// fileSource names the door a request came through.
func fileSource(r *http.Request) string {
	if r.Context().Value(ctxTokenScopes) != nil {
		return "cli"
	}
	return "web"
}

// replayed answers a request whose Idempotency-Key already completed.
func (h *ProxyHandler) replayed(w http.ResponseWriter, r *http.Request, crewID string) bool {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	user := UserFromContext(r.Context())
	if key == "" || user == nil {
		return false
	}
	var status sql.NullInt64
	var body sql.NullString
	err := h.db.QueryRowContext(r.Context(),
		`SELECT status, response FROM crew_file_events WHERE crew_id = ? AND actor_user_id = ? AND idempotency_key = ?`,
		crewID, user.ID, key).Scan(&status, &body)
	if err != nil {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Idempotent-Replayed", "true")
	code := http.StatusOK
	if status.Valid && status.Int64 > 0 {
		code = int(status.Int64)
	}
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body.String)
	return true
}

// recordFileEvent writes one activity row. A failure to record never undoes
// what was done; it is logged.
func (h *ProxyHandler) recordFileEvent(r *http.Request, crewID, action, from, to string, status int, response []byte) {
	var actor any
	if u := UserFromContext(r.Context()); u != nil {
		actor = u.ID
	}
	var idem any
	if k := strings.TrimSpace(r.Header.Get("Idempotency-Key")); k != "" {
		idem = k
	}
	var toPath any
	if to != "" {
		toPath = to
	}
	_, err := h.db.ExecContext(r.Context(),
		`INSERT INTO crew_file_events (id, workspace_id, crew_id, action, path, to_path, actor_user_id, source, idempotency_key, status, response)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		generateCUID(), WorkspaceIDFromContext(r.Context()), crewID, action, from, toPath, actor, fileSource(r), idem, status, string(response))
	if err != nil {
		h.logger.Warn("crew file event not recorded", "crew_id", crewID, "action", action, "error", err)
	}
}

// ipcDo sends one request to crewshipd with the given headers copied from r.
func (h *ProxyHandler) ipcDo(ctx context.Context, method, p string, body io.Reader, r *http.Request, headers ...string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://crewshipd"+p, body)
	if err != nil {
		return nil, err
	}
	for _, name := range headers {
		if v := r.Header.Get(name); v != "" {
			req.Header.Set(name, v)
		}
	}
	return h.client.Do(req)
}

// ipcDoSized is ipcDo with a body of known length.
func (h *ProxyHandler) ipcDoSized(ctx context.Context, method, p string, body io.Reader, size int64, r *http.Request, headers ...string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://crewshipd"+p, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	for _, name := range headers {
		if v := r.Header.Get(name); v != "" {
			req.Header.Set(name, v)
		}
	}
	return h.client.Do(req)
}

// relay writes crewshipd's answer and records the event when it succeeded.
func (h *ProxyHandler) relay(w http.ResponseWriter, r *http.Request, resp *http.Response, crewID, action, from, to string) {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 300 {
		h.recordFileEvent(r, crewID, action, from, to, resp.StatusCode, body)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

// crewFileGate loads the crew and the caller's file access.
func (h *ProxyHandler) crewFileGate(w http.ResponseWriter, r *http.Request) (string, *fileAccess, bool) {
	crewID := r.PathValue("crewId")
	found, err := crewExists(r.Context(), h.db, crewID, WorkspaceIDFromContext(r.Context()))
	if err != nil {
		replyInternalError(w, h.logger, "crew exists check", err)
		return "", nil, false
	}
	if !found {
		replyError(w, http.StatusNotFound, "Crew not found")
		return "", nil, false
	}
	fa, ok := requireFileReach(w, r, h.db, crewID)
	return crewID, fa, ok
}

// contentPathParam normalises a content-route path from a body or query.
func contentPathParam(w http.ResponseWriter, crewID, p string) (string, bool) {
	if strings.TrimSpace(p) == "" {
		replyError(w, http.StatusBadRequest, "path is required")
		return "", false
	}
	clean, ok := normalizeRequestPath(p)
	if !ok {
		replyError(w, http.StatusBadRequest, "Invalid file path")
		return "", false
	}
	key := contentKey(crewID, clean)
	if authz.Classify(crewID, key).Kind == authz.Outside {
		replyError(w, http.StatusBadRequest, "Invalid file path")
		return "", false
	}
	return key, true
}

// ipcPath is a storage key as crewshipd's content routes take it.
func ipcPath(crewID, key string) string {
	if rest, ok := strings.CutPrefix(key, "crews/"+crewID+"/"); ok {
		return rest
	}
	return key
}

// CrewFileMkdir serves POST /api/v1/crews/{crewId}/files/mkdir {"path"}.
func (h *ProxyHandler) CrewFileMkdir(w http.ResponseWriter, r *http.Request) {
	crewID, fa, ok := h.crewFileGate(w, r)
	if !ok || h.replayed(w, r, crewID) {
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := readJSONBounded(r, &body, maxFileOpBody); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	key, ok := contentPathParam(w, crewID, body.Path)
	if !ok || !fa.require(w, authz.Write, key, true) {
		return
	}
	resp, err := h.ipcPost(r.Context(), fmt.Sprintf("/crews/%s/files/mkdir?path=%s", url.PathEscape(crewID), url.QueryEscape(ipcPath(crewID, key))), nil)
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to create the folder")
		return
	}
	h.relay(w, r, resp, crewID, "mkdir", key, "")
}

// CrewFileMove serves POST /api/v1/crews/{crewId}/files/move
// {"from", "to", "copy"?}. If-Match binds a move to the version seen.
func (h *ProxyHandler) CrewFileMove(w http.ResponseWriter, r *http.Request) {
	crewID, fa, ok := h.crewFileGate(w, r)
	if !ok || h.replayed(w, r, crewID) {
		return
	}
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
		Copy bool   `json:"copy"`
	}
	if err := readJSONBounded(r, &body, maxFileOpBody); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	from, ok := contentPathParam(w, crewID, body.From)
	if !ok {
		return
	}
	to, ok := contentPathParam(w, crewID, body.To)
	if !ok {
		return
	}
	srcAction, action := authz.Organize, "move"
	if body.Copy {
		srcAction, action = authz.Read, "copy"
	} else if path.Dir(from) == path.Dir(to) {
		action = "rename"
	}
	if !refuseGuardedFolder(w, crewID, from, to) {
		return
	}
	if !fa.require(w, srcAction, from, true) || !fa.require(w, authz.Write, to, true) {
		return
	}
	q := fmt.Sprintf("/crews/%s/files/move?from=%s&to=%s", url.PathEscape(crewID), url.QueryEscape(ipcPath(crewID, from)), url.QueryEscape(ipcPath(crewID, to)))
	if body.Copy {
		q += "&copy=true"
	}
	resp, err := h.ipcDo(r.Context(), http.MethodPost, q, nil, r, "If-Match")
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to move the file")
		return
	}
	h.relay(w, r, resp, crewID, action, from, to)
}

// trashKeyFor is where an item goes in its tree's trash.
func trashKeyFor(crewID, key, id string) string {
	name := path.Base(key)
	if strings.HasPrefix(key, "crews/"+crewID+"/shared/") {
		return "crews/" + crewID + "/shared/.trash/" + id + "/" + name
	}
	return crewID + "/.trash/" + id + "/" + name
}

// CrewFileTrash serves POST /api/v1/crews/{crewId}/files/trash {"path"}:
// move to the trash, restorable by those who may write where it was.
func (h *ProxyHandler) CrewFileTrash(w http.ResponseWriter, r *http.Request) {
	crewID, fa, ok := h.crewFileGate(w, r)
	if !ok || h.replayed(w, r, crewID) {
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := readJSONBounded(r, &body, maxFileOpBody); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	key, ok := contentPathParam(w, crewID, body.Path)
	if !ok || !refuseGuardedFolder(w, crewID, key, "") || !fa.require(w, authz.Organize, key, true) {
		return
	}
	if strings.EqualFold(path.Base(key), ".trash") {
		replyError(w, http.StatusBadRequest, "Invalid file path")
		return
	}
	// The size and kind for the trash list, as the item is now.
	var isDir bool
	var size int64
	if st, err := h.ipcGet(r.Context(), fmt.Sprintf("/crews/%s/files/stat?path=%s", url.PathEscape(crewID), url.QueryEscape(ipcPath(crewID, key)))); err == nil {
		var info struct {
			IsDir bool  `json:"is_dir"`
			Size  int64 `json:"size"`
		}
		if st.StatusCode == http.StatusNotFound {
			st.Body.Close()
			replyError(w, http.StatusNotFound, "File not found")
			return
		}
		_ = json.NewDecoder(st.Body).Decode(&info)
		st.Body.Close()
		isDir, size = info.IsDir, info.Size
	}
	id := generateCUID()
	dest := trashKeyFor(crewID, key, id)
	q := fmt.Sprintf("/crews/%s/files/move?from=%s&to=%s&trash=true", url.PathEscape(crewID), url.QueryEscape(ipcPath(crewID, key)), url.QueryEscape(ipcPath(crewID, dest)))
	resp, err := h.ipcDo(r.Context(), http.MethodPost, q, nil, r, "If-Match")
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to move the file to the trash")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		h.proxyJSON(w, resp)
		return
	}
	var deletedBy any
	if u := UserFromContext(r.Context()); u != nil {
		deletedBy = u.ID
	}
	if _, err := h.db.ExecContext(r.Context(),
		`INSERT INTO crew_file_trash (id, workspace_id, crew_id, original_path, trash_path, name, is_dir, size, deleted_by)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, WorkspaceIDFromContext(r.Context()), crewID, key, dest, path.Base(key), isDir, size, deletedBy); err != nil {
		replyInternalError(w, h.logger, "record trashed crew file", err)
		return
	}
	out, _ := json.Marshal(map[string]any{"status": "trashed", "id": id, "path": key})
	h.recordFileEvent(r, crewID, "trash", key, "", http.StatusOK, out)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

type trashItem struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	OriginalPath string   `json:"original_path"`
	IsDir        bool     `json:"is_dir"`
	Size         int64    `json:"size"`
	DeletedBy    *string  `json:"deleted_by,omitempty"`
	DeletedAt    string   `json:"deleted_at"`
	Actions      []string `json:"actions"`
	trashPath    string
}

// trashPlace is a trashed item's place for the decision: the trash, owned by
// the agent whose home it came from, inside the audience of the chat it
// belonged to.
func (fa *fileAccess) trashDecision(a authz.Action, it trashItem) (authz.Decision, error) {
	orig, err := fa.place(it.OriginalPath, it.IsDir)
	if err != nil {
		return authz.Decision{}, err
	}
	if fa.grantOnly() && !fa.underGrant(it.OriginalPath) {
		return authz.Decision{Code: authz.CodeNotFound, Reason: "File not found"}, nil
	}
	if (orig.Kind == authz.ChatAttachments || orig.Kind == authz.Runs) && !orig.InAudience {
		return authz.Decision{Code: authz.CodeNotFound, Reason: "File not found"}, nil
	}
	return authz.Decide(fa.principal(it.OriginalPath), a, authz.Place{Kind: authz.Trash, Agent: orig.Agent}), nil
}

func (h *ProxyHandler) loadTrashItem(w http.ResponseWriter, r *http.Request, crewID string) (trashItem, bool) {
	var it trashItem
	var deletedBy sql.NullString
	err := h.db.QueryRowContext(r.Context(),
		`SELECT id, name, original_path, trash_path, is_dir, size, deleted_by, deleted_at FROM crew_file_trash WHERE id = ? AND crew_id = ? AND workspace_id = ?`,
		r.PathValue("trashId"), crewID, WorkspaceIDFromContext(r.Context())).
		Scan(&it.ID, &it.Name, &it.OriginalPath, &it.trashPath, &it.IsDir, &it.Size, &deletedBy, &it.DeletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Not in the trash")
		return it, false
	}
	if err != nil {
		replyInternalError(w, h.logger, "load trashed crew file", err)
		return it, false
	}
	if deletedBy.Valid {
		it.DeletedBy = &deletedBy.String
	}
	return it, true
}

// CrewFileTrashList serves GET /api/v1/crews/{crewId}/files/trash.
func (h *ProxyHandler) CrewFileTrashList(w http.ResponseWriter, r *http.Request) {
	crewID, fa, ok := h.crewFileGate(w, r)
	if !ok {
		return
	}
	rows, err := h.db.QueryContext(r.Context(),
		`SELECT id, name, original_path, trash_path, is_dir, size, deleted_by, deleted_at FROM crew_file_trash
		 WHERE crew_id = ? AND workspace_id = ? ORDER BY deleted_at DESC LIMIT 500`, crewID, WorkspaceIDFromContext(r.Context()))
	if err != nil {
		replyInternalError(w, h.logger, "list crew file trash", err)
		return
	}
	defer rows.Close()
	var items []trashItem
	for rows.Next() {
		var it trashItem
		var deletedBy sql.NullString
		if err := rows.Scan(&it.ID, &it.Name, &it.OriginalPath, &it.trashPath, &it.IsDir, &it.Size, &deletedBy, &it.DeletedAt); err != nil {
			replyInternalError(w, h.logger, "scan crew file trash", err)
			return
		}
		if deletedBy.Valid {
			it.DeletedBy = &deletedBy.String
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "list crew file trash", err)
		return
	}
	out := []trashItem{}
	for _, it := range items {
		it.Actions = []string{}
		for _, a := range []authz.Action{authz.Read, authz.Restore, authz.Purge} {
			d, err := fa.trashDecision(a, it)
			if err != nil {
				replyInternalError(w, h.logger, "decide crew file trash", err)
				return
			}
			if d.Allow {
				it.Actions = append(it.Actions, string(a))
			}
		}
		if len(it.Actions) > 0 && it.Actions[0] == string(authz.Read) {
			out = append(out, it)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// CrewFileRestore serves POST /api/v1/crews/{crewId}/files/trash/{trashId}/restore
// {"to"?}: back where it was, or to "to". A taken name is 409; the client
// offers Keep both (a new name) or Skip.
func (h *ProxyHandler) CrewFileRestore(w http.ResponseWriter, r *http.Request) {
	crewID, fa, ok := h.crewFileGate(w, r)
	if !ok || h.replayed(w, r, crewID) {
		return
	}
	it, ok := h.loadTrashItem(w, r, crewID)
	if !ok {
		return
	}
	var body struct {
		To string `json:"to"`
	}
	if r.ContentLength != 0 {
		if err := readJSONBounded(r, &body, maxFileOpBody); err != nil {
			replyError(w, http.StatusBadRequest, "Invalid request body")
			return
		}
	}
	dest := it.OriginalPath
	if body.To != "" {
		var ok bool
		if dest, ok = contentPathParam(w, crewID, body.To); !ok {
			return
		}
	}
	d, err := fa.trashDecision(authz.Restore, it)
	if err != nil {
		replyInternalError(w, h.logger, "decide crew file restore", err)
		return
	}
	if !d.Allow {
		replyFileDecision(w, d)
		return
	}
	// Restoring needs the right to write where it lands, today.
	// A folder trashed before folders were guarded must not come back whole
	// to another place either.
	guardedFrom := ""
	if it.IsDir {
		guardedFrom = it.OriginalPath
	}
	if !refuseGuardedFolder(w, crewID, guardedFrom, dest) || !fa.require(w, authz.Write, dest, it.IsDir) {
		return
	}
	q := fmt.Sprintf("/crews/%s/files/move?from=%s&to=%s", url.PathEscape(crewID), url.QueryEscape(ipcPath(crewID, it.trashPath)), url.QueryEscape(ipcPath(crewID, dest)))
	resp, err := h.ipcPost(r.Context(), q, nil)
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to restore the file")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		h.proxyJSON(w, resp)
		return
	}
	if _, err := h.db.ExecContext(r.Context(), `DELETE FROM crew_file_trash WHERE id = ?`, it.ID); err != nil {
		replyInternalError(w, h.logger, "clear restored crew file", err)
		return
	}
	out, _ := json.Marshal(map[string]any{"status": "restored", "path": dest})
	h.recordFileEvent(r, crewID, "restore", it.OriginalPath, dest, http.StatusOK, out)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

// CrewFilePurge serves DELETE /api/v1/crews/{crewId}/files/trash/{trashId}:
// delete for good, a manager's.
func (h *ProxyHandler) CrewFilePurge(w http.ResponseWriter, r *http.Request) {
	crewID, fa, ok := h.crewFileGate(w, r)
	if !ok {
		return
	}
	it, ok := h.loadTrashItem(w, r, crewID)
	if !ok {
		return
	}
	d, err := fa.trashDecision(authz.Purge, it)
	if err != nil {
		replyInternalError(w, h.logger, "decide crew file purge", err)
		return
	}
	if !d.Allow {
		replyFileDecision(w, d)
		return
	}
	// The trash entry's folder (<trash>/<id>), so nothing is left behind.
	resp, err := h.ipcDelete(r.Context(), fmt.Sprintf("/crews/%s/files/delete?path=%s", url.PathEscape(crewID), url.QueryEscape(ipcPath(crewID, path.Dir(it.trashPath)))))
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to delete the file")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		h.proxyJSON(w, resp)
		return
	}
	if _, err := h.db.ExecContext(r.Context(), `DELETE FROM crew_file_trash WHERE id = ?`, it.ID); err != nil {
		replyInternalError(w, h.logger, "clear purged crew file", err)
		return
	}
	h.recordFileEvent(r, crewID, "purge", it.OriginalPath, "", http.StatusNoContent, nil)
	w.WriteHeader(http.StatusNoContent)
}

type fileEventView struct {
	ID        string  `json:"id"`
	Action    string  `json:"action"`
	Path      string  `json:"path"`
	To        *string `json:"to,omitempty"`
	ActorKind string  `json:"actor_kind"`
	Actor     string  `json:"actor,omitempty"`
	ActorName string  `json:"actor_name,omitempty"`
	Source    string  `json:"source"`
	RunID     string  `json:"run_id,omitempty"`
	At        string  `json:"at"`
}

// CrewFileActivity serves GET /api/v1/crews/{crewId}/files/activity?path=…:
// what people and scripts did (crew_file_events) and what agents wrote (the
// run journal's file.written), newest first, each row shown only to those who
// may read the item it names.
func (h *ProxyHandler) CrewFileActivity(w http.ResponseWriter, r *http.Request) {
	crewID, fa, ok := h.crewFileGate(w, r)
	if !ok {
		return
	}
	prefix := ""
	if p := r.URL.Query().Get("path"); p != "" {
		key, ok := contentPathParam(w, crewID, p)
		if !ok {
			return
		}
		prefix = key
	}
	under := func(k string) bool { return prefix == "" || k == prefix || strings.HasPrefix(k, prefix+"/") }
	var out []fileEventView
	rows, err := h.db.QueryContext(r.Context(),
		`SELECT e.id, e.action, e.path, e.to_path, COALESCE(e.actor_user_id, ''), COALESCE(u.full_name, u.email, ''), e.source, e.created_at
		 FROM crew_file_events e LEFT JOIN users u ON u.id = e.actor_user_id
		 WHERE e.crew_id = ? AND e.workspace_id = ? ORDER BY e.created_at DESC LIMIT 500`, crewID, WorkspaceIDFromContext(r.Context()))
	if err != nil {
		replyInternalError(w, h.logger, "list crew file activity", err)
		return
	}
	for rows.Next() {
		var ev fileEventView
		var to sql.NullString
		if err := rows.Scan(&ev.ID, &ev.Action, &ev.Path, &to, &ev.Actor, &ev.ActorName, &ev.Source, &ev.At); err != nil {
			rows.Close()
			replyInternalError(w, h.logger, "scan crew file activity", err)
			return
		}
		ev.ActorKind = "person"
		if to.Valid {
			ev.To = &to.String
		}
		out = append(out, ev)
	}
	rows.Close()
	// Agent writes, from the run journal.
	jrows, err := h.db.QueryContext(r.Context(),
		`SELECT id, COALESCE(actor_id, ''), COALESCE(trace_id, ''), COALESCE(payload, ''), ts FROM journal_entries
		 WHERE crew_id = ? AND workspace_id = ? AND entry_type = 'file.written' ORDER BY ts DESC LIMIT 500`, crewID, WorkspaceIDFromContext(r.Context()))
	if err == nil {
		for jrows.Next() {
			var id, actor, run, payload, at string
			if jrows.Scan(&id, &actor, &run, &payload, &at) != nil {
				continue
			}
			var p struct {
				Path string `json:"path"`
				Op   string `json:"op"`
			}
			if json.Unmarshal([]byte(payload), &p) != nil || p.Path == "" {
				continue
			}
			action := map[string]string{"file_created": "create", "file_modified": "write", "file_deleted": "delete"}[p.Op]
			if action == "" {
				action = "write"
			}
			out = append(out, fileEventView{
				ID: id, Action: action, Path: crewID + "/" + strings.TrimPrefix(p.Path, "/"),
				ActorKind: "agent", Actor: actor, Source: "agent", RunID: run, At: at,
			})
		}
		jrows.Close()
	} else {
		h.logger.Debug("agent file activity unavailable", "crew_id", crewID, "error", err)
	}
	// An event is shown only to someone who may read every item it names: a
	// move or copy names both ends, so one across a grant or into a private
	// place stays hidden from whoever sees only one side. Read is decided by
	// path, so a removed item is judged by where it was.
	readable := func(key string) (bool, error) {
		d, err := fa.decide(authz.Read, key, false)
		return d.Allow, err
	}
	visible := []fileEventView{}
	for _, ev := range out {
		if !under(ev.Path) && (ev.To == nil || !under(*ev.To)) {
			continue
		}
		ok, err := readable(ev.Path)
		if err == nil && ok && ev.To != nil {
			ok, err = readable(*ev.To)
		}
		if err != nil {
			replyInternalError(w, h.logger, "decide crew file activity", err)
			return
		}
		if ok {
			visible = append(visible, ev)
		}
	}
	sortEventsNewestFirst(visible)
	if len(visible) > 200 {
		visible = visible[:200]
	}
	writeJSON(w, http.StatusOK, visible)
}

func sortEventsNewestFirst(evs []fileEventView) {
	for i := 1; i < len(evs); i++ {
		for j := i; j > 0 && evs[j].At > evs[j-1].At; j-- {
			evs[j], evs[j-1] = evs[j-1], evs[j]
		}
	}
}

// saveWithEvent forwards a save to crewshipd with the version headers and
// records it.
func (h *ProxyHandler) saveWithEvent(w http.ResponseWriter, r *http.Request, crewID, ipcURL, key string) {
	if h.replayed(w, r, crewID) {
		return
	}
	spool, size, err := spoolFileSave(w, r)
	if err != nil {
		if isBodyTooLarge(err) {
			replyError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file exceeds %d MiB", uploadLimit(r)>>20))
			return
		}
		h.logger.Warn("receive file upload", "crew_id", crewID, "error", err)
		replyError(w, http.StatusBadRequest, "The upload did not arrive whole")
		return
	}
	defer closeUploadSpool(spool)
	if size > maxChatAttachmentBytes && !validLargeWorkbook(key, spool, size) {
		replyCode(w, 413, "too_large", "Only valid Excel workbooks can exceed 80 MiB.")
		return
	}
	resp, err := h.ipcDoSized(r.Context(), http.MethodPut, ipcURL, spool, size, r, "If-Match", "If-None-Match", "Content-Type")
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to save file")
		return
	}
	h.relay(w, r, resp, crewID, "save", key, "")
}

// refuseGuardedFolder refuses a copy, move or trash whose source folder
// encloses places with their own audience or generated configuration, and a
// destination inside a generated-configuration folder (authz.EnclosesGuarded,
// authz.LandsInGuarded). A decision on the folder alone would let its contents
// out unseen. Either key may be empty.
func refuseGuardedFolder(w http.ResponseWriter, crewID, from, to string) bool {
	if (from != "" && authz.EnclosesGuarded(crewID, from)) || (to != "" && (authz.LandsInGuarded(crewID, to) || authz.EnclosesGuarded(crewID, to))) {
		replyCode(w, http.StatusForbidden, authz.CodeEncloses, authz.ReasonFor(authz.CodeEncloses))
		return false
	}
	return true
}
