package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/files/authz"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/localfs"
	"github.com/crewship-ai/crewship/internal/safepath"
	"github.com/crewship-ai/crewship/internal/stagedupload"
)

// Folder operations on a crew's files: stat, mkdir, move (rename) and copy.
// Paths take the content-route shape ("<crewId>/…" or "shared/…"). Who may do
// what is the public API's decision (internal/files/authz); this side keeps
// the layout invariants every door shares: run records and generated agent
// configuration are never a source or a destination, a place's own folder is
// never moved, a move never lands on an existing name (409) and never into
// itself.
//
// A provisioned crew's trees belong to the agent UID 1001, so an operation
// the server UID may not do host-side runs inside the crew container as 1001,
// fenced like a save. When the crew is idle the container is started for it:
// unlike a new file, a rename cannot wait for the next start, because the
// agent would meet the old name.

// etagOf is the version tag of a stored file: its size and modification time.
// A Replace carries the tag the person saw; a mismatch is 412.
func etagOf(f provider.FileInfo) string {
	if f.IsDir {
		return ""
	}
	return `"` + strconv.FormatInt(f.Size, 36) + "-" + strconv.FormatInt(f.ModTime.UnixNano(), 36) + `"`
}

// statKey finds storageKey's entry, the pending (staged) version first, as a
// listing shows it.
func (s *Server) statKey(ctx context.Context, crewID, storageKey string) (provider.FileInfo, bool, error) {
	if staged, ok := stagedupload.Key(crewID, storageKey); ok {
		if f, found, err := s.statRaw(ctx, staged); err == nil && found && !f.IsDir {
			f.Path = storageKey
			return f, true, nil
		}
	}
	return s.statRaw(ctx, storageKey)
}

func (s *Server) statRaw(ctx context.Context, key string) (provider.FileInfo, bool, error) {
	parent, name := path.Split(strings.TrimSuffix(key, "/"))
	parent = strings.TrimSuffix(parent, "/")
	if name == "" || parent == "" {
		return provider.FileInfo{}, false, nil
	}
	entries, err := s.storage.List(ctx, parent)
	if errors.Is(err, fs.ErrNotExist) {
		return provider.FileInfo{}, false, nil
	}
	if err != nil {
		return provider.FileInfo{}, false, err
	}
	for _, e := range entries {
		if e.Name == name {
			return e, true, nil
		}
	}
	return provider.FileInfo{}, false, nil
}

// checkSavePrecondition answers If-Match (the version the person saw, or a
// mismatch: 412) and If-None-Match: * (a new file only, or the name is taken:
// 409). It returns 0 when the save may go ahead.
func (s *Server) checkSavePrecondition(ctx context.Context, crewID, storageKey string, h http.Header) (int, map[string]string) {
	ifMatch, ifNone := strings.TrimSpace(h.Get("If-Match")), strings.TrimSpace(h.Get("If-None-Match"))
	if ifMatch == "" && ifNone == "" {
		return 0, nil
	}
	f, found, err := s.statKey(ctx, crewID, storageKey)
	if err != nil {
		return http.StatusInternalServerError, map[string]string{"error": "failed to read the current version"}
	}
	if ifNone == "*" && found {
		return http.StatusConflict, map[string]string{"error": "name_taken", "detail": "A file with this name already exists.", "etag": etagOf(f)}
	}
	if ifMatch != "" && ifMatch != "*" {
		if !found {
			return http.StatusPreconditionFailed, map[string]string{"error": "version_changed", "detail": "The file was removed since you opened it."}
		}
		if current := etagOf(f); current != ifMatch {
			return http.StatusPreconditionFailed, map[string]string{"error": "version_changed", "detail": "The file changed since you opened it.", "etag": current}
		}
	}
	return 0, nil
}

// handleFileStat serves GET /crews/{id}/files/stat?path=….
func (s *Server) handleFileStat(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("id")
	key, ok := resolveCrewFileKey(crewID, r.URL.Query().Get("path"))
	if !ok {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if s.storage == nil {
		http.Error(w, "storage not configured", http.StatusServiceUnavailable)
		return
	}
	if s.refuseLinkedPath(w, r, key) {
		return
	}
	f, found, err := s.statKey(r.Context(), crewID, key)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to stat file"})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path": key, "name": f.Name, "is_dir": f.IsDir, "size": f.Size, "mod_time": f.ModTime, "etag": etagOf(f),
	})
}

// linkedPathMsg answers a change to a path that is a symbolic link or goes
// through one. Who may do what is decided on the path, so a change must land
// there and nowhere else.
const linkedPathMsg = "This path is a link or goes through one. Open the original file or folder and try again."

