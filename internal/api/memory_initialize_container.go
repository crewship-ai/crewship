package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"syscall"

	"github.com/crewship-ai/crewship/internal/backup"
)

// initializeContainerUser is the identity that creates missing memory
// documents inside the crew container. 1001 owns the crew bind tree, so
// it can create a missing .memory directory; group 1002 is the memory
// group, so the new file is writable by the sidecar as well. The write is
// create-only, which is why the sidecar's 1002 identity (used by import to
// replace sidecar-owned files) is not needed here.
const initializeContainerUser = "1001:1002"

// initializeContainerExisting is the script's exit code for "the document
// already exists and was left unchanged".
const initializeContainerExisting = 10

// initializeContainerScript creates one memory document without replacing
// an existing entry. The body is written to a temporary file and published
// with a hard link, which fails when any entry already holds the name, the
// same guarantee memory.InitializeFile gives on the host. A symlink leaf
// is refused rather than followed.
//
// Arguments: $1 memory root, $2 document path relative to it, $3 body.
const initializeContainerScript = `set -u
umask 002
root=$1 rel=$2 body=$3
ensure_dir() {
  [ -L "$1" ] && { echo "refusing symlinked directory $1" >&2; exit 3; }
  [ -d "$1" ] && return 0
  if mkdir "$1" 2>/dev/null; then chmod 2775 "$1" || exit 1; return 0; fi
  [ -d "$1" ] && [ ! -L "$1" ] && return 0
  echo "cannot create $1" >&2; exit 1
}
parent=$(dirname "$root")
mkdir -p "$parent" || exit 1
ensure_dir "$root"
sub=$(dirname "$rel")
[ "$sub" = . ] || ensure_dir "$root/$sub"
target="$root/$rel"
if [ -L "$target" ]; then echo "refusing symlinked document" >&2; exit 3; fi
[ -e "$target" ] && exit 10
tmp="$target.tmp.$$"
if ! printf '%s' "$body" > "$tmp"; then rm -f "$tmp"; exit 1; fi
chmod 664 "$tmp" || { rm -f "$tmp"; exit 1; }
if ln "$tmp" "$target" 2>/dev/null; then rm -f "$tmp"; exit 0; fi
rm -f "$tmp"
if [ -f "$target" ] && [ ! -L "$target" ]; then exit 10; fi
echo "cannot publish document" >&2
exit 1`

// errMemoryCrewStopped reports that the host could not write the memory
// tree and no running crew container is available to write it instead.
var errMemoryCrewStopped = errors.New("crew has no running container")

// hostMemoryAccessDenied reports whether a host-side initialization failed
// because the server process lacks write permission on the memory tree.
// That is the normal state for a rootless Podman installation: the tree is
// owned by the crew user's mapped uid, which the server cannot write. The
// explicit refusals of memory.InitializeFile (symlinks, non-regular
// entries) return the bare os.ErrPermission sentinel and are not retried
// through the container.
func hostMemoryAccessDenied(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == syscall.EACCES || errno == syscall.EPERM)
}

// initializeInContainer creates one missing memory document from inside
// the crew container. It returns created=false when the document already
// existed.
func (h *MemoryPortabilityHandler) initializeInContainer(ctx context.Context, crewID, crewSlug, agentSlug, rel string, body []byte) (bool, error) {
	if h.dockerOps == nil || h.findContainer == nil {
		return false, errors.New("no container writer is configured")
	}
	containerID, err := h.findContainer(ctx, crewID, crewSlug)
	if err != nil {
		return false, fmt.Errorf("locate crew container: %w", err)
	}
	if containerID == "" {
		return false, errMemoryCrewStopped
	}
	return execInitializeDocument(ctx, h.dockerOps, containerID, containerMemoryDest(agentSlug), rel, body)
}

func execInitializeDocument(ctx context.Context, ops backup.DockerOps, containerID, dest, rel string, body []byte) (bool, error) {
	if strings.IndexByte(string(body), 0) >= 0 {
		return false, errors.New("memory document contains a NUL byte")
	}
	if rel == "" || path.IsAbs(rel) || path.Clean(rel) != rel || strings.HasPrefix(rel, "..") {
		return false, os.ErrPermission
	}
	code, out, err := ops.ExecAs(ctx, containerID, initializeContainerUser,
		[]string{"sh", "-c", initializeContainerScript, "crewship-memory-init", dest, rel, string(body)})
	if err != nil {
		return false, err
	}
	switch code {
	case 0:
		return true, nil
	case initializeContainerExisting:
		return false, nil
	default:
		return false, fmt.Errorf("container memory write exited %d: %s", code, strings.TrimSpace(string(out)))
	}
}
