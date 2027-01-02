package api

// Chat v5 "Remember from this chat": saving the suggestion card.
//
//	GET    /api/v1/agents/{agentId}/chats/{chatId}/memory-saves           the caller's saves from this chat
//	POST   /api/v1/agents/{agentId}/chats/{chatId}/memory-saves           save the chosen lines, one request
//	DELETE /api/v1/agents/{agentId}/chats/{chatId}/memory-saves/{saveId}  Undo: remove exactly those lines
//
// The agent proposes with propose_memory (internal/sidecar), which writes
// nothing. The person edits the card and saves it here. Each line goes where
// the person chose:
//
//   - agent: the agent's AGENT.md, through AddUserEntry, the guaranteed path
//     the Memory panel's "Add to memory" takes (ledger, versions, scrubber,
//     caps, the memory.write gate);
//   - crew: the crew's CREW.md, the same path; it also needs membership of
//     that crew or the workspace manage role (AddUserEntry's crew rule);
//   - you: the person's own card for this agent (peers/<slug>.md), which the
//     agent reads only in chats this person opens (buildPeerCardBlock), and
//     only while their personal memory is on. Nobody else's role reaches it.
//
// Every line is checked for a password or key first; one is refused (422,
// kind "scrubber", with its index) before anything is written. A save is all
// or nothing: when a later line fails, the lines already written are taken
// back out and the error names the line. The operation id (the proposal id)
// makes a retry answer with the first result. Restricted members never reach
// these routes (restricted_access.go denies unclassified routes).

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/consolidate"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

const (
	chatMemorySaveMaxItems       = 12
	chatMemorySaveMaxOperationID = 64
	chatMemorySaveListLimit      = 20
	maxChatMemorySaveBodyBytes   = 64 * 1024

	chatMemoryDestAgent = "agent"
	chatMemoryDestYou   = "you"
	chatMemoryDestCrew  = "crew"
)

// ChatMemorySaveItem is one line to save.
type ChatMemorySaveItem struct {
	Text        string `json:"text"`
	Destination string `json:"destination"`
}

// ChatMemorySaveRequest is the body of POST …/memory-saves.
type ChatMemorySaveRequest struct {
	// OperationID is the idempotency key: the proposal id of the card.
	OperationID string               `json:"operation_id"`
	Items       []ChatMemorySaveItem `json:"items"`
}

// chatMemorySavedItem is what one line became, kept on the save row so Undo
// removes exactly it.
type chatMemorySavedItem struct {
	Destination string `json:"destination"`
	Entry       string `json:"entry"`
	MutationID  string `json:"mutation_id,omitempty"`
	// Added is false for an About-you line the card already held: Undo then
	// leaves that line alone.
	Added bool `json:"added"`
	// Compensated is recorded only on a pending save being rolled back.
	Compensated bool `json:"compensated,omitempty"`
}

// ChatMemorySave is one save, as every route answers it.
type ChatMemorySave struct {
	ID          string                `json:"id"`
	OperationID string                `json:"operation_id"`
	State       string                `json:"state"`
	Items       []chatMemorySavedItem `json:"items"`
	Counts      map[string]int        `json:"counts"`
	SavedAt     string                `json:"saved_at,omitempty"`
	UndoneAt    string                `json:"undone_at,omitempty"`
	Idempotent  bool                  `json:"idempotent,omitempty"`

	createdAt    string
	compensating bool
}

// chatMemorySaveStale is how long an unfinished save is left to its own
// request before a retry takes it over.
const chatMemorySaveStale = 2 * time.Minute

// ChatMemorySaveList is GET …/memory-saves.
type ChatMemorySaveList struct {
	Saves []ChatMemorySave `json:"saves"`
	// LastSavedAt is the newest save still in effect, the card's "Since last
	// memory update" marker.
	LastSavedAt string `json:"last_saved_at,omitempty"`
}

// chatMemoryFailure is a refusal with the index of the line that caused it.
type chatMemoryFailure struct {
	status int
	body   map[string]any
}

func (f *chatMemoryFailure) write(w http.ResponseWriter) { writeJSON(w, f.status, f.body) }

// chatMemoryChat is the resolved, authorized chat.
type chatMemoryChat struct {
	wsID, userID, chatID string
	agent                memoryMutationTarget
}

