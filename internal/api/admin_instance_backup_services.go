package api

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

type landServicesRequest struct {
	DryRun bool `json:"dry_run"`
}
type landServicesResponse struct {
	Images int  `json:"images"`
	DryRun bool `json:"dry_run"`
}

// LandServices imports the verified service images staged by offline recover.
// Clearing maintenance and recording the audit are one database transaction.
func (h *InstanceBackupsHandler) LandServices(w http.ResponseWriter, r *http.Request) {
	var req landServicesRequest
	if r.ContentLength != 0 && !decodeInstanceBody(w, r, &req) {
		return
	}
	cfg := h.recoveryConfig()
	if cfg.DataDir == "" {
		replyError(w, http.StatusServiceUnavailable, "recovered data directory is not configured")
		return
	}
	if staged, err := serviceLandingStaged(cfg.DataDir); err != nil {
		h.fail(w, "inspect staged service data", err)
		return
	} else if !staged {
		// Nothing was staged (the bundle had no service data, or it already
		// landed): a preview has nothing to verify, a landing nothing to do.
		if req.DryRun {
			writeJSON(w, http.StatusOK, landServicesResponse{Images: 0, DryRun: true})
			return
		}
		replyError(w, http.StatusConflict, "no recovered service data is staged on this host")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Minute)
	defer cancel()
	opts := backup.ServiceLandingOptions{DryRun: req.DryRun, Finalize: func(ctx context.Context, tx *sql.Tx, count int) error {
		return auditInstance(ctx, r, tx, "instance.services_landed", "backup_services", "", "", map[string]any{"images": count})
	}}
	count, err := backup.LandRecoveredServices(ctx, h.db, cfg.DataDir, cfg.ServiceSnapshots, opts)
	if err != nil {
		h.fail(w, "land service data", err)
		return
	}
	writeJSON(w, http.StatusOK, landServicesResponse{Images: count, DryRun: req.DryRun})
}

// serviceLandingStaged reports whether offline recover left a service landing
// plan, published or pending, in the data directory. Only its absence is
// "nothing staged": a plan that exists but does not verify stays an error.
func serviceLandingStaged(dataDir string) (bool, error) {
	dir := filepath.Join(dataDir, backup.RecoveredServicesDir)
	// landing.json is the published plan; .landing-*.json are pending ones.
	if _, err := os.Stat(filepath.Join(dir, "landing.json")); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	pending, err := filepath.Glob(filepath.Join(dir, ".landing-*.json"))
	if err != nil {
		return false, err
	}
	return len(pending) > 0, nil
}
