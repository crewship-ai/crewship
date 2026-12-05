package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
)

// mutationContainerUser publishes a memory mutation inside the crew
// container. 1002 is the sidecar identity that owns sidecar-written
// documents and, through the setgid 1002 tree, can create and rename in
// every memory directory (see crewContainerPlacer).
const mutationContainerUser = "1002:1002"

// mutationContainerScript replaces one memory document atomically: the
// body goes to a temporary file in the document's own directory, is
// synced, and is renamed over the document, after which the directory is
// synced. Symlinked directories or documents and non-regular entries are
// refused rather than followed or replaced.
//
// Arguments: $1 memory root, $2 document path relative to it, $3 body.
const mutationContainerScript = `set -u
umask 002
root=$1 rel=$2 body=$3
[ -L "$root" ] && { echo "refusing symlinked memory root" >&2; exit 3; }
[ -d "$root" ] || { echo "memory root is missing" >&2; exit 1; }
dir=$root
case "$rel" in
*/*)
  dir="$root/${rel%/*}"
  [ -L "$dir" ] && { echo "refusing symlinked directory" >&2; exit 3; }
  if [ ! -d "$dir" ]; then mkdir "$dir" && chmod 2775 "$dir" || [ -d "$dir" ] || exit 1; fi
  ;;
esac
target="$root/$rel"
[ -L "$target" ] && { echo "refusing symlinked document" >&2; exit 3; }
[ -e "$target" ] && [ ! -f "$target" ] && { echo "refusing non-regular document" >&2; exit 3; }
tmp="$target.tmp.$$"
if ! printf '%s' "$body" > "$tmp"; then rm -f "$tmp"; exit 1; fi
chmod 664 "$tmp" || { rm -f "$tmp"; exit 1; }
sync "$tmp" 2>/dev/null || sync
mv -f "$tmp" "$target" || { rm -f "$tmp"; exit 1; }
sync "$dir" 2>/dev/null || sync
exit 0`

// deniedWrite returns the container publication for one mutation target,
// or nil when no container writer is configured.
func (h *MemoryMutationHandler) deniedWrite(t memoryMutationTarget) func(context.Context, []byte) error {
	if h.dockerOps == nil || h.findContainer == nil {
		return nil
	}
	return func(ctx context.Context, content []byte) error {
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
		return execMutationDocument(ctx, h, containerID, containerMemoryDest(agentSlug), t.rel, content)
	}
}

func execMutationDocument(ctx context.Context, h *MemoryMutationHandler, containerID, dest, rel string, content []byte) error {
	if strings.IndexByte(string(content), 0) >= 0 {
		return errors.New("memory document contains a NUL byte")
	}
	if rel == "" || path.IsAbs(rel) || path.Clean(rel) != rel || strings.HasPrefix(rel, "..") {
		return errors.New("illegal memory document path")
	}
	code, out, err := h.dockerOps.ExecAs(ctx, containerID, mutationContainerUser,
		[]string{"/bin/sh", "-c", mutationContainerScript, "crewship-memory-mutate", dest, rel, string(content)})
	if err != nil {
		return fmt.Errorf("container memory write: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("container memory write exited %d: %s", code, strings.TrimSpace(string(out)))
	}
	return nil
}