// resolveChatMemoryChat authorizes the caller for this chat's memory saves:
// their own private chat with this agent, in the selected workspace. Anything
// else is a 404, so the route does not confirm a chat exists elsewhere.
func (h *MemoryMutationHandler) resolveChatMemoryChat(w http.ResponseWriter, r *http.Request) (chatMemoryChat, bool) {
	wsID := WorkspaceIDFromContext(r.Context())
	user := UserFromContext(r.Context())
	if wsID == "" || user == nil || user.ID == "" {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return chatMemoryChat{}, false
	}
	c := chatMemoryChat{wsID: wsID, userID: user.ID, chatID: r.PathValue("chatId")}
	var crew sql.NullString
	err := h.db.QueryRowContext(r.Context(), `SELECT a.id, a.slug, a.crew_id FROM chats c JOIN agents a ON a.id = c.agent_id
		WHERE c.id = ? AND c.workspace_id = ? AND c.agent_id = ? AND c.created_by = ? AND c.visibility = 'private'
		  AND a.workspace_id = ? AND a.deleted_at IS NULL`,
		c.chatID, wsID, r.PathValue("agentId"), user.ID, wsID).Scan(&c.agent.agentID, &c.agent.agentSlug, &crew)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Chat not found")
		return chatMemoryChat{}, false
	}
	if err != nil {
		replyInternalError(w, h.logger, "resolve chat for memory save", err)
		return chatMemoryChat{}, false
	}
	ok, err := chataudience.CanReadInWorkspace(r.Context(), h.db, c.chatID, user.ID, wsID)
	if err != nil {
		replyInternalError(w, h.logger, "check chat audience for memory save", err)
		return chatMemoryChat{}, false
	}
	if !ok {
		replyError(w, http.StatusNotFound, "Chat not found")
		return chatMemoryChat{}, false
	}
	c.agent.crewID = crew.String
	return c, true
}

// ListChatMemorySaves serves GET …/memory-saves: the caller's finished saves
// from this chat, newest first. The newest `saved` one is the card's "Since
// last memory update" marker, and a card whose proposal was saved shows as
// saved after a reload.
func (h *MemoryMutationHandler) ListChatMemorySaves(w http.ResponseWriter, r *http.Request) {
	c, ok := h.resolveChatMemoryChat(w, r)
	if !ok {
		return
	}
	rows, err := h.db.QueryContext(r.Context(), `SELECT id, operation_id, state, items, COALESCE(saved_at, ''), COALESCE(undone_at, '')
		FROM chat_memory_saves WHERE chat_id = ? AND user_id = ? AND state IN ('saved', 'undone')
		ORDER BY saved_at DESC LIMIT ?`, c.chatID, c.userID, chatMemorySaveListLimit)
	if err != nil {
		replyInternalError(w, h.logger, "list chat memory saves", err)
		return
	}
	defer rows.Close()
	out := []ChatMemorySave{}
	lastSaved := ""
	for rows.Next() {
		var s ChatMemorySave
		var items string
		if err := rows.Scan(&s.ID, &s.OperationID, &s.State, &items, &s.SavedAt, &s.UndoneAt); err != nil {
			replyInternalError(w, h.logger, "read chat memory save", err)
			return
		}
		_ = json.Unmarshal([]byte(items), &s.Items)
		s.Counts = chatMemoryCounts(s.Items)
		if s.State == "saved" && lastSaved == "" {
			lastSaved = s.SavedAt
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "list chat memory saves", err)
		return
	}
	writeJSON(w, http.StatusOK, ChatMemorySaveList{Saves: out, LastSavedAt: lastSaved})
}

func chatMemoryCounts(items []chatMemorySavedItem) map[string]int {
	counts := map[string]int{chatMemoryDestAgent: 0, chatMemoryDestYou: 0, chatMemoryDestCrew: 0}
	for _, item := range items {
		counts[item.Destination]++
	}
	return counts
}

func newChatMemorySaveID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "cms_" + hex.EncodeToString(b[:]), nil
}

