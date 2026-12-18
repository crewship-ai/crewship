package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/crewship-ai/crewship/internal/config"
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

// Publish a complete, private file in one rename. Never truncate or write
// through the previous path, even if the last server stopped during setup.
func publishBootstrapCode(path, code string) (os.FileInfo, error) {
	if old, err := os.Lstat(path); err == nil {
		if !old.Mode().IsRegular() {
			return nil, errors.New("bootstrap-token must be a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".bootstrap-token-*.tmp")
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
	if err := os.Rename(f.Name(), path); err != nil {
		return nil, err
	}
	return info, nil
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
