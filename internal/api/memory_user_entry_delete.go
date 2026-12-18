package api

// Person-facing memory entry removal: DELETE /api/v1/agents/{agentId}/memory/entries.
//
// The counterpart of AddUserEntry (memory_user_entry.go), for the chat's
// Memory panel (Chat v5 P8). It removes ONE "- <entry>" line from the agent's
// AGENT.md or the crew's CREW.md through the same guaranteed path: a
// compare-and-swap replace (memory.OpReplace) against the revision the server
// reads under the request, with the removed line declared, so the mutation
// ledger, versions, sync and recovery record the removal like any other write.
//
// Gate: the same as adding an entry — memory.write by role (MANAGER and
// above) or explicit capability, and for crew memory also membership of that
// crew or the workspace manage role. A person who may write a memory may also
// take an entry back out of it.
//
// Conflicts: expected_sha256 (the inventory's revision of the file) makes the
// removal fail with 409 memory_conflict when the file changed since the panel
// read it, and the ledger CAS fails it the same way when the file changes
// between this handler's read and its write.

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/memory/memdiff"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

const (
	auditActionMemoryEntryRemoved = "memory.entry_removed"
	memoryEntryDeleteSource       = "api:/agents/memory/entries#delete"
)

// MemoryEntryDeleteRequest is the body of DELETE /api/v1/agents/{agentId}/memory/entries.
type MemoryEntryDeleteRequest struct {
	// OperationID is the client's idempotency key for this removal.
	OperationID string `json:"operation_id"`
	// Entry is the entry's text, with or without its leading "- ".
	Entry string `json:"entry"`
	// Scope is "agent" (AGENT.md, default) or "crew" (CREW.md).
	Scope string `json:"scope,omitempty"`
	// ExpectedSHA256 is the file revision the client read (the memory
	// inventory's document revision). Optional; when set, a file that changed
	// since is a 409 memory_conflict and nothing is removed.
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
}

// MemoryEntryDeleteResponse is the 200 envelope.
type MemoryEntryDeleteResponse struct {
	Scope      string `json:"scope"`
	File       string `json:"file"`
	Entry      string `json:"entry"`
	Revision   int64  `json:"revision"`
	MutationID string `json:"mutation_id"`
	Idempotent bool   `json:"idempotent"`
}

// maxMemoryEntryDeleteRequestBytes bounds a removal's body. The entry is
// whatever the file holds (an agent may have written a long line), so only
// the request size is bounded, not the add route's 500 characters.
const maxMemoryEntryDeleteRequestBytes int64 = 64 * 1024

// memoryBullet is one "- entry" (or "* entry", either followed by spaces or
// tabs) line; the client panel uses the same rule.
var memoryBullet = regexp.MustCompile(`^\s*[-*][ \t]+(.*\S)\s*$`)

// normaliseMemoryDeleteEntry is the entry as one whitespace-collapsed line,
// without the leading bullet marker.
func normaliseMemoryDeleteEntry(text string) (string, string) {
	if m := memoryBullet.FindStringSubmatch(text); m != nil {
		text = m[1]
	}
	line := strings.Join(strings.Fields(text), " ")
	switch {
	case line == "":
		return "", "entry required"
	case !utf8.ValidString(line):
		return "", "entry must be valid UTF-8"
	}
	return line, ""
}

// memoryEntryLines marks which lines of a note are entries: bullets outside
// fenced code blocks.
func memoryEntryLines(lines [][]byte) []string {
	out := make([]string, len(lines))
	fence := ""
	for i, raw := range lines {
		line := strings.TrimRight(string(raw), "\n")
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fence = trimmed[:3]
			continue
		}
		if m := memoryBullet.FindStringSubmatch(line); m != nil {
			out[i] = strings.Join(strings.Fields(m[1]), " ")
		}
	}
	return out
}