// SaveChatMemory serves POST …/memory-saves.
func (h *MemoryMutationHandler) SaveChatMemory(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxChatMemorySaveBodyBytes)
	c, ok := h.resolveChatMemoryChat(w, r)
	if !ok {
		return
	}
	var req ChatMemorySaveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			replyError(w, http.StatusRequestEntityTooLarge, "request body exceeds size limit")
			return
		}
		replyError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	opID := strings.TrimSpace(req.OperationID)
	if opID == "" || len(opID) > chatMemorySaveMaxOperationID {
		replyError(w, http.StatusBadRequest, fmt.Sprintf("operation_id required (at most %d characters): a retry needs it to stay one save", chatMemorySaveMaxOperationID))
		return
	}
	if len(req.Items) == 0 || len(req.Items) > chatMemorySaveMaxItems {
		replyError(w, http.StatusBadRequest, fmt.Sprintf("items: give between 1 and %d lines", chatMemorySaveMaxItems))
		return
	}
	items := make([]ChatMemorySaveItem, len(req.Items))
	for i, item := range req.Items {
		entry, reason := normaliseMemoryEntry(item.Text)
		if reason != "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": reason, "index": i})
			return
		}
		switch item.Destination {
		case chatMemoryDestAgent, chatMemoryDestYou, chatMemoryDestCrew:
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "destination must be agent, you or crew", "index": i})
			return
		}
		// The same guard for every destination, before anything is written:
		// a credential said in words, or a key format the scrubber knows.
		// It reads the line and its guard form, so a credential hidden with
		// invisible or full-width characters is refused too. A line about
		// you is written to the person's card directly, so this check is
		// its only secret guard.
		guard := memoryEntryGuardForm(entry)
		if memoryEntryStatesCredential(entry) || memoryEntryStatesCredential(guard) || h.scrub.ContainsSecret(entry) || h.scrub.ContainsSecret(guard) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"rejected": true, "kind": "scrubber", "index": i,
				"detail":  map[string]any{"rule": "credential_phrase"},
				"message": "scrubber policy rejected this entry: it looks like a password or key",
			})
			return
		}
		items[i] = ChatMemorySaveItem{Text: entry, Destination: item.Destination}
	}
	if c.agent.crewID == "" {
		replyError(w, http.StatusConflict, "this agent is in no crew, so it has no memory to add to")
		return
	}

	// A lock held in this process remains authoritative even if a file
	// operation outlasts the stale-row recovery window.
	key := struct{ user, chat, operation string }{c.userID, c.chatID, opID}
	if _, running := h.activeChatMemorySaves.LoadOrStore(key, struct{}{}); running {
		replyChatMemorySaveInProgress(w)
		return
	}
	defer h.activeChatMemorySaves.Delete(key)

	// Finished receipts answer replays. A stale partial save is compensated
	// before accepting another write for the same proposal.
	existing, found, err := h.loadChatMemorySave(r.Context(), c, "operation_id = ?", opID)
	if err != nil {
		replyInternalError(w, h.logger, "read chat memory save", err)
		return
	}
	if found && replyFinishedChatMemorySave(w, existing) {
		return
	}
	saveID := existing.ID
	if found {
		started, _ := time.Parse(time.RFC3339, existing.createdAt)
		if time.Since(started) < chatMemorySaveStale {
			replyChatMemorySaveInProgress(w)
			return
		}
		claimed, err := h.db.ExecContext(r.Context(), `UPDATE chat_memory_saves SET created_at = ?
			WHERE id = ? AND state = 'pending' AND created_at = ?`, tsformat.Format(time.Now()), saveID, existing.createdAt)
		if err != nil {
			replyInternalError(w, h.logger, "resume chat memory save", err)
			return
		}
		if n, err := claimed.RowsAffected(); err != nil || n != 1 {
			replyChatMemorySaveInProgress(w)
			return
		}
		if existing.compensating || len(existing.Items) != 0 {
			if err := h.rollbackChatMemoryItems(r, c, saveID, existing.Items); err != nil {
				replyInternalError(w, h.logger, "recover interrupted chat memory save", err)
				return
			}
			saveID = ""
		}
	}
	if saveID == "" {
		if saveID, err = newChatMemorySaveID(); err != nil {
			replyInternalError(w, h.logger, "create chat memory save id", err)
			return
		}
		_, err = h.db.ExecContext(r.Context(), `INSERT INTO chat_memory_saves (id, workspace_id, chat_id, agent_id, user_id, operation_id, state, created_at)
			VALUES (?, ?, ?, ?, ?, ?, 'pending', ?)`, saveID, c.wsID, c.chatID, c.agent.agentID, c.userID, opID, tsformat.Format(time.Now()))
		if err != nil {
			// Another request with this operation id may have got there first.
			if again, ok, rerr := h.loadChatMemorySave(r.Context(), c, "operation_id = ?", opID); rerr == nil && ok && replyFinishedChatMemorySave(w, again) {
				return
			}
			replyChatMemorySaveInProgress(w)
			return
		}
	}

	// Once a line starts, let its write and receipt finish despite a client
	// disconnect. Before starting another line, honor cancellation.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 75*time.Second)
	defer cancel()
	writeReq := r.WithContext(writeCtx)
	saved := make([]chatMemorySavedItem, 0, len(items))
	for i, item := range items {
		if err := r.Context().Err(); err != nil {
			h.logChatMemoryRollback(r, c, saveID, saved)
			replyError(w, http.StatusRequestTimeout, "chat memory save was interrupted")
			return
		}
		got, failure := h.saveChatMemoryItem(writeReq, c, saveID, i, item)
		if got.Destination != "" {
			saved = append(saved, got)
		}
		if failure != nil {
			h.logChatMemoryRollback(r, c, saveID, saved)
			failure.body["index"] = i
			failure.write(w)
			return
		}
		if err := h.checkpointChatMemorySave(writeCtx, saveID, saved, false); err != nil {
			h.logChatMemoryRollback(r, c, saveID, saved)
			replyInternalError(w, h.logger, "record chat memory save progress", err)
			return
		}
	}
	now := tsformat.Format(time.Now())
	if err := chatMemorySaveRowChanged(h.db.ExecContext(writeCtx, `UPDATE chat_memory_saves SET state = 'saved', saved_at = ? WHERE id = ? AND state = 'pending' AND compensating = 0`, now, saveID)); err != nil {
		h.logChatMemoryRollback(r, c, saveID, saved)
		replyInternalError(w, h.logger, "finish chat memory save", err)
		return
	}
	WriteAuditLog(r.Context(), h.db, nil, "memory.chat_saved", "chat", c.chatID, c.userID, c.wsID, map[string]interface{}{
		"agent_id": c.agent.agentID, "save_id": saveID, "counts": chatMemoryCounts(saved),
	})
	writeJSON(w, http.StatusCreated, ChatMemorySave{ID: saveID, OperationID: opID, State: "saved", Items: saved, Counts: chatMemoryCounts(saved), SavedAt: now})
}

