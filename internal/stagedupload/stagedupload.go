// Package stagedupload holds files uploaded into a crew's working folders
// while its container was not running, and delivers them into the container
// the next time the crew runtime comes up.
//
// A provisioned crew's /output and /crew trees are owned by the agent UID
// 1001, so the server can only write there through the running container. A
// crew is idle most of the time — its container stops and starts again on
// the next run — so an upload into an idle crew used to fail with 409. The
// bytes now wait in server-owned storage under Root, keyed by the same
// crew-relative path, and are written to the exact path the agent sees
// (/output/<slug>/… or /crew/shared/…) as UID 1001 with the same fenced script
// the direct save uses, before the run reads them.
//
// What may be staged is the working targets only: an agent's home (chat
// attachments included) and the crew's shared tree. Run records
// (/output/<slug>/runs/…) are written by the runtime alone and are never
// staged; the server refuses them before this package is reached.
package stagedupload

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/safepath"
)

// Root is the storage prefix of staged uploads. The leading dot keeps it out
// of the crew-id namespace at the storage root.
const Root = ".staged-uploads"

// OutputRoot is where a crew's agent output tree is mounted in its container.
const OutputRoot = "/output"

// SharedRoot is where a crew's shared tree is mounted in its container.
const SharedRoot = "/crew/shared"

// sharedSegment is the staging subdirectory of the shared tree. A leading dot
// cannot be an agent slug, so it never collides with an /output namespace
// (staged output keeps the layout it has always had: <Root>/<crew>/<slug>/…).
const sharedSegment = ".crew-shared"

// RunsSegment is the reserved directory of run records under an agent's
// output tree (orchestrator.ContainerRunOutputSegment).
const RunsSegment = "runs"

// PlainScript defines plain PATH FENCE for the scripts that change crew files
// inside the container. It exits 3 when the folder of PATH lies outside FENCE
// and 7 when it is reached through a symbolic link. Folders that do not exist
// yet are judged by the nearest one that does.
const PlainScript = `plain() { f=$(realpath "$2"); a=$(dirname "$1"); ` +
	`while [ ! -e "$a" ] && [ ! -L "$a" ]; do a=$(dirname "$a"); done; ` +
	`r=$(realpath "$a") || exit 7; case "$r" in "$f"|"$f"/*) ;; ` +
	`*) echo "refuse: destination escapes $2" >&2; exit 3 ;; esac; ` +
	`if [ "$r" != "$f${a#"$2"}" ]; then echo "refuse: path goes through a link" >&2; exit 7; fi; }; `

// LinkExit is the exit code of the scripts for a path that is a link or goes
// through one.
const LinkExit = 7

// WriteScript writes stdin to $DEST atomically as the exec user. When it fails,
// $DEST is as it was and nothing is left beside it. It refuses a
// destination whose real directory leaves $FENCE and one that is, or is
// reached through, a symbolic link. Shared with the server's direct container
// save.
const WriteScript = `set -eu; ` + PlainScript + `plain "$DEST" "$FENCE"; d=$(dirname "$DEST"); mkdir -p "$d"; plain "$DEST" "$FENCE"; ` +
	`if [ -L "$DEST" ]; then echo "refuse: destination is a link" >&2; exit 7; fi; ` +
	`tmp=$(mktemp "$d/` + safepath.UnfinishedSavePrefix + `XXXXXX"); trap 'rm -f "$tmp"' EXIT; cat > "$tmp"; ` +
	`chmod 0664 "$tmp"; mv -f "$tmp" "$DEST"`

const execTimeout = 30 * time.Second