func replyLinkedPath(w http.ResponseWriter) {
	writeJSON(w, http.StatusConflict, map[string]string{"error": linkedPathMsg})
}

// pathChecker is implemented by storage that can tell a linked path
// (localfs.Provider.CheckPath).
type pathChecker interface {
	CheckPath(ctx context.Context, path string) error
}

// linkRemover is implemented by storage that can tell a link from what it
// leads to and remove just the link (localfs.Provider).
type linkRemover interface {
	IsLink(ctx context.Context, path string) bool
	DeleteLink(ctx context.Context, path string) error
}

// refuseLinkedPath answers a request whose path goes through a link, before
// anything about the folder behind it can be learned. The storage and the
// container scripts refuse the change itself.
func (s *Server) refuseLinkedPath(w http.ResponseWriter, r *http.Request, keys ...string) bool {
	pc, ok := s.storage.(pathChecker)
	if !ok {
		return false
	}
	for _, key := range keys {
		if err := pc.CheckPath(r.Context(), key); err != nil {
			replyLinkedPath(w)
			return true
		}
	}
	return false
}

// directReader is implemented by storage that can refuse symbolic links
// (localfs.Provider.ReadDirect).
type directReader interface {
	ReadDirect(ctx context.Context, path string, names []string) (io.ReadCloser, error)
}

// openStored opens the file key names, never one a symbolic link leads to, and
// refuses a file that is an agent's generated configuration under another name.
func (s *Server) openStored(ctx context.Context, crewID, key string) (io.ReadCloser, error) {
	dr, ok := s.storage.(directReader)
	if !ok {
		return s.storage.Read(ctx, key)
	}
	var names []string
	if strings.HasPrefix(key, crewID+"/") {
		names = api.ProtectedAgentConfigRelPaths()
	}
	reader, err := dr.ReadDirect(ctx, key, names)
	if errors.Is(err, localfs.ErrGuardedFile) {
		return nil, errProtectedConfig
	}
	return reader, err
}

// layoutRefusal is why key can be neither a source nor a destination of an
// operation, or "".
func layoutRefusal(crewID, key string) string {
	if refused, msg := refusedCrewWrite(crewID, key); refused {
		return msg
	}
	if isPlaceRoot(crewID, key) {
		return "This folder belongs to the crew's layout and can't be renamed, moved or deleted."
	}
	return ""
}

// isPlaceRoot: the crew root, an agent's home, its attachments or runs
// folder, the shared root, and the trash areas.
func isPlaceRoot(crewID, key string) bool {
	shared := "crews/" + crewID + "/shared"
	if key == crewID || key == shared || key == shared+"/"+trashDir || key == crewID+"/"+trashDir {
		return true
	}
	rest, ok := strings.CutPrefix(key, crewID+"/")
	if !ok {
		return false
	}
	seg := strings.Split(rest, "/")
	if len(seg) == 1 {
		return true
	}
	return len(seg) == 2 && (strings.EqualFold(seg[1], "attachments") || strings.EqualFold(seg[1], "runs"))
}

// trashDir is the trash folder of each tree: <crew>/.trash for the agents'
// homes, crews/<crew>/shared/.trash for the shared tree. Listings leave it
// out; the trash API reads it.
const trashDir = ".trash"

// handleFileMkdir serves POST /crews/{id}/files/mkdir?path=….
func (s *Server) handleFileMkdir(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("id")
	key, ok := resolveCrewFileKey(crewID, r.URL.Query().Get("path"))
	if !ok {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if s.storage == nil {
		http.Error(w, "storage not configured", http.StatusServiceUnavailable)
		return
	}
	if msg := layoutRefusal(crewID, key); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": msg})
		return
	}
	if s.refuseLinkedPath(w, r, key) {
		return
	}
	defer stagedupload.LockPath(crewID, key)()
	if _, found, err := s.statKey(r.Context(), crewID, key); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to check the name"})
		return
	} else if found {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "name_taken", "detail": "Something with this name already exists here."})
		return
	}
	err := s.storage.EnsureDir(r.Context(), key)
	if err != nil && errors.Is(err, fs.ErrPermission) {
		err = s.fileOpViaContainer(r.Context(), crewID, "mkdir", "", key)
	}
	if err != nil {
		s.replyFileOpError(w, "mkdir", key, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "created", "path": key})
}

