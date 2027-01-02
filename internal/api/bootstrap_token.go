package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/memory"
)

// The plaintext is delivered only through the installation's private file.
// Its digest and lifetime belong to this process. Restarting a fresh instance
// replaces the file and invalidates the previous code.
type bootstrapToken struct {
	armed    bool
	deadline time.Time
	digest   [sha256.Size]byte
	path     string
	file     os.FileInfo
}

func (c bootstrapToken) active() bool {
	return c.armed && time.Now().Before(c.deadline)
}

// ArmDeployRaceWindow runs once before the server starts accepting requests.
// An unset data root or an unsuccessful probe/write leaves setup unavailable.
// An initialized installation never needs access to a bootstrap file.
func (h *AuthHandler) ArmDeployRaceWindow(ctx context.Context, dataDir string, window time.Duration) error {
	var initialized bool
	err := h.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users)").Scan(&initialized)
	h.bootstrapMu.Lock()
	defer h.bootstrapMu.Unlock()
	h.bootstrap = bootstrapToken{}
	if err != nil {
		return err
	}
	if initialized {
		h.bootstrap.armed = true
		return nil
	}
	if !filepath.IsAbs(dataDir) {
		return errors.New("bootstrap requires an absolute installation data directory")
	}
	if window <= 0 {
		window = config.DefaultBootstrapWindow
	}

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	code := hex.EncodeToString(raw[:])
	path := filepath.Join(dataDir, "bootstrap-token")
	file, err := publishBootstrapCode(path, code)
	if err != nil {
		return err
	}
	h.bootstrap = bootstrapToken{
		armed: true, deadline: time.Now().Add(window),
		digest: sha256.Sum256([]byte(code)), path: path, file: file,
	}
	h.logger.Info("first-admin setup requires the one-time code in the server data directory",
		"file", path, "expires_at", h.bootstrap.deadline.UTC().Format(time.RFC3339))
	return nil
}

var bootstrapFilePattern = regexp.MustCompile(`^[0-9a-f]{64}\n$`)

// An installation may already use this path for an unrelated file, including
// its SQLite database. Only rotate the exact private file format we issue.
func checkPriorBootstrapCode(path string, expected os.FileInfo) error {
	const fileSize = 64 + 1 // 256 bits encoded as lowercase hex, then LF.
	if expected.Mode() != 0o600 || expected.Size() != fileSize {
		return errors.New("bootstrap-token must be a private setup code file (mode 0600)")
	}
	f, err := memory.OpenNoFollow(path)
	if err != nil {
		return err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(expected, current) || current.Mode() != 0o600 || current.Size() != fileSize {
		return errors.New("bootstrap-token changed during setup")
	}
	data, err := io.ReadAll(io.LimitReader(f, fileSize+1))
	if err != nil || !bootstrapFilePattern.Match(data) {
		return errors.New("bootstrap-token does not contain a single setup code")
	}
	return nil
}

// Stage a complete file privately. Never open the destination for writing.
func publishBootstrapCode(path, code string) (os.FileInfo, error) {
	old, err := os.Lstat(path)
	if err == nil {
		if err := checkPriorBootstrapCode(path, old); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	stage, err := os.MkdirTemp(filepath.Dir(path), ".bootstrap-token-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(stage) // Never recursively delete an unexpected entry.
	f, err := os.OpenFile(filepath.Join(stage, "new"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err := f.WriteString(code + "\n"); err != nil {
		_ = f.Close()
		return nil, err
	}
	info, err := f.Stat()
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, errors.New("bootstrap-token requires owner-only access")
	}
	if err := installBootstrapCode(path, f.Name(), old); err != nil {
		return nil, err
	}
	return info, nil
}

// Link only into an empty slot. On restart move the previous entry aside
// first, then verify the file actually moved before allowing its removal.
func installBootstrapCode(path, staged string, old os.FileInfo) error {
	if old == nil {
		return os.Link(staged, path)
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(current, old) {
		return errors.New("bootstrap-token changed before rotation")
	}
	previous := filepath.Join(filepath.Dir(staged), "previous")
	if err := os.Rename(path, previous); err != nil {
		return err
	}
	err = checkPriorBootstrapCode(previous, old)
	if err == nil {
		err = os.Link(staged, path)
	}
	if err != nil {
		// Restore without clobbering a new arrival. If the path is already
		// occupied, keep the displaced file for the operator.
		if restoreErr := os.Link(previous, path); restoreErr != nil {
			return fmt.Errorf("%w (preserved previous file at %s: %v)", err, previous, restoreErr)
		}
	}
	if removeErr := os.Remove(previous); removeErr != nil {
		return removeErr
	}
	return err
}

func (h *AuthHandler) authorizeBootstrap(w http.ResponseWriter, supplied string) bool {
	h.bootstrapMu.Lock()
	status, message := h.bootstrap.check(supplied)
	h.bootstrapMu.Unlock()
	if status != http.StatusOK {
		replyError(w, status, message)
		return false
	}
	return true
}

// Check the code and its file together under bootstrapMu so cleanup after
// a winning commit cannot appear as a missing file to a concurrent caller.
func (c bootstrapToken) check(supplied string) (int, string) {
	if !c.armed {
		return http.StatusServiceUnavailable, "Bootstrap arming failed — check the installation and restart the server"
	}
	if c.deadline.IsZero() {
		return http.StatusGone, "Already initialized — please log in at /login instead"
	}
	if !c.active() {
		return http.StatusGone, "Bootstrap window expired — restart the server to issue a new setup code"
	}
	// A replacement or removal invalidates this generation. Only a
	// server restart can issue a new one.
	current, err := os.Lstat(c.path)
	if err != nil || !os.SameFile(c.file, current) || !current.Mode().IsRegular() || current.Mode().Perm() != 0o600 {
		return http.StatusServiceUnavailable, "Setup code file unavailable — restart the server to issue a new code"
	}
	digest := sha256.Sum256([]byte(supplied))
	if subtle.ConstantTimeCompare(digest[:], c.digest[:]) != 1 {
		return http.StatusForbidden, "A valid setup code is required"
	}
	return http.StatusOK, ""
}

// The committed user row closes setup even if removing the code fails.
// Never unlink a different file installed at the same path.
func (h *AuthHandler) closeBootstrapWindow() {
	h.bootstrapMu.Lock()
	defer h.bootstrapMu.Unlock()
	c := h.bootstrap
	h.bootstrap = bootstrapToken{armed: true}
	if c.file == nil {
		return
	}
	current, err := os.Lstat(c.path)
	if err == nil && os.SameFile(c.file, current) {
		err = os.Remove(c.path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		h.logger.Warn("could not remove consumed setup code", "error", err)
	}
}
