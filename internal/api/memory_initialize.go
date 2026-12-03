package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/safepath"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

// Initialize serves administrative first-write provisioning. Unlike import it
// never replaces existing memory, and may initialize learned.md before the
// consolidator owns it. Ordinary imports retain their narrower allowlist.
func (h *MemoryPortabilityHandler) Initialize(w http.ResponseWriter, r *http.Request) {
	if !canRole(RoleFromContext(r.Context()), roleManage) {
		replyError(w, http.StatusForbidden, "memory initialization requires OWNER or ADMIN")
		return
	}
	var body memoryImportRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid memory initialization body")
		return
	}
	if len(body.Documents) == 0 || len(body.Documents) > 8 {
		replyError(w, http.StatusBadRequest, "provide between 1 and 8 memory documents")
		return
	}
	dir, safeCrewID, crewSlug, ok := h.resolveMemoryScopeFull(w, r, body.CrewID, body.AgentSlug)
	if !ok {
		return
	}
	// Validate the entire batch before any file or directory is created.
	seen := map[string]bool{}
	for _, doc := range body.Documents {
		cap := initialMemoryCap(doc.Path, body.AgentSlug != "")
		if cap == 0 || seen[doc.Path] || len(doc.Body) > cap || strings.TrimSpace(doc.Body) == "" || strings.IndexByte(doc.Body, 0) >= 0 {
			replyError(w, http.StatusBadRequest, "invalid, duplicate or oversized initial memory document")
			return
		}
		seen[doc.Path] = true
		if memory.ScanContent(doc.Body) != nil {
			replyError(w, http.StatusUnprocessableEntity, "initial memory rejected by content policy")
			return
		}
		if result := scrubber.New().Validate(doc.Body, scrubber.ModeBlock); result.Decision == scrubber.DecisionReject {
			replyError(w, http.StatusUnprocessableEntity, "initial memory rejected by credential policy")
			return
		}
	}
	written, existing := 0, 0
	for _, doc := range body.Documents {
		target, err := safepath.JoinRel(dir, filepath.FromSlash(doc.Path))
		if err != nil {
			replyError(w, http.StatusBadRequest, "invalid memory path")
			return
		}
		created, err := memory.InitializeFile(r.Context(), h.outputBasePath, target, []byte(doc.Body))
		if err != nil && hostMemoryAccessDenied(err) && h.dockerOps != nil {
			// A rootless Podman installation maps the crew user to a
			// subordinate uid the server cannot write as. The crew
			// container can, so the document is created from there.
			hostErr := err
			created, err = h.initializeInContainer(r.Context(), safeCrewID, crewSlug, body.AgentSlug, doc.Path, []byte(doc.Body))
			if err != nil {
				err = errors.Join(hostErr, err)
			}
		}
		if err != nil {
			h.logger.Error("memory initialization failed", "err", err, "crew_id", safeCrewID, "agent_slug", body.AgentSlug, "document", doc.Path)
			status, msg := initializeFailure(err, crewSlug, doc.Path)
			replyError(w, status, msg)
			return
		}
		if created {
			written++
		} else {
			existing++
		}
	}
	writeJSON(w, http.StatusOK, map[string]int{"written": written, "existing": existing})
}

// initializeFailure maps a failed document write to a response. Only an
// entry the server deliberately refused to touch (a symlink or another
// non-regular file where the document belongs) is a conflict; a stopped
// crew is a temporary condition; everything else, including a memory tree
// the server cannot write, is a server-side storage failure and must not
// read as "already initialized".
func initializeFailure(err error, crewSlug, docPath string) (int, string) {
	switch {
	case errors.Is(err, errMemoryCrewStopped):
		return http.StatusServiceUnavailable, fmt.Sprintf("could not initialize memory document %s: the server cannot write crew %q memory directly and the crew has no running container; start the crew and retry", docPath, crewSlug)
	case errors.Is(err, os.ErrPermission) && !hostMemoryAccessDenied(err):
		return http.StatusConflict, fmt.Sprintf("could not initialize memory document %s: an entry that is not a regular memory file already holds that path; it was left unchanged", docPath)
	case hostMemoryAccessDenied(err):
		return http.StatusInternalServerError, fmt.Sprintf("could not initialize memory document %s: the memory storage is not writable by the server", docPath)
	default:
		return http.StatusInternalServerError, fmt.Sprintf("could not initialize memory document %s: storage write failed", docPath)
	}
}

func initialMemoryCap(path string, agent bool) int {
	if !agent {
		switch path {
		case "CREW.md":
			return 4 << 10
		case "learned.md":
			return 8 << 10
		}
		return 0
	}
	switch path {
	case "AGENT.md":
		return 4 << 10
	case "PERSONA.md":
		return 1536
	case "pins.md":
		return 8 << 10
	}
	if strings.HasPrefix(path, "daily/") && strings.HasSuffix(path, ".md") {
		day := strings.TrimSuffix(strings.TrimPrefix(path, "daily/"), ".md")
		if date, err := time.Parse("2006-01-02", day); err == nil && date.Format("2006-01-02") == day {
			return 32 << 10
		}
	}
	return 0
}