// handleFileMove serves POST /crews/{id}/files/move?from=…&to=…[&copy=true].
// A rename is a move within one folder. A copy leaves the source.
func (s *Server) handleFileMove(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("id")
	q := r.URL.Query()
	from, okFrom := resolveCrewFileKey(crewID, q.Get("from"))
	to, okTo := resolveCrewFileKey(crewID, q.Get("to"))
	if !okFrom || !okTo {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if s.storage == nil {
		http.Error(w, "storage not configured", http.StatusServiceUnavailable)
		return
	}
	op := "move"
	if q.Get("copy") == "true" {
		op = "copy"
	}
	if from == to || strings.HasPrefix(to, from+"/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "A folder can't be moved or copied into itself."})
		return
	}
	// A folder that encloses another audience (attachments, runs, the whole
	// home or crew) or generated configuration never travels as a whole, and
	// nothing lands in a configuration folder: the API decides on the folder
	// alone, so its contents would leave unseen (authz.EnclosesGuarded). The
	// trash is exempt as a source: restore moves out of it.
	if (!isTrashKey(crewID, from) && authz.EnclosesGuarded(crewID, from)) || authz.LandsInGuarded(crewID, to) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": authz.ReasonFor(authz.CodeEncloses)})
		return
	}
	// A copy reads its source: run records may be copied out of a run (to an
	// agent's home), never into one.
	if op == "move" {
		if msg := layoutRefusal(crewID, from); msg != "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": msg})
			return
		}
	} else if strings.HasPrefix(from, crewID+"/") && !strings.Contains(strings.TrimPrefix(from, crewID+"/"), "/") {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "An agent's whole home can't be copied."})
		return
	}
	if msg := layoutRefusal(crewID, to); msg != "" && !(q.Get("trash") == "true" && isTrashKey(crewID, to)) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": msg})
		return
	}
	if op == "move" && s.holdsRunRecords(r.Context(), crewID, from) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "This folder holds run records, which are moved by the runtime only."})
		return
	}
	if s.refuseLinkedPath(w, r, from, to) {
		return
	}
	unlockFrom := stagedupload.LockPath(crewID, from)
	defer unlockFrom()
	if !strings.HasPrefix(from, to+"/") {
		unlockTo := stagedupload.LockPath(crewID, to)
		defer unlockTo()
	}
	// A file trashed while it still waited for an idle crew lies in the
	// server's own trash: restoring it makes it pending again.
	if op == "move" && isTrashKey(crewID, from) {
		if f, has, _ := s.statRaw(r.Context(), pendingTrashKey(from)); has && !f.IsDir {
			s.restorePending(w, r, crewID, from, to)
			return
		}
	}
	src, found, err := s.statKey(r.Context(), crewID, from)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read the source"})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if code, body := s.checkSavePrecondition(r.Context(), crewID, from, http.Header{"If-Match": r.Header.Values("If-Match")}); code != 0 {
		writeJSON(w, code, body)
		return
	}
	if _, taken, err := s.statKey(r.Context(), crewID, to); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to check the name"})
		return
	} else if taken {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "name_taken", "detail": "Something with this name already exists there."})
		return
	}
	// A pending (staged) file has no stored bytes to move yet: move or copy
	// the staged copy, so it is delivered under its new name.
	if sFrom, ok := stagedupload.Key(crewID, from); ok {
		if f, has, _ := s.statRaw(r.Context(), sFrom); has && !f.IsDir {
			err := error(nil)
			if op == "move" && isTrashKey(crewID, to) {
				// The trash is no working target, so nothing is staged for
				// it: a pending file goes to the server's own trash and the
				// agent never sees it.
				err = s.copyThenDelete(r.Context(), sFrom, pendingTrashKey(to))
			} else {
				err = s.moveStaged(r.Context(), crewID, sFrom, to, op == "copy")
			}
			if err != nil {
				s.replyFileOpError(w, op, from, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": op + "d", "from": from, "path": to, "pending": true})
			return
		}
	}
	err = s.hostFileOp(r.Context(), crewID, op, from, to, src.IsDir)
	if err != nil && errors.Is(err, fs.ErrPermission) {
		err = s.fileOpViaContainer(r.Context(), crewID, op, from, to)
	}
	if err != nil {
		s.replyFileOpError(w, op, from, err)
		return
	}
	verb := "moved"
	if op == "copy" {
		verb = "copied"
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": verb, "from": from, "path": to})
}

func isTrashKey(crewID, key string) bool {
	return strings.HasPrefix(key, crewID+"/"+trashDir+"/") || strings.HasPrefix(key, "crews/"+crewID+"/shared/"+trashDir+"/")
}

// moveStaged moves (or copies) a staged copy to the staged location of to.
func (s *Server) moveStaged(ctx context.Context, crewID, stagedFrom, to string, keep bool) error {
	stagedTo, ok := stagedupload.Key(crewID, to)
	if !ok {
		return errors.New("not stageable")
	}
	rc, err := s.storage.Read(ctx, stagedFrom)
	if err != nil {
		return err
	}
	err = s.storage.Write(ctx, stagedTo, rc)
	rc.Close()
	if err != nil || keep {
		return err
	}
	return s.storage.Delete(ctx, stagedFrom)
}

// pendingTrashKey is where a file lies that was trashed while it still
// waited for an idle crew: under the staging root but outside every crew's
// delivery tree (no crew id starts with a dot). The crew's own trash folders
// belong to the agent user once the crew is provisioned, so the server
// cannot write there without a running container; here it always can.
func pendingTrashKey(trashKey string) string {
	return stagedupload.Root + "/" + trashDir + "/" + trashKey
}

func (s *Server) copyThenDelete(ctx context.Context, from, to string) error {
	rc, err := s.storage.Read(ctx, from)
	if err != nil {
		return err
	}
	err = s.storage.Write(ctx, to, rc)
	rc.Close()
	if err != nil {
		return err
	}
	return s.storage.Delete(ctx, from)
}

// restorePending puts a file trashed while pending back in line for the
// crew: it waits for the agent under the name it is restored to.
func (s *Server) restorePending(w http.ResponseWriter, r *http.Request, crewID, from, to string) {
	if _, taken, err := s.statKey(r.Context(), crewID, to); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to check the name"})
		return
	} else if taken {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "name_taken", "detail": "Something with this name already exists there."})
		return
	}
	stagedTo, ok := stagedupload.Key(crewID, to)
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "This file can't be restored there."})
		return
	}
	if err := s.copyThenDelete(r.Context(), pendingTrashKey(from), stagedTo); err != nil {
		s.replyFileOpError(w, "move", from, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "moved", "from": from, "path": to, "pending": true})
}

