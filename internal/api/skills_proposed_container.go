package api

// Rootless container hosts leave the crew memory tree to the container's
// mapped uid, so the server is refused when it stages, approves or rejects an
// agent-authored skill under .proposed. Those writes are then published from
// the crew container, the same way memory initialization and mutation are
// (memory_initialize_container.go, memory_mutation_container.go).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/skills"
)

// skillContainerUser stages and removes proposed skills in the crew
// container. It is the memory initialization identity: uid 1001 owns the
// crew bind tree and gid 1002 is the memory group, so a new .proposed
// directory and file stay writable by the sidecar and the consolidator.
const skillContainerUser = initializeContainerUser

// skillContainerMissing is the removal script's exit code for "no such
// staged file", which a reject treats as already done.
const skillContainerMissing = 10

// skillStageContainerScript creates the .proposed directory chain and
// publishes the document under the first free skill-<slug>[-N].md name.
// The body goes to a temporary file that is hard-linked to the final name,
// so an existing entry is never replaced, matching the O_EXCL host writer.
// Symlinked directories are refused rather than followed. On success the
// chosen file name is the only output.
//
// Arguments: $1 memory root, $2 directory relative to it, $3 slug, $4 body size.
// The document arrives on stdin.
const skillStageContainerScript = `set -u
set -f
umask 002
root=$1 rel=$2 slug=$3 size=$4
ensure_dir() {
  [ -L "$1" ] && { echo "refusing symlinked directory" >&2; exit 3; }
  [ -d "$1" ] && return 0
  if mkdir "$1" 2>/dev/null; then chmod 2775 "$1" || exit 1; return 0; fi
  [ -d "$1" ] && [ ! -L "$1" ] && return 0
  echo "cannot create directory" >&2; exit 1
}
ensure_dir "$root"
dir=$root
saved_ifs=$IFS
IFS=/
for part in $rel; do
  IFS=$saved_ifs
  dir="$dir/$part"
  ensure_dir "$dir"
done
IFS=$saved_ifs
cd -P "$dir" || exit 1
scratch=$(mktemp -d .skill-stage.XXXXXXXX) || exit 1
tmp="$scratch/body"
trap 'rm -f "$tmp"; rmdir "$scratch"' EXIT
trap 'exit 1' HUP INT TERM
cat > "$tmp" || exit 1
actual=$(wc -c < "$tmp") || exit 1
if [ "$actual" -ne "$size" ]; then echo "incomplete skill document" >&2; exit 1; fi
chmod 664 "$tmp" || exit 1
# link on coreutils and BSD, or BusyBox ln with exact-target semantics.
if command -v link >/dev/null 2>&1; then set -- link; else set -- ln -T; fi
i=1
while [ "$i" -lt 100 ]; do
  name="skill-$slug.md"
  [ "$i" -gt 1 ] && name="skill-$slug-$i.md"
  if "$@" "$tmp" "$name" 2>/dev/null; then printf '%s\n' "$name"; exit 0; fi
  if [ ! -e "$name" ] && [ ! -L "$name" ]; then echo "cannot publish skill" >&2; exit 1; fi
  i=$((i + 1))
done
echo "no free skill file name" >&2
exit 1`

// skillRemoveContainerScript removes one staged skill. A symlinked
// directory on the way is refused; a symlinked entry is removed as the
// link itself, never its target.
//
// Arguments: $1 memory root, $2 directory relative to it, $3 file name.
const skillRemoveContainerScript = `set -u
set -f
root=$1 rel=$2 name=$3
[ -L "$root" ] && { echo "refusing symlinked memory root" >&2; exit 3; }
[ -d "$root" ] || exit 10
dir=$root
saved_ifs=$IFS
IFS=/
for part in $rel; do
  IFS=$saved_ifs
  dir="$dir/$part"
  [ -L "$dir" ] && { echo "refusing symlinked directory" >&2; exit 3; }
  [ -d "$dir" ] || exit 10
done
IFS=$saved_ifs
cd -P "$dir" || exit 1
[ -e "$name" ] || [ -L "$name" ] || exit 10
if [ -d "$name" ] && [ ! -L "$name" ]; then echo "refusing directory" >&2; exit 3; fi
rm -f "$name" || exit 1
exit 0`

