package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// pruneCrewVolumes is POST /api/v1/admin/instance/crew-volumes/prune, behind
// `crewship crew volumes prune --orphaned [--dry-run]`.
//
// Deletion takes a concrete list from the preview and rechecks ownership,
// references and crew state. Legacy volumes are visible in the preview.
func (r *Router) pruneCrewVolumes(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Orphaned bool                                 `json:"orphaned"`
		DryRun   bool                                 `json:"dry_run"`
		Targets  []resourcelifecycle.CrewVolumeTarget `json:"targets,omitempty"`
	}
	if req.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, resourcelifecycle.CrewVolumePruneRequestMaxBytes))
		dec.DisallowUnknownFields()
		if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF {
			writeProblem(w, req, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	// Orphaned is the only selection there is. Requiring it keeps the
	// request saying what it removes, so a later selection cannot turn an
	// old script into a wider delete.
	if !body.Orphaned {
		writeProblem(w, req, http.StatusBadRequest, "orphaned must be true: only volumes whose crew is gone can be pruned")
		return
	}
	if body.DryRun != (len(body.Targets) == 0) {
		writeProblem(w, req, http.StatusBadRequest, "send targets from the dry run only when requesting deletion")
		return
	}
	for _, target := range body.Targets {
		if target.Name == "" || target.CreatedAt == "" {
			writeProblem(w, req, http.StatusBadRequest, "each target must include name and created_at from the dry run")
			return
		}
	}
	res, err := r.containerCleanup.PruneCrewVolumes(req.Context(), body.DryRun, body.Targets)
	if errors.Is(err, resourcelifecycle.ErrCrewVolumesUnsupported) {
		writeProblem(w, req, http.StatusServiceUnavailable, "this server's container runtime keeps no crew volumes it can prune")
		return
	}
	if err != nil {
		replyInternalError(w, r.logger, "prune crew volumes", err)
		return
	}
	if !res.DryRun {
		removed := 0
		for _, it := range res.Items {
			if it.Action == "removed" {
				removed++
			}
		}
		tx, err := r.db.BeginTx(req.Context(), nil)
		if err == nil {
			err = auditInstance(req.Context(), req, tx, "instance.crew_volumes_pruned", "crew_volumes", "", "", map[string]any{
				"scanned": res.Scanned, "candidates": len(res.Items), "removed": removed,
			})
			if err == nil {
				err = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
		}
		if err != nil {
			// The volumes are already gone; report them, and say the record
			// of it is missing rather than pretend the call failed.
			r.logger.Warn("crew volume prune audit failed", "error", err)
		}
	}
	writeJSON(w, http.StatusOK, res)
}