// renamer is storage that can rename within its tree (localfs).
type renamer interface {
	Rename(ctx context.Context, from, to string) error
}

// errLinkInFolder is a folder that cannot be copied because a link lies in it.
var errLinkInFolder = fmt.Errorf("the folder contains a link: %w", safepath.ErrLink)

// hostFileOp does op as the server UID. A move renames when the storage can,
// otherwise copies and removes.
func (s *Server) hostFileOp(ctx context.Context, crewID, op, from, to string, isDir bool) error {
	if op == "move" {
		if rn, ok := s.storage.(renamer); ok {
			err := rn.Rename(ctx, from, to)
			if err == nil || errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrExist) || errors.Is(err, safepath.ErrLink) {
				return err
			}
			// Another storage unit (an agent's home and the shared tree):
			// copy, then remove.
		}
	}
	if err := s.copyTree(ctx, crewID, from, to, isDir); err != nil {
		link := errors.Is(err, safepath.ErrLink)
		if isDir && (link || errors.Is(err, errProtectedConfig)) {
			// The folder holds something that is not copied. The name was free
			// before this copy, so what lies there now is the unfinished copy.
			if derr := s.storage.Delete(ctx, to); derr != nil {
				s.logger.Warn("remove unfinished copy failed", "path", sanitizeLogPath(to), "error", derr)
			}
			if link {
				return errLinkInFolder
			}
		}
		return err
	}
	if op == "move" {
		return s.storage.Delete(ctx, from)
	}
	return nil
}