func replyFinishedChatMemorySave(w http.ResponseWriter, save ChatMemorySave) bool {
	switch save.State {
	case "undone":
		writeJSON(w, http.StatusConflict, map[string]any{"error": "this save was undone; save again with a new operation_id", "code": "save_undone"})
	case "saved":
		save.Idempotent = true
		writeJSON(w, http.StatusOK, save)
	default:
		return false
	}
	return true
}

func replyChatMemorySaveInProgress(w http.ResponseWriter) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": "this save is already in progress; try again in a moment", "code": "save_in_progress"})
}

// UndoChatMemorySave serves DELETE …/memory-saves/{saveId}.
func (h *MemoryMutationHandler) UndoChatMemorySave(w http.ResponseWriter, r *http.Request) {
	c, ok := h.resolveChatMemoryChat(w, r)
	if !ok {
		return
	}
	save, found, err := h.loadChatMemorySave(r.Context(), c, "id = ?", r.PathValue("saveId"))
	if err != nil {
		replyInternalError(w, h.logger, "read chat memory save", err)
		return
	}
	if !found || save.State == "pending" {
		replyError(w, http.StatusNotFound, "save not found")
		return
	}
	if save.State == "undone" {
		save.Idempotent = true
		writeJSON(w, http.StatusOK, save)
		return
	}
	for i := len(save.Items) - 1; i >= 0; i-- {
		if failure := h.removeChatMemoryItem(r, c, save.ID, "undo", i, save.Items[i]); failure != nil {
			failure.body["index"] = i
			failure.write(w)
			return
		}
	}
	now := tsformat.Format(time.Now())
	if _, err := h.db.ExecContext(context.WithoutCancel(r.Context()), `UPDATE chat_memory_saves SET state = 'undone', undone_at = ? WHERE id = ? AND state = 'saved'`, now, save.ID); err != nil {
		replyInternalError(w, h.logger, "finish chat memory undo", err)
		return
	}
	WriteAuditLog(r.Context(), h.db, nil, "memory.chat_save_undone", "chat", c.chatID, c.userID, c.wsID, map[string]interface{}{
		"agent_id": c.agent.agentID, "save_id": save.ID, "counts": save.Counts,
	})
	save.State, save.UndoneAt = "undone", now
	writeJSON(w, http.StatusOK, save)
}

