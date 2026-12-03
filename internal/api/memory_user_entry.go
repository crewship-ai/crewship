package api

// Person-facing memory entry: POST /api/v1/agents/{agentId}/memory/entries.
//
// A member tells an agent something to remember from the chat's Memory panel.
// The write goes through the SAME path as the sidecar's internal mutation
// (memory.MutateRooted under ProfileGuaranteed, host-side resolution of the
// crew bind-mount source, the content-addressed intent store, the scrubber and
// the per-file cap), so versions, the mutation ledger, sync and recovery see a
// person's entry exactly as they see an agent's. Only the identity differs:
// the actor is the signed-in user, recorded as actor_type "user", and there is
// no run to fence, so Authorize re-proves under the file lock that the agent
// is still this workspace's and still in the crew the target was resolved for.
//
// Gate: workspace membership (wsCtx), then the v109 role-or-capability gate on
// memory.write — MANAGER and above by role, a MEMBER only with the explicit
// capability, the same gate the /remember slash surface is documented under.
// An agent outside the caller's workspace is a 404, never a 403, so the route
// does not confirm that an id exists elsewhere.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

const (
	// maxMemoryEntryRunes bounds one entry: a remembered fact, not a document.
	maxMemoryEntryRunes = 500
	// maxMemoryEntryRequestBytes bounds the body (UTF-8 text plus JSON framing).
	maxMemoryEntryRequestBytes int64 = 8 * 1024
	maxMemoryEntryOperationID        = 128

	auditActionMemoryEntryAdded = "memory.entry_added"
	memoryEntrySource           = "api:/agents/memory/entries"
)

// errMemoryEntryAgentGone refuses a person's entry whose agent left the
// workspace or its crew between the gate and the lock (403).
var errMemoryEntryAgentGone = errors.New("memory entry refused: the agent changed while the entry was written")

// MemoryEntryRequest is the body of POST /api/v1/agents/{agentId}/memory/entries.
type MemoryEntryRequest struct {
	// OperationID is the client's idempotency key: a retry with the same id and
	// text returns the original result instead of a second entry.
	OperationID string `json:"operation_id"`
	// Text is one line, at most 500 characters. Line breaks become spaces.
	Text string `json:"text"`
	// Scope is "agent" (the agent's AGENT.md, default) or "crew" (CREW.md,
	// shared with every agent of the crew).
	Scope string `json:"scope,omitempty"`
}

// MemoryEntryResponse is the 201 envelope.
type MemoryEntryResponse struct {
	Scope      string `json:"scope"`
	File       string `json:"file"`
	Entry      string `json:"entry"`
	Revision   int64  `json:"revision"`
	MutationID string `json:"mutation_id"`
	Idempotent bool   `json:"idempotent"`
}

// credentialPhrase finds a credential stated in words ("my password is
// hunter2", "API key: sk-…", "pin=1234"). The scrubber knows key formats, not
// a person telling the agent a password in a sentence, so a typed entry gets
// this check as well. The web panel runs the same rule before it posts
// (memory-tab.tsx credentialPhrase).
var credentialPhrase = regexp.MustCompile(`(?i)\b(pass(?:word|code|phrase)|passwd|pin(?:\s+code)?|secret|api[\s_-]?key|access[\s_-]?key|(?:access|auth|bearer|api)?[\s_-]?token)\s*(?:is\b|was\b|:|=)\s*["'“]?([^\s"'”,;.]+)`)

// credentialValueWords are words that follow "token is" in a remark, not a
// value ("the token is valid"): they never make an entry a credential.
var credentialValueWords = map[string]bool{
	"a": true, "an": true, "the": true, "not": true, "valid": true, "invalid": true, "expired": true, "required": true,
	"missing": true, "set": true, "stored": true, "saved": true, "kept": true, "in": true, "on": true, "rotated": true,
	"changed": true, "empty": true, "needed": true, "wrong": true, "correct": true, "to": true, "that": true,
}

// memoryEntryStatesCredential reports whether an entry states a password,
// PIN, secret, key or token value in words.
func memoryEntryStatesCredential(entry string) bool {
	for _, m := range credentialPhrase.FindAllStringSubmatch(entry, -1) {
		if !credentialValueWords[strings.ToLower(m[2])] {
			return true
		}
	}
	return false
}

// memoryEntryGuardForm is an entry as the secret guards read it: without
// format characters (zero-width characters, soft hyphens, bidi controls),
// which a reader does not see, and with compatibility forms folded
// (full-width letters, digits and colons become their ASCII forms). The
// stored entry is unchanged; only the check reads this form.
func memoryEntryGuardForm(entry string) string {
	visible := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, entry)
	return norm.NFKC.String(visible)
}

// normaliseMemoryEntry returns the entry as one trimmed line, or a reason.
func normaliseMemoryEntry(text string) (string, string) {
	line := strings.Join(strings.Fields(strings.ReplaceAll(strings.ReplaceAll(text, "\r", " "), "\n", " ")), " ")
	switch {
	case line == "":
		return "", "text required"
	case !utf8.ValidString(line):
		return "", "text must be valid UTF-8"
	case utf8.RuneCountInString(line) > maxMemoryEntryRunes:
		return "", fmt.Sprintf("text exceeds %d characters", maxMemoryEntryRunes)
	}
	return line, ""
}