type skillContainerOps interface {
	backup.DockerOps
	ExecWithInput(context.Context, string, string, []string, io.Reader) (int, []byte, error)
}

// SetContainerWriter wires the container-side path for staging, approving
// and rejecting proposed skills when the server cannot write the crew
// memory tree itself. Without it only the host path is tried.
func (h *SkillProposedHandler) SetContainerWriter(ops skillContainerOps, find func(ctx context.Context, crewID, slug string) (string, error)) {
	h.dockerOps, h.findContainer = ops, find
}

// proposedLocation is a crew's .proposed directory on both sides of the
// crew bind mount.
type proposedLocation struct {
	dir      string // host directory
	crewID   string
	crewSlug string
}

// containerRel is the directory relative to the container memory root.
func (l proposedLocation) containerRel() string {
	return path.Join(l.crewSlug, "topics", ".proposed")
}

// skillStageFailure is a storage failure while staging or removing a
// proposed skill. Its message is written for the person or agent who asked
// and never carries a host path or OS error; the cause is logged.
type skillStageFailure struct {
	status  int
	message string
}

func (e *skillStageFailure) Error() string { return e.message }

// skillStorageFailure turns a storage error into the user-facing failure.
// action completes "The skill couldn't be …".
func skillStorageFailure(err error, action string) *skillStageFailure {
	if errors.Is(err, errMemoryCrewStopped) {
		return &skillStageFailure{
			status:  http.StatusServiceUnavailable,
			message: fmt.Sprintf("The skill couldn't be %s because the crew isn't running. Start the crew and try again.", action),
		}
	}
	return &skillStageFailure{
		status:  http.StatusInternalServerError,
		message: fmt.Sprintf("The skill couldn't be %s because the server can't write the crew's skill storage. An admin can find the details in the server log.", action),
	}
}

// stageSkill validates content and stages it in the crew's .proposed
// directory, from the crew container when the host write is refused.
// Validation and lock refusals are returned as they are; any storage
// failure becomes a *skillStageFailure.
func (h *SkillProposedHandler) stageSkill(ctx context.Context, loc proposedLocation, content string) (skills.StagedSkill, error) {
	staged, err := skills.StageAuthoredSkillGuarded(ctx, h.db, loc.dir, content)
	if err == nil || skills.IsLocked(err) || errors.Is(err, skills.ErrInvalidAuthoredSkill) {
		return staged, err
	}
	if hostMemoryAccessDenied(err) && h.dockerOps != nil && h.findContainer != nil {
		hostErr := err
		staged, err = h.stageInContainer(ctx, loc, content)
		if err == nil {
			return staged, nil
		}
		err = errors.Join(hostErr, err)
	}
	h.logger.Error("skills proposed: stage skill", "crew_id", loc.crewID, "err", err)
	return skills.StagedSkill{}, skillStorageFailure(err, "saved for review")
}

func (h *SkillProposedHandler) stageInContainer(ctx context.Context, loc proposedLocation, content string) (skills.StagedSkill, error) {
	prepared, err := skills.PrepareAuthoredSkill(content)
	if err != nil {
		return skills.StagedSkill{}, err
	}
	containerID, err := h.crewContainer(ctx, loc)
	if err != nil {
		return skills.StagedSkill{}, err
	}
	name, err := execStageSkill(ctx, h.dockerOps, containerID, memory.ContainerCrewMemoryRoot, loc.containerRel(), prepared.Slug, content)
	if err != nil {
		return skills.StagedSkill{}, err
	}
	prepared.Path = filepath.Join(loc.dir, name)
	return prepared, nil
}

// stagedSkillFilePattern is the only shape a staged skill file name can
// take: one path component, no separators.
var stagedSkillFilePattern = regexp.MustCompile(`^skill-[A-Za-z0-9._-]+\.md$`)