func (h *MemoryMutationHandler) loadChatMemorySave(ctx context.Context, c chatMemoryChat, where string, arg string) (ChatMemorySave, bool, error) {
	var s ChatMemorySave
	var items string
	err := h.db.QueryRowContext(ctx, `SELECT id, operation_id, state, items, COALESCE(saved_at, ''), COALESCE(undone_at, ''), created_at, compensating
		FROM chat_memory_saves WHERE chat_id = ? AND user_id = ? AND `+where, c.chatID, c.userID, arg).
		Scan(&s.ID, &s.OperationID, &s.State, &items, &s.SavedAt, &s.UndoneAt, &s.createdAt, &s.compensating)
	if errors.Is(err, sql.ErrNoRows) {
		return ChatMemorySave{}, false, nil
	}
	if err != nil {
		return ChatMemorySave{}, false, err
	}
	if err := json.Unmarshal([]byte(items), &s.Items); err != nil {
		return ChatMemorySave{}, false, fmt.Errorf("decode saved items: %w", err)
	}
	s.Counts = chatMemoryCounts(s.Items)
	return s, true, nil
}

// saveChatMemoryItem writes one line where the person chose.
func (h *MemoryMutationHandler) saveChatMemoryItem(r *http.Request, c chatMemoryChat, saveID string, i int, item ChatMemorySaveItem) (chatMemorySavedItem, *chatMemoryFailure) {
	if item.Destination == chatMemoryDestYou {
		added, failure := h.editOwnPeerCard(r.Context(), c, func(current string) (string, bool) {
			next, added := memory.AddPeerEntries(current, []string{item.Text})
			return next, added[0]
		}, memory.EditPeerCard)
		if failure != nil && !added {
			return chatMemorySavedItem{}, failure
		}
		return chatMemorySavedItem{Destination: chatMemoryDestYou, Entry: item.Text, Added: added}, failure
	}
	body, _ := json.Marshal(MemoryEntryRequest{OperationID: fmt.Sprintf("%s:%d", saveID, i), Text: item.Text, Scope: item.Destination})
	status, out := h.subRequest(r, body, h.AddUserEntry)
	if status != http.StatusCreated {
		return chatMemorySavedItem{}, &chatMemoryFailure{status: status, body: out}
	}
	var entry MemoryEntryResponse
	raw, _ := json.Marshal(out)
	_ = json.Unmarshal(raw, &entry)
	return chatMemorySavedItem{Destination: item.Destination, Entry: entry.Entry, MutationID: entry.MutationID, Added: true}, nil
}

func (h *MemoryMutationHandler) checkpointChatMemorySave(ctx context.Context, saveID string, saved []chatMemorySavedItem, compensating bool) error {
	encoded, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	return chatMemorySaveRowChanged(h.db.ExecContext(ctx, `UPDATE chat_memory_saves SET items = ?, compensating = ? WHERE id = ? AND state = 'pending'`, string(encoded), compensating, saveID))
}

func chatMemorySaveRowChanged(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("pending chat memory save changed")
	}
	return nil
}

func (h *MemoryMutationHandler) logChatMemoryRollback(r *http.Request, c chatMemoryChat, saveID string, saved []chatMemorySavedItem) {
	if err := h.rollbackChatMemoryItems(r, c, saveID, saved); err != nil {
		h.logger.Warn("chat memory save: compensation pending", "save_id", saveID, "error", err)
	}
}

// Persist the rollback work before starting it. Keep each entry at its
// original index so retrying cleanup uses the same per-line operation IDs.
func (h *MemoryMutationHandler) rollbackChatMemoryItems(r *http.Request, c chatMemoryChat, saveID string, saved []chatMemorySavedItem) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()
	if err := h.checkpointChatMemorySave(ctx, saveID, saved, true); err != nil {
		return err
	}
	var failures []error
	for i := len(saved) - 1; i >= 0; i-- {
		if saved[i].Compensated {
			continue
		}
		if failure := h.removeChatMemoryItem(r.WithContext(ctx), c, saveID, "rollback", i, saved[i]); failure != nil {
			failures = append(failures, fmt.Errorf("remove line %d: status %d", i, failure.status))
			continue
		}
		saved[i].Compensated = true
		if err := h.checkpointChatMemorySave(ctx, saveID, saved, true); err != nil {
			return errors.Join(append(failures, err)...)
		}
	}
	if len(failures) != 0 {
		return errors.Join(failures...)
	}
	return chatMemorySaveRowChanged(h.db.ExecContext(ctx, `DELETE FROM chat_memory_saves WHERE id = ? AND state = 'pending' AND compensating = 1`, saveID))
}

