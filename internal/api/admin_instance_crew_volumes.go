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
// The cleanup controller removes a labelled crew volume on its own once its
// crew is gone and the grace period has passed. A volume from an older
// install carries no owner labels, so nothing removes it automatically: this
// is the explicit action that matches those names against the crew ids in
// the database. It never touches a volume of a live crew, one labelled for
// another installation or one a container references.
func (r *Router) pruneCrewVolumes(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Orphaned bool `json:"orphaned"`
		DryRun   bool `json:"dry_run"`
	}
	if req.Body != nil {
		dec := json.NewDecoder(io.LimitReader(req.Body, 1<<16))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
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
	res, err := r.containerCleanup.PruneCrewVolumes(req.Context(), body.DryRun)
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