func validCrewID(crewID string) bool {
	return crewID != "" && crewID != "." && crewID != ".." && !strings.ContainsAny(crewID, `/\`)
}

func cleanRel(rel string) bool {
	return rel != "" && path.Clean(rel) == rel && !strings.HasPrefix(rel, "../") && rel != ".." && !path.IsAbs(rel)
}

// IsRunRecord reports whether an output-tree storage key is, or is inside, an
// agent's run records: <crew>/<slug>/runs[/…]. Case-insensitive, like the
// attachment folder, because a case-insensitive host file system would put
// "Runs" in the same place.
func IsRunRecord(crewID, storageKey string) bool {
	rel, ok := strings.CutPrefix(path.Clean(storageKey), crewID+"/")
	if !ok {
		return false
	}
	parts := strings.Split(rel, "/")
	return len(parts) >= 2 && strings.EqualFold(parts[1], RunsSegment)
}

// Key returns the staging key for a storage key, or false when the key is no
// working target of this crew:
//
//	<crew>/<slug>/<rest>            → <Root>/<crew>/<slug>/<rest>
//	crews/<crew>/shared/<rest>      → <Root>/<crew>/.crew-shared/<rest>
//
// Run records, the crew root's own files and anything outside the crew are
// refused.
func Key(crewID, storageKey string) (string, bool) {
	if !validCrewID(crewID) {
		return "", false
	}
	if rest, ok := strings.CutPrefix(storageKey, "crews/"+crewID+"/shared/"); ok {
		if !cleanRel(rest) {
			return "", false
		}
		return Root + "/" + crewID + "/" + sharedSegment + "/" + rest, true
	}
	rel, ok := strings.CutPrefix(storageKey, crewID+"/")
	if !ok || !cleanRel(rel) {
		return "", false
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 2 || strings.HasPrefix(parts[0], ".") || strings.EqualFold(parts[1], RunsSegment) {
		return "", false
	}
	return Root + "/" + crewID + "/" + rel, true
}

// StorageKey is the inverse of Key: the storage key a staged key stands for.
func StorageKey(crewID, stagedKey string) (string, bool) {
	rel, ok := strings.CutPrefix(stagedKey, Root+"/"+crewID+"/")
	if !ok || !validCrewID(crewID) {
		return "", false
	}
	if rest, ok := strings.CutPrefix(rel, sharedSegment+"/"); ok {
		key := "crews/" + crewID + "/shared/" + rest
		_, valid := Key(crewID, key)
		return key, valid
	}
	key := crewID + "/" + rel
	_, valid := Key(crewID, key)
	return key, valid
}

// DirKey is Key for a directory being listed, including the crew's output
// root, its shared root and an agent's home itself, which Key (a file key)
// does not accept as a target. Run records have no staging directory.
func DirKey(crewID, dirKey string) (string, bool) {
	dirKey = strings.TrimSuffix(path.Clean(dirKey), "/")
	if dirKey == crewID {
		return Root + "/" + crewID, validCrewID(crewID)
	}
	if dirKey == "crews/"+crewID+"/shared" {
		return Root + "/" + crewID + "/" + sharedSegment, validCrewID(crewID)
	}
	if rel, ok := strings.CutPrefix(dirKey, crewID+"/"); ok && cleanRel(rel) && !strings.Contains(rel, "/") && !strings.HasPrefix(rel, ".") {
		return Root + "/" + crewID + "/" + rel, validCrewID(crewID)
	}
	return Key(crewID, dirKey)
}

// containerPath maps a staged key to where it is delivered in the container
// and the fence the write must stay under.
func containerPath(crewID, stagedKey string) (dest, fence string, ok bool) {
	key, ok := StorageKey(crewID, stagedKey)
	if !ok {
		return "", "", false
	}
	if rest, shared := strings.CutPrefix(key, "crews/"+crewID+"/shared/"); shared {
		return SharedRoot + "/" + rest, SharedRoot, true
	}
	return OutputRoot + "/" + strings.TrimPrefix(key, crewID+"/"), OutputRoot, true
}

// Pending lists what waits in staging directly under the directory dirKey
// (one level, like provider.StorageProvider.List), with each path rewritten
// to the storage key it will have once delivered. A missing staging
// directory is an empty answer.
func Pending(ctx context.Context, storage provider.StorageProvider, crewID, dirKey string, recursive bool) ([]provider.FileInfo, error) {
	stagedDir, ok := DirKey(crewID, dirKey)
	if !ok || storage == nil {
		return nil, nil
	}
	var (
		files []provider.FileInfo
		err   error
	)
	if recursive {
		files, err = storage.ListRecursive(ctx, stagedDir)
	} else {
		files, err = storage.List(ctx, stagedDir)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]provider.FileInfo, 0, len(files))
	for _, f := range files {
		staged := strings.TrimPrefix(path.Clean(f.Path), "./")
		key, ok := StorageKey(crewID, staged)
		if !ok {
			// A staged directory that is itself no file target (an agent's
			// home) is still a folder to show.
			if !f.IsDir {
				continue
			}
			rel, cut := strings.CutPrefix(staged, Root+"/"+crewID+"/")
			if !cut || strings.Contains(rel, "/") || strings.HasPrefix(rel, ".") {
				continue
			}
			key = crewID + "/" + rel
		}
		f.Path = key
		out = append(out, f)
	}
	return out, nil
}

// Deliverer moves a crew's staged uploads into its running container.
type Deliverer struct {
	Storage   provider.StorageProvider
	Container provider.ContainerProvider
	Logger    *slog.Logger
}

// pathLocks serialises writes of one path of a crew: a direct save or delete
// by the file routes and the delivery of a staged copy. Without it a delivery
// that read an older staged copy could write it after a direct save of the
// same path and put the previous content back.
//
// A lock covers its path and everything under it, so a folder delete and a
// write inside that folder exclude each other, while unrelated paths of the
// same crew never wait for each other: a slow upload holds its own path only.
type pathLocks struct {
	mu   sync.Mutex
	cond *sync.Cond
	held map[string]int // "<crew>\x00<storage key>" → holders
}

var locks = func() *pathLocks {
	l := &pathLocks{held: map[string]int{}}
	l.cond = sync.NewCond(&l.mu)
	return l
}()

func lockKey(crewID, storageKey string) string {
	return crewID + "\x00" + strings.Trim(path.Clean("/"+storageKey), "/")
}

func related(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func (l *pathLocks) busy(k string) bool {
	for h := range l.held {
		if related(h, k) {
			return true
		}
	}
	return false
}

func (l *pathLocks) release(k string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if l.held[k]--; l.held[k] <= 0 {
				delete(l.held, k)
			}
			l.mu.Unlock()
			l.cond.Broadcast()
		})
	}
}

// LockPath waits until no write of storageKey, of a folder above it or of a
// path beneath it is in progress in crewID, and returns the unlock function.
func LockPath(crewID, storageKey string) (unlock func()) {
	k := lockKey(crewID, storageKey)
	locks.mu.Lock()
	for locks.busy(k) {
		locks.cond.Wait()
	}
	locks.held[k]++
	locks.mu.Unlock()
	return locks.release(k)
}

// tryLockPath is LockPath without waiting: ok is false while the path is busy.
func tryLockPath(crewID, storageKey string) (unlock func(), ok bool) {
	k := lockKey(crewID, storageKey)
	locks.mu.Lock()
	defer locks.mu.Unlock()
	if locks.busy(k) {
		return nil, false
	}
	locks.held[k]++
	return locks.release(k), true
}

// Deliver writes every staged upload of crewID into containerID and removes
// each staged copy that landed. A file that fails stays staged for the next
// run; the error reports the first failure.
func (d *Deliverer) Deliver(ctx context.Context, crewID, containerID string) (int, error) {
	if d == nil || d.Storage == nil || d.Container == nil || crewID == "" || containerID == "" {
		return 0, nil
	}
	dir := Root + "/" + crewID
	files, err := d.Storage.ListRecursive(ctx, dir)
	if err != nil {
		return 0, fmt.Errorf("list staged uploads: %w", err)
	}
	// Oldest first, so of two uploads to one path the newer one lands last.
	sort.SliceStable(files, func(i, j int) bool { return files[i].ModTime.Before(files[j].ModTime) })
	delivered := 0
	var firstErr error
	for _, f := range files {
		if f.IsDir {
			continue
		}
		key := strings.TrimPrefix(path.Clean(f.Path), "./")
		dest, fence, ok := containerPath(crewID, key)
		if !ok {
			continue
		}
		storageKey, _ := StorageKey(crewID, key)
		// A path someone is writing right now is skipped, never waited for:
		// that write supersedes this staged copy and removes it, and a slow
		// upload must not hold up the crew's start.
		unlock, free := tryLockPath(crewID, storageKey)
		if !free {
			continue
		}
		err := d.deliverOne(ctx, containerID, key, dest, fence)
		unlock()
		if errors.Is(err, fs.ErrNotExist) {
			// Removed since the listing (a direct save or a delete won).
			continue
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if d.Logger != nil {
				d.Logger.Warn("staged upload not delivered; it stays staged", "crew_id", crewID, "path", strings.TrimPrefix(key, dir+"/"), "error", err)
			}
			continue
		}
		delivered++
	}
	return delivered, firstErr
}

// RuntimeReady is the crewstart hook: it delivers what waited for the crew
// and logs the outcome. A failure never fails the start; the file stays
// staged and is tried again on the next one.
func (d *Deliverer) RuntimeReady(ctx context.Context, crewID, containerID string) {
	n, err := d.Deliver(ctx, crewID, containerID)
	if d == nil || d.Logger == nil {
		return
	}
	if n > 0 {
		d.Logger.Info("delivered staged uploads", "crew_id", crewID, "count", n)
	}
	if err != nil {
		d.Logger.Warn("staged uploads not delivered", "crew_id", crewID, "error", err)
	}
}

func (d *Deliverer) deliverOne(ctx context.Context, containerID, key, dest, fence string) error {
	rc, err := d.Storage.Read(ctx, key)
	if err != nil {
		return fmt.Errorf("read staged upload: %w", err)
	}
	body, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return fmt.Errorf("read staged upload: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	res, err := d.Container.Exec(ctx, provider.ExecConfig{
		ContainerID: containerID,
		Cmd:         []string{"sh", "-c", WriteScript},
		Env:         []string{"DEST=" + dest, "FENCE=" + fence},
		User:        "1001:1001",
		Stdin:       bytes.NewReader(body),
	})
	if err != nil {
		return fmt.Errorf("container write: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Reader, 64*1024))
	res.Reader.Close()
	code, err := provider.WaitExecExit(ctx, d.Container, res.ExecID, execTimeout)
	if err != nil {
		return fmt.Errorf("inspect container write: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("container write exited %d", code)
	}
	if err := d.Storage.Delete(ctx, key); err != nil {
		return fmt.Errorf("remove staged copy: %w", err)
	}
	return nil
}