// removeChatMemoryItem takes one saved line back out. A line that is already
// gone counts as removed.
func (h *MemoryMutationHandler) removeChatMemoryItem(r *http.Request, c chatMemoryChat, saveID, purpose string, i int, item chatMemorySavedItem) *chatMemoryFailure {
	if item.Destination == chatMemoryDestYou {
		if !item.Added {
			return nil
		}
		_, failure := h.editOwnPeerCard(r.Context(), c, func(current string) (string, bool) {
			next, removed := memory.RemovePeerEntries(current, []string{item.Entry})
			return next, removed > 0
		}, memory.EditPeerCard)
		return failure
	}
	body, _ := json.Marshal(MemoryEntryDeleteRequest{OperationID: fmt.Sprintf("%s:%s:%d", saveID, purpose, i), Entry: item.Entry, Scope: item.Destination})
	status, out := h.subRequest(r, body, h.DeleteUserEntry)
	if status == http.StatusOK || (status == http.StatusNotFound && out["code"] == "memory_entry_not_found") {
		return nil
	}
	return &chatMemoryFailure{status: status, body: out}
}

// subRequest runs one single-entry memory route for a line of the save, as
// the caller, so each line takes exactly that route's gates, scrubber, caps,
// ledger and audit.
func (h *MemoryMutationHandler) subRequest(r *http.Request, body []byte, handler http.HandlerFunc) (int, map[string]any) {
	sub := r.Clone(r.Context())
	sub.Body = http.NoBody
	if len(body) > 0 {
		sub.Body = io.NopCloser(bytes.NewReader(body))
	}
	sub.ContentLength = int64(len(body))
	rec := &bufferedResponse{header: http.Header{}, status: http.StatusOK}
	handler(rec, sub)
	out := map[string]any{}
	if err := json.Unmarshal(rec.body.Bytes(), &out); err != nil {
		out = map[string]any{"error": strings.TrimSpace(rec.body.String())}
	}
	return rec.status, out
}