// DeleteUserEntry serves DELETE /api/v1/agents/{agentId}/memory/entries.
func (h *MemoryMutationHandler) DeleteUserEntry(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxMemoryEntryDeleteRequestBytes)
	wsID := WorkspaceIDFromContext(r.Context())
	user := UserFromContext(r.Context())
	if wsID == "" || user == nil || user.ID == "" {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	agentID := r.PathValue("agentId")

	var (
		t         memoryMutationTarget
		agentCrew sql.NullString
	)
	err := h.db.QueryRowContext(r.Context(),
		`SELECT id, slug, crew_id FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		agentID, wsID).Scan(&t.agentID, &t.agentSlug, &agentCrew)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "resolve agent for memory entry removal", err)
		return
	}
	t.crewID = agentCrew.String

	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db, wsID, user.ID, RoleFromContext(r.Context()),
		CapabilityMemoryWrite, "memory.write", "agent:"+agentID, "update") {
		return
	}

	var req MemoryEntryDeleteRequest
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
	if opID == "" || len(opID) > maxMemoryEntryOperationID {
		replyError(w, http.StatusBadRequest, fmt.Sprintf("operation_id required (at most %d characters): a retry needs it to stay one removal", maxMemoryEntryOperationID))
		return
	}
	entry, reason := normaliseMemoryDeleteEntry(req.Entry)
	if reason != "" {
		replyError(w, http.StatusBadRequest, reason)
		return
	}
	scope := req.Scope
	if scope == "" {
		scope = "agent"
	}
	file := "AGENT.md"
	switch scope {
	case "agent":
	case "crew":
		file = "CREW.md"
	default:
		replyError(w, http.StatusBadRequest, "invalid scope: use agent or crew")
		return
	}
	if t.crewID == "" {
		replyError(w, http.StatusConflict, "this agent is in no crew, so it has no memory to remove from")
		return
	}
	if scope == "crew" && !canRole(RoleFromContext(r.Context()), "manage") {
		var one int
		err := h.db.QueryRowContext(r.Context(),
			`SELECT 1 FROM crew_members cm JOIN crews c ON c.id = cm.crew_id
			  WHERE cm.crew_id = ? AND cm.user_id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL`,
			t.crewID, user.ID, wsID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			replyForbidden(w, h.logger, user.ID, RoleFromContext(r.Context()), "memory.write", "crew:"+t.crewID)
			return
		}
		if err != nil {
			replyInternalError(w, h.logger, "check crew membership for memory entry removal", err)
			return
		}
	}
	if h.blobRoot == "" {
		replyError(w, http.StatusServiceUnavailable, "memory versions blob root is not configured")
		return
	}
	target, ok := h.resolveTargetPaths(w, t, scope, file)
	if !ok {
		return
	}

	base, err := memory.ReadCanonicalRooted(r.Context(), h.db, memory.ReadRequest{
		WorkspaceID: wsID, Path: target.path, StorageRoot: h.storagePath, AuditPath: target.auditPath,
	})
	if err != nil {
		replyInternalError(w, h.logger, "read memory for entry removal", err)
		return
	}
	// A retry is answered before the revision check: the first removal
	// already changed the file the client read.
	// One operation id removes one entry. The entry's hash rides in the
	// ledger's operation id, so a retry with the same id and entry answers
	// with the first removal and the same id with another entry is refused.
	opKey := "user:" + user.ID + ":" + opID + "#"
	entrySum := sha256.Sum256([]byte(entry))
	entryOp := opKey + hex.EncodeToString(entrySum[:16])
	var priorID, priorOp, priorState string
	var priorRevision int64
	err = h.db.QueryRowContext(r.Context(), `SELECT id, new_revision, operation_id, state FROM memory_mutations
		WHERE workspace_id = ? AND path = ? AND source = ? AND substr(operation_id, 1, ?) = ? ORDER BY new_revision DESC LIMIT 1`,
		wsID, target.auditPath, memoryEntryDeleteSource, len(opKey), opKey).Scan(&priorID, &priorRevision, &priorOp, &priorState)
	switch {
	case err == nil && priorOp == entryOp:
		if priorState != "confirmed" {
			err := memory.RecoverOperationRooted(r.Context(), h.db, memory.MutateRequest{
				WorkspaceID: wsID, OperationID: entryOp, AuditPath: target.auditPath, Path: target.path,
				StorageRoot: h.storagePath, BlobRoot: h.blobRoot, DeniedWrite: h.deniedWrite(target),
				Authorize: h.authorizeMemoryEntry(wsID, target.agentID, target.crewID), RecoverAuthorize: h.recoveryAuthority,
			})
			if err != nil {
				h.replyMutateError(w, r, target, memory.MutateResult{BaseRevision: base.Revision, BaseSHA256: base.ContentSHA256}, err)
				return
			}
		}
		writeJSON(w, http.StatusOK, MemoryEntryDeleteResponse{Scope: scope, File: file, Entry: entry, Revision: priorRevision, MutationID: priorID, Idempotent: true})
		return
	case err == nil:
		writeJSON(w, http.StatusConflict, MemoryMutationConflict{Error: "operation_conflict", Code: "operation_conflict",
			CurrentRevision: base.Revision, CurrentSHA256: base.ContentSHA256,
			Message: "this operation_id already removed a different entry; use a new operation_id"})
		return
	case !errors.Is(err, sql.ErrNoRows):
		replyInternalError(w, h.logger, "look up an earlier memory entry removal", err)
		return
	}
	if want := strings.ToLower(strings.TrimSpace(req.ExpectedSHA256)); want != "" && want != base.ContentSHA256 {
		writeJSON(w, http.StatusConflict, MemoryMutationConflict{
			Error: "memory_conflict", Code: "memory_conflict",
			CurrentRevision: base.Revision, CurrentSHA256: base.ContentSHA256,
			Message: "this memory changed since it was shown; reload it and try again",
		})
		return
	}
	_, lines, err := memdiff.NormalizeLines(base.Content)
	if err != nil {
		replyError(w, http.StatusConflict, "this memory file is not plain text, so an entry cannot be removed from it here")
		return
	}
	// The newest copy of a repeated entry is the last one.
	at := -1
	entries := memoryEntryLines(lines)
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i] == entry {
			at = i
			break
		}
	}
	if !base.Exists || at < 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory entry not found", "code": "memory_entry_not_found"})
		return
	}
	next := make([][]byte, 0, len(lines)-1)
	next = append(next, lines[:at]...)
	next = append(next, lines[at+1:]...)
	removals := memdiff.Removals(lines, next)
	if removals == nil {
		removals = []memdiff.Removal{}
	}

	res, err := memory.MutateRooted(r.Context(), h.db, memory.MutateRequest{
		Profile:          memory.ProfileGuaranteed,
		OperationID:      entryOp,
		WorkspaceID:      wsID,
		ActorType:        "user",
		ActorID:          user.ID,
		Source:           memoryEntryDeleteSource,
		Tier:             target.tier,
		Scope:            target.ledgerKey,
		ScopeAgentID:     target.scopeAgentID(),
		Key:              file,
		Path:             target.path,
		StorageRoot:      h.storagePath,
		AuditPath:        target.auditPath,
		Op:               memory.OpReplace,
		Content:          string(bytes.Join(next, nil)),
		ExpectedRevision: base.Revision,
		FirstWrite:       base.Revision == 0,
		ExpectedSHA256:   base.ContentSHA256,
		Removals:         removals,
		Import:           !base.Canonical,
		Authorize:        h.authorizeMemoryEntry(wsID, target.agentID, target.crewID),
		// A run's intent left pending on this key is republished only
		// while that run still holds its authority.
		RecoverAuthorize: h.recoveryAuthority,
		BlobRoot:         h.blobRoot,
		DeniedWrite:      h.deniedWrite(target),
		Cfg: memory.WriteConfig{
			MaxBytes:     target.byteCap,
			Scrubber:     h.scrub,
			ScrubberMode: scrubber.ModeBlock,
		},
	})
	if err != nil {
		h.replyMutateError(w, r, target, res, err)
		return
	}
	if res.Rejection != nil {
		writeJSON(w, http.StatusUnprocessableEntity, MemoryMutationRejection{
			Rejected: true, Kind: res.Rejection.Kind, Detail: res.Rejection.Detail, Hits: res.Rejection.Hits,
			Message: res.Rejection.Kind + " policy rejected this change",
		})
		return
	}
	if !res.Idempotent {
		// Best-effort audit, as for an added entry: the removal is written and
		// the ledger row carries actor and source. The removed text is not
		// copied into the audit log; the version history keeps it.
		WriteAuditLog(r.Context(), h.db, nil, "memory.entry_removed", "agent", target.agentID, user.ID, wsID, map[string]interface{}{
			"scope": scope, "file": file, "mutation_id": res.MutationID, "revision": res.Revision,
			"characters": utf8.RuneCountInString(entry), "source": memoryEntryDeleteSource,
		})
	}
	writeJSON(w, http.StatusOK, MemoryEntryDeleteResponse{
		Scope: scope, File: file, Entry: entry, Revision: res.Revision, MutationID: res.MutationID, Idempotent: res.Idempotent,
	})
}