// AddUserEntry serves POST /api/v1/agents/{agentId}/memory/entries.
func (h *MemoryMutationHandler) AddUserEntry(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxMemoryEntryRequestBytes)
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
		replyInternalError(w, h.logger, "resolve agent for memory entry", err)
		return
	}
	t.crewID = agentCrew.String

	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db, wsID, user.ID, RoleFromContext(r.Context()),
		CapabilityMemoryWrite, "memory.write", "agent:"+agentID, "create") {
		return
	}

	var req MemoryEntryRequest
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
		replyError(w, http.StatusBadRequest, fmt.Sprintf("operation_id required (at most %d characters): a retry needs it to stay one entry", maxMemoryEntryOperationID))
		return
	}
	entry, reason := normaliseMemoryEntry(req.Text)
	if reason != "" {
		replyError(w, http.StatusBadRequest, reason)
		return
	}
	// Same envelope as a scrubber refusal: the client says "This looks like a
	// password or key" for kind "scrubber". The guards also read the entry's
	// guard form, so a credential hidden with invisible or full-width
	// characters is refused too; the scrubber below reads the stored text.
	guard := memoryEntryGuardForm(entry)
	if memoryEntryStatesCredential(entry) || memoryEntryStatesCredential(guard) {
		writeJSON(w, http.StatusUnprocessableEntity, MemoryMutationRejection{
			Rejected: true,
			Kind:     "scrubber",
			Detail:   map[string]any{"rule": "credential_phrase"},
			Message:  "scrubber policy rejected this entry: it states a password, PIN, key or token",
		})
		return
	}
	if h.scrub != nil && h.scrub.ContainsSecret(guard) {
		writeJSON(w, http.StatusUnprocessableEntity, MemoryMutationRejection{
			Rejected: true,
			Kind:     "scrubber",
			Detail:   map[string]any{"rule": "hidden_secret"},
			Message:  "scrubber policy rejected this entry: it contains a key or token",
		})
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
		replyError(w, http.StatusConflict, "this agent is in no crew, so it has no memory to add to")
		return
	}
	// CREW.md is read by every agent of the crew. Writing it takes, besides
	// memory.write, membership of that crew (the rule crew-shared memory
	// reads follow, #1049) or the workspace manage role.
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
			replyInternalError(w, h.logger, "check crew membership for memory entry", err)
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

	res, err := memory.MutateRooted(r.Context(), h.db, memory.MutateRequest{
		Profile:      memory.ProfileGuaranteed,
		OperationID:  "user:" + user.ID + ":" + opID,
		WorkspaceID:  wsID,
		ActorType:    "user",
		ActorID:      user.ID,
		Source:       memoryEntrySource,
		Tier:         target.tier,
		Scope:        target.ledgerKey,
		ScopeAgentID: target.scopeAgentID(),
		Key:          file,
		Path:         target.path,
		StorageRoot:  h.storagePath,
		AuditPath:    target.auditPath,
		Op:           memory.OpAppend,
		Content:      "- " + entry + "\n",
		Authorize:    h.authorizeMemoryEntry(wsID, target.agentID, target.crewID),
		BlobRoot:     h.blobRoot,
		DeniedWrite:  h.deniedWrite(target),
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
			Rejected: true,
			Kind:     res.Rejection.Kind,
			Detail:   res.Rejection.Detail,
			Hits:     res.Rejection.Hits,
			Message:  res.Rejection.Kind + " policy rejected this entry",
		})
		return
	}

	if !res.Idempotent {
		// The entry is written; a missing audit row must not turn that into an
		// error the client would retry. The ledger row carries actor and source.
		// A memory entry changes no access, so it takes the best-effort audit
		// writer (audit_logs_writer_guard_test.go), not the chained journal.
		WriteAuditLog(r.Context(), h.db, nil, "memory.entry_added", "agent", target.agentID, user.ID, wsID, map[string]interface{}{
			"scope": scope, "file": file, "mutation_id": res.MutationID, "revision": res.Revision,
			"characters": utf8.RuneCountInString(entry), "source": memoryEntrySource,
		})
	}

	writeJSON(w, http.StatusCreated, MemoryEntryResponse{
		Scope: scope, File: file, Entry: entry, Revision: res.Revision, MutationID: res.MutationID, Idempotent: res.Idempotent,
	})
}

// authorizeMemoryEntry re-proves under the file lock what the gate decided
// before it: the agent is still live in this workspace and still in the crew
// whose tree is being written. A person has no run, so there is no generation
// to fence; this closure is the person's equivalent of authorizeRun.
func (h *MemoryMutationHandler) authorizeMemoryEntry(wsID, agentID, crewID string) func(context.Context) error {
	return func(ctx context.Context) error {
		var crew sql.NullString
		err := h.db.QueryRowContext(ctx,
			`SELECT crew_id FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`, agentID, wsID).Scan(&crew)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: it is no longer in this workspace", errMemoryEntryAgentGone)
		}
		if err != nil {
			return err
		}
		if crew.String != crewID {
			return fmt.Errorf("%w: it moved to another crew", errMemoryEntryAgentGone)
		}
		return nil
	}
}
