// Package stagedupload holds chat attachments whose crew container was not
// running when they were uploaded, and delivers them into the container when
// the next chat run starts there.
//
// A provisioned crew's /output tree is owned by the agent UID 1001, so the
// server can only write an attachment there through the running container.
// On the first message of a fresh chat the container is usually not up yet,
// which used to fail the upload with 409. The bytes now wait in server-owned
// storage under Root, keyed by the same crew-relative path, and are written to
// the exact path the agent is told about (/output/<slug>/attachments/...) as
// UID 1001 with the same fenced script the direct save uses, before the run
// reads them.
package stagedupload

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// Root is the storage prefix of staged uploads. The leading dot keeps it out
// of the crew-id namespace at the storage root.
const Root = ".staged-uploads"

// OutputRoot is where a crew's agent output tree is mounted in its container.
const OutputRoot = "/output"

// WriteScript writes stdin to $DEST atomically as the exec user, refusing a
// destination whose real directory leaves $FENCE. Shared with the server's
// direct container save.
const WriteScript = `set -eu; d=$(dirname "$DEST"); mkdir -p "$d"; ` +
	`rp=$(realpath "$d"); case "$rp" in "$FENCE"|"$FENCE"/*) ;; ` +
	`*) echo "refuse: destination escapes $FENCE" >&2; exit 3 ;; esac; ` +
	`tmp=$(mktemp "$d/.crewship-save.XXXXXX"); cat > "$tmp"; ` +
	`chmod 0664 "$tmp"; mv -f "$tmp" "$DEST"`

const execTimeout = 30 * time.Second

// Key returns the staging key for an output-tree storage key, or false when
// the key is not a chat attachment of this crew (<crew>/<slug>/attachments/...).
func Key(crewID, storageKey string) (string, bool) {
	rel, ok := strings.CutPrefix(storageKey, crewID+"/")
	if !ok || crewID == "" || strings.ContainsAny(crewID, `/\`) || crewID == "." || crewID == ".." {
		return "", false
	}
	if path.Clean(rel) != rel || strings.HasPrefix(rel, "../") {
		return "", false
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 4 || parts[1] != "attachments" {
		return "", false
	}
	return Root + "/" + crewID + "/" + rel, true
}

// Deliverer moves a crew's staged uploads into its running container.
type Deliverer struct {
	Storage   provider.StorageProvider
	Container provider.ContainerProvider
	Logger    *slog.Logger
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
	delivered := 0
	var firstErr error
	for _, f := range files {
		if f.IsDir {
			continue
		}
		key := strings.TrimPrefix(path.Clean(f.Path), "./")
		rel, ok := strings.CutPrefix(key, dir+"/")
		if !ok {
			continue
		}
		if _, ok := Key(crewID, crewID+"/"+rel); !ok {
			continue
		}
		if err := d.deliverOne(ctx, containerID, key, OutputRoot+"/"+rel); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if d.Logger != nil {
				d.Logger.Warn("staged upload not delivered; it stays staged", "crew_id", crewID, "path", rel, "error", err)
			}
			continue
		}
		delivered++
	}
	return delivered, firstErr
}

func (d *Deliverer) deliverOne(ctx context.Context, containerID, key, dest string) error {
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
		Env:         []string{"DEST=" + dest, "FENCE=" + OutputRoot},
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