// removeStaged deletes one staged skill, from the crew container when the
// host is refused. removed is false when the file was already gone.
func (h *SkillProposedHandler) removeStaged(ctx context.Context, loc proposedLocation, fileName string) (removed bool, err error) {
	// The handlers already refuse unsafe names; check again here so the
	// removal never depends on every caller doing so.
	if !stagedSkillFilePattern.MatchString(fileName) || strings.Contains(fileName, "..") || !safeStagingFileName(fileName) {
		return false, fmt.Errorf("invalid staged skill file name")
	}
	// Resolve the configured storage base before the deletion guard rejects
	// parent components. The staged file name stays a separate component.
	dir, err := filepath.Abs(loc.dir)
	if err != nil {
		return false, fmt.Errorf("resolve staged skill directory: %w", err)
	}
	err = memory.RemovePlainFile(dir, fileName)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if hostMemoryAccessDenied(err) && h.dockerOps != nil && h.findContainer != nil {
		hostErr := err
		containerID, cerr := h.crewContainer(ctx, loc)
		if cerr == nil {
			removed, cerr = execRemoveStagedSkill(ctx, h.dockerOps, containerID, memory.ContainerCrewMemoryRoot, loc.containerRel(), fileName)
			if cerr == nil {
				return removed, nil
			}
		}
		err = errors.Join(hostErr, cerr)
	}
	return false, err
}

func (h *SkillProposedHandler) crewContainer(ctx context.Context, loc proposedLocation) (string, error) {
	containerID, err := h.findContainer(ctx, loc.crewID, loc.crewSlug)
	if err != nil {
		return "", fmt.Errorf("locate crew container: %w", err)
	}
	if containerID == "" {
		return "", errMemoryCrewStopped
	}
	return containerID, nil
}

// safeContainerRel reports whether rel is a clean relative directory below
// the container memory root.
func safeContainerRel(rel string) bool {
	if rel == "" || path.IsAbs(rel) || path.Clean(rel) != rel {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func execStageSkill(ctx context.Context, ops skillContainerOps, containerID, root, rel, slug, body string) (string, error) {
	if strings.IndexByte(body, 0) >= 0 {
		return "", errors.New("skill document contains a NUL byte")
	}
	if !safeContainerRel(rel) {
		return "", errors.New("illegal proposed skill directory")
	}
	if slug == "" || slug != path.Base(slug) || strings.ContainsAny(slug, `/\`) || strings.Contains(slug, "..") {
		return "", fmt.Errorf("unsafe skill slug %q", slug)
	}
	code, out, err := ops.ExecWithInput(ctx, containerID, skillContainerUser,
		[]string{"sh", "-c", skillStageContainerScript, "crewship-skill-stage", root, rel, slug, strconv.Itoa(len(body))},
		strings.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("container skill stage: %w", err)
	}
	if code != 0 {
		return "", fmt.Errorf("container skill stage exited %d: %s", code, strings.TrimSpace(string(out)))
	}
	name := strings.TrimSpace(string(out))
	if i := strings.LastIndexByte(name, '\n'); i >= 0 {
		name = strings.TrimSpace(name[i+1:])
	}
	if !safeStagingFileName(name) || !strings.HasPrefix(name, "skill-"+slug) {
		return "", fmt.Errorf("container skill stage reported an unexpected file name %q", name)
	}
	return name, nil
}

func execRemoveStagedSkill(ctx context.Context, ops backup.DockerOps, containerID, root, rel, fileName string) (bool, error) {
	if !safeContainerRel(rel) || !safeStagingFileName(fileName) {
		return false, errors.New("illegal staged skill path")
	}
	code, out, err := ops.ExecAs(ctx, containerID, skillContainerUser,
		[]string{"sh", "-c", skillRemoveContainerScript, "crewship-skill-remove", root, rel, fileName})
	if err != nil {
		return false, fmt.Errorf("container skill remove: %w", err)
	}
	switch code {
	case 0:
		return true, nil
	case skillContainerMissing:
		return false, nil
	default:
		return false, fmt.Errorf("container skill remove exited %d: %s", code, strings.TrimSpace(string(out)))
	}
}