// bufferedResponse captures one sub-request's answer.
type bufferedResponse struct {
	header http.Header
	status int
	wrote  bool
	body   bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header { return b.header }
func (b *bufferedResponse) Write(p []byte) (int, error) {
	b.wrote = true
	return b.body.Write(p)
}
func (b *bufferedResponse) WriteHeader(status int) {
	if !b.wrote {
		b.status = status
		b.wrote = true
	}
}

// editOwnPeerCard edits the caller's card for this chat's agent. It refuses
// while the person's personal memory is off. The index row the Memory panel
// lists cards from follows the file. On rootless Podman the host may not
// write the memory tree; the edit is then published from the crew container,
// as AddUserEntry does.
func (h *MemoryMutationHandler) editOwnPeerCard(
	ctx context.Context,
	c chatMemoryChat,
	edit func(string) (string, bool),
	editHost func(context.Context, memory.PeerPaths, string, string, func(string) (string, error)) (string, error),
) (bool, *chatMemoryFailure) {
	if h.storagePath == "" {
		return false, &chatMemoryFailure{status: http.StatusServiceUnavailable, body: map[string]any{"error": "storage base path is not configured"}}
	}
	root, err := memory.HostAgentMemoryRoot(h.storagePath, c.agent.crewID, c.agent.agentSlug)
	if err != nil {
		h.logger.Error("chat memory save: resolve agent memory root", "error", err)
		return false, &chatMemoryFailure{status: http.StatusInternalServerError, body: map[string]any{"error": "internal server error"}}
	}
	paths := memory.PeerPaths{AgentDir: root}
	slug := memory.UserSlug(c.userID, c.wsID)
	cardPath := paths.CardPath(slug)
	unlock, err := memory.LockPeerCardEdit(ctx, h.storagePath, cardPath)
	if err != nil {
		h.logger.Error("chat memory save: lock peer card edit", "agent_id", c.agent.agentID, "error", err)
		return false, &chatMemoryFailure{status: http.StatusInternalServerError, body: map[string]any{"error": "your notes could not be saved"}}
	}
	defer unlock()
	optedOut, err := consolidate.IsOptedOut(ctx, h.db, c.userID, c.wsID)
	if err != nil {
		h.logger.Error("chat memory save: consent probe failed", "error", err)
		return false, &chatMemoryFailure{status: http.StatusInternalServerError, body: map[string]any{"error": "internal server error"}}
	}
	if optedOut {
		return false, &chatMemoryFailure{status: http.StatusConflict, body: map[string]any{
			"error": "personal memory is off, so nothing about you can be saved", "code": "personal_memory_off"}}
	}
	changed := false
	content, err := editHost(ctx, paths, c.userID, c.wsID, func(current string) (string, error) {
		next, did := edit(current)
		changed = did
		return next, nil
	})
	if memory.HostAccessDenied(err) {
		content, changed, err = h.editPeerCardInContainer(ctx, c, cardPath, slug, edit)
	}
	if errors.Is(err, errMemorySidecarUpgradeRequired) {
		return false, &chatMemoryFailure{status: http.StatusServiceUnavailable, body: map[string]any{
			"error": errMemorySidecarUpgradeRequired.Error(), "code": memorySidecarUpgradeCode}}
	}
	if errors.Is(err, memory.ErrMemoryConflict) {
		return false, &chatMemoryFailure{status: http.StatusConflict, body: map[string]any{
			"error": "your notes changed before the edit was saved", "code": "memory_conflict"}}
	}
	if errors.Is(err, memory.ErrPeerCardFull) {
		return false, &chatMemoryFailure{status: http.StatusUnprocessableEntity, body: map[string]any{
			"rejected": true, "kind": "cap", "message": "cap policy rejected this entry: your notes for this agent are full"}}
	}
	if err != nil {
		h.logger.Error("chat memory save: edit peer card", "agent_id", c.agent.agentID, "error", err)
		return false, &chatMemoryFailure{status: http.StatusInternalServerError, body: map[string]any{"error": "your notes could not be saved"}}
	}
	now := tsformat.Format(time.Now())
	if strings.TrimSpace(content) == "" {
		_, err = h.db.ExecContext(ctx, `DELETE FROM peer_cards WHERE agent_id = ? AND user_slug = ?`, c.agent.agentID, slug)
	} else {
		_, err = h.db.ExecContext(ctx, `INSERT INTO peer_cards (id, workspace_id, agent_id, user_id, user_slug, path, bytes, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(agent_id, user_slug) DO UPDATE SET bytes = excluded.bytes, updated_at = excluded.updated_at`,
			consolidate.PeerCardIndexID(c.agent.agentID, slug), c.wsID, c.agent.agentID, c.userID, slug, cardPath, len(content), now, now)
	}
	if err != nil {
		h.logger.Error("chat memory save: peer card index", "agent_id", c.agent.agentID, "error", err)
		return changed, &chatMemoryFailure{status: http.StatusInternalServerError, body: map[string]any{"error": "your notes could not be saved"}}
	}
	if !changed {
		return false, nil
	}
	insertPeerAudit(ctx, h.db, h.logger, peerAuditInsert{
		WorkspaceID: c.wsID, ActorUserID: c.userID, ActorKind: "user", Action: "write", TargetUserID: c.userID, AgentID: c.agent.agentID,
		Metadata: `{"source":"chat_memory_save"}`,
	})
	return true, nil
}

// editPeerCardInContainer is the rootless fallback: read the card on the
// host (the tree stays readable), publish the edit from the crew container.
func (h *MemoryMutationHandler) editPeerCardInContainer(ctx context.Context, c chatMemoryChat, path, slug string, edit func(string) (string, bool)) (string, bool, error) {
	publish := h.deniedWrite(memoryMutationTarget{agentID: c.agent.agentID, agentSlug: c.agent.agentSlug, crewID: c.agent.crewID, scope: "agent", rel: "peers/" + slug + ".md"})
	if publish == nil {
		return "", false, fs.ErrPermission
	}
	current, err := memory.ReadPeerCardForEdit(h.storagePath, path)
	if err != nil {
		return "", false, err
	}
	next, changed := edit(current)
	if !changed {
		return current, false, nil
	}
	if len(next) > memory.PeerCapBytes {
		return "", false, memory.ErrPeerCardFull
	}
	if err := publish(ctx, fmt.Sprintf("%x", sha256.Sum256([]byte(current))), []byte(next), nil); err != nil {
		return "", false, err
	}
	return next, true, nil
}
