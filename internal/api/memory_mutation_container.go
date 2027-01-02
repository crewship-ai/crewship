package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/crewship-ai/crewship/internal/memory"
)

// mutationContainerUser publishes a memory mutation inside the crew
// container. 1002 is the sidecar identity that owns sidecar-written
// documents and, through the setgid 1002 tree, can create and rename in
// every memory directory (see crewContainerPlacer).
const mutationContainerUser = "1002:1002"

const memorySidecarUpgradeCode = "memory_sidecar_upgrade_required"

var errMemorySidecarUpgradeRequired = errors.New("The memory edit was not saved. Refresh the crew sidecar and try again. Existing notes were preserved.")

// deniedWrite returns the container publication for one mutation target,
// or nil when no container writer is configured.
func (h *MemoryMutationHandler) deniedWrite(t memoryMutationTarget) func(context.Context, string, []byte, func() error) error {
	if h.dockerOps == nil || h.findContainer == nil {
		return nil
	}
	return func(ctx context.Context, expectedSHA string, content []byte, fence func() error) error {
		var crewSlug string
		if err := h.db.QueryRowContext(ctx, `SELECT slug FROM crews WHERE id = ?`, t.crewID).Scan(&crewSlug); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("crew %s not found", t.crewID)
			}
			return fmt.Errorf("resolve crew slug: %w", err)
		}
		containerID, err := h.findContainer(ctx, t.crewID, crewSlug)
		if err != nil {
			return fmt.Errorf("locate crew container: %w", err)
		}
		if containerID == "" {
			return errMemoryCrewStopped
		}
		agentSlug := ""
		if t.scope == "agent" {
			agentSlug = t.agentSlug
		}
		return execMutationDocument(ctx, h, containerID, containerMemoryDest(agentSlug), t.rel, expectedSHA, content, fence)
	}
}

func execMutationDocument(ctx context.Context, h *MemoryMutationHandler, containerID, dest, rel, expectedSHA string, content []byte, fence func() error) error {
	if strings.IndexByte(string(content), 0) >= 0 {
		return errors.New("memory document contains a NUL byte")
	}
	if rel == "" || rel == "." || path.IsAbs(rel) || path.Clean(rel) != rel || strings.HasPrefix(rel, "..") {
		return errors.New("illegal memory document path")
	}
	cmd := []string{"/usr/local/bin/crewship-sidecar", "--memory-publish-v1", dest, rel, expectedSHA, string(content)}
	var code int
	var output []byte
	var err error
	if fence == nil {
		// Peer cards have no run lease and remain compatible with v1.
		code, output, err = h.dockerOps.ExecAs(ctx, containerID, mutationContainerUser, cmd)
	} else {
		ops, ok := h.dockerOps.(interface {
			ExecAsWithApproval(context.Context, string, string, []string, func() error) (int, []byte, error)
		})
		if !ok {
			return errors.Join(errMemorySidecarUpgradeRequired, memory.ErrPublicationUnsupported)
		}
		cmd[1] = "--memory-publish-v2"
		code, output, err = ops.ExecAsWithApproval(ctx, containerID, mutationContainerUser, cmd, fence)
	}
	if err != nil {
		return fmt.Errorf("container memory write: %w", err)
	}
	// The prior sidecar's Go flag parser rejects this command before it
	// can enter any writer. Match that particular rejection, not exit 2
	// alone or a transport error whose outcome is unknown.
	if firstLine, _, _ := bytes.Cut(output, []byte{'\n'}); code == 2 &&
		bytes.Equal(firstLine, []byte("flag provided but not defined: "+cmd[1][1:])) {
		return errors.Join(errMemorySidecarUpgradeRequired, memory.ErrPublicationUnsupported)
	}
	if code == 5 {
		return fmt.Errorf("%w: memory changed before container publication", memory.ErrMemoryConflict)
	}
	if code != 0 {
		return fmt.Errorf("container memory write unavailable (exit %d)", code)
	}
	return nil
}