func (s *Server) copyTree(ctx context.Context, crewID, from, to string, isDir bool) error {
	if !isDir {
		return s.copyFile(ctx, crewID, from, to)
	}
	if err := s.storage.EnsureDir(ctx, to); err != nil {
		return err
	}
	entries, err := s.storage.ListRecursive(ctx, from)
	if err != nil {
		return err
	}
	for _, e := range entries {
		rel := strings.TrimPrefix(strings.TrimPrefix(e.Path, from), "/")
		if rel == "" {
			continue
		}
		dest := to + "/" + rel
		if e.IsDir {
			if err := s.storage.EnsureDir(ctx, dest); err != nil {
				return err
			}
			continue
		}
		if err := s.copyFile(ctx, crewID, e.Path, dest); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) copyFile(ctx context.Context, crewID, from, to string) error {
	rc, err := s.openStored(ctx, crewID, from)
	if err != nil {
		return err
	}
	defer rc.Close()
	return s.storage.Write(ctx, to, rc)
}

// errNameTaken and errNotFoundOp are what the container script's exit codes
// mean.
var (
	errNameTaken  = errors.New("name taken")
	errNotFoundOp = errors.New("source not found")
)

// crewFileOpScript runs mkdir, move or copy as UID 1001, every path fenced to
// its tree, never over an existing name and never through a symbolic link. Both trees are mounted in the crew
// container, so a move between an agent's home and the shared tree is one mv.
const crewFileOpScript = `set -eu
` + stagedupload.PlainScript + `
plain "$DEST" "$DEST_FENCE"
mkdir -p "$(dirname "$DEST")"
plain "$DEST" "$DEST_FENCE"
[ -e "$DEST" ] || [ -L "$DEST" ] && exit 6
case "$OP" in
mkdir) mkdir "$DEST" ;;
move|copy)
  plain "$SRC" "$SRC_FENCE"
  [ -L "$SRC" ] && { echo "refuse: link source" >&2; exit 7; }
  [ -e "$SRC" ] || exit 5
  if [ "$OP" = copy ]; then cp -R -P "$SRC" "$DEST"; else mv -n "$SRC" "$DEST"; fi ;;
*) exit 2 ;;
esac`

// fileOpViaContainer runs op inside the crew container, starting the crew
// when it is idle.
func (s *Server) fileOpViaContainer(ctx context.Context, crewID, op, from, to string) error {
	if s.container == nil {
		return fs.ErrPermission
	}
	dest, destFence, ok := crewContainerPath(crewID, to)
	if !ok {
		return fs.ErrPermission
	}
	env := []string{"OP=" + op, "DEST=" + dest, "DEST_FENCE=" + destFence}
	if from != "" {
		src, srcFence, ok := crewContainerPath(crewID, from)
		if !ok {
			return fs.ErrPermission
		}
		env = append(env, "SRC="+src, "SRC_FENCE="+srcFence)
	}
	containerName, _, ok := s.resolveCrewContainer(ctx, crewID, false)
	if !ok {
		return errCrewNotFound
	}
	run := func() (int, error) {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		result, err := s.container.Exec(ctx, provider.ExecConfig{
			ContainerID: containerName,
			Cmd:         []string{"sh", "-c", crewFileOpScript},
			Env:         env,
			User:        "1001:1001",
		})
		if err != nil {
			return -1, fmt.Errorf("%w: %v", errCrewContainerUnavailable, err)
		}
		defer result.Reader.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(result.Reader, 64*1024))
		return provider.WaitExecExit(ctx, s.container, result.ExecID, execProbeTimeout)
	}
	code, err := run()
	if errors.Is(err, errCrewContainerUnavailable) {
		// Idle crew: start it for the operation, then run it once more.
		if _, serr := s.startCrew(ctx, provider.CrewConfig{ID: crewID, MemoryMB: s.cfg.Container.DefaultMemoryMB, CPUs: s.cfg.Container.DefaultCPUs}); serr != nil {
			return fmt.Errorf("%w: start: %v", errCrewContainerUnavailable, serr)
		}
		s.ensureFileWatcher(crewID)
		code, err = run()
	}
	if err != nil {
		return err
	}
	switch code {
	case 0:
		return nil
	case 5:
		return errNotFoundOp
	case 6:
		return errNameTaken
	case stagedupload.LinkExit:
		return safepath.ErrLink
	}
	return fmt.Errorf("container %s exited %d", op, code)
}

func (s *Server) replyFileOpError(w http.ResponseWriter, op, key string, err error) {
	switch {
	case errors.Is(err, errLinkInFolder):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "This folder contains a link. Remove the link, or copy the files one by one."})
	case errors.Is(err, safepath.ErrLink):
		replyLinkedPath(w)
	case errors.Is(err, errProtectedConfig):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "This is the agent's generated configuration; it is written by Crewship only."})
	case errors.Is(err, errNameTaken), errors.Is(err, fs.ErrExist):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "name_taken", "detail": "Something with this name already exists there."})
	case errors.Is(err, errNotFoundOp), errors.Is(err, fs.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	case diskFull(err):
		writeJSON(w, http.StatusInsufficientStorage, map[string]string{"error": "There is no free space left on the server's disk. The original is unchanged."})
	case errors.Is(err, errCrewContainerUnavailable), errors.Is(err, errCrewNotFound):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "The crew's runtime could not be started to change its files. Try again in a moment."})
	default:
		s.logger.Error("file "+op+" failed", "path", sanitizeLogPath(key), "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to " + op})
	}
}
