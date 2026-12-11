package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// designMaxRuns bounds the engine runs of one operation. A rerun happens only
// when rights, the document or its versions changed during the previous run.
const designMaxRuns = 3

var errDesignWorkPending = errors.New("Design engine result pending")

// designWork holds the engine result that a fenced transaction depends on. The
// result is a pure function of its input, so it can be computed before the
// transaction that uses it.
type designWork struct {
	key  string
	done bool
	err  error
	run  func(context.Context) error
}

// need returns the outcome of run when it was computed for exactly this input
// under the current rights, document revision, latest and shared version.
// Otherwise it returns errDesignWorkPending, which the caller must return.
// run executes outside the transaction and must not use it.
func (work *designWork) need(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, input string, run func(context.Context) error) error {
	authority, err := designAuthorityRevision(ctx, tx, k.WorkspaceID)
	if err != nil {
		return err
	}
	var revision, latest, shared int64
	if err = tx.QueryRowContext(ctx, `SELECT d.revision,h.latest_version,h.shared_version FROM artifact_design_documents d JOIN artifact_version_heads h ON h.workspace_id=d.workspace_id AND h.page_id=d.page_id WHERE d.workspace_id=? AND d.page_id=?`, k.WorkspaceID, k.PageID).Scan(&revision, &latest, &shared); err != nil {
		return err
	}
	key := fmt.Sprintf("%s/%d/%d/%d/%s", authority, revision, latest, shared, input)
	if work.done && work.key == key {
		return work.err
	}
	work.key, work.done, work.run = key, false, run
	return errDesignWorkPending
}

// designWorkTx is designAuthorizedTx for an fn that needs the engine. The
// writer fence is global, so the engine never runs under it: the transaction
// that first asks for a result is rolled back with everything it recorded, the
// engine runs, and the whole transaction runs again with fresh authority. Only
// that last transaction commits, so its checks, audit receipt and writes belong
// to the result the caller releases. fn can run several times and must assign
// every output on each run. The caller holds the room lock.
func (h *PageHandler) designWorkTx(r *http.Request, k artifacts.VersionKey, authorize func() artifacts.VersionAuthorize, fn func(context.Context, *sql.Tx, string, *designWork) error) error {
	work := &designWork{}
	for runs := 0; ; runs++ {
		rollbackAudit := designAdminAuditCheckpoint(r)
		err := h.designAuthorizedTx(r, k, authorize(), func(ctx context.Context, tx *sql.Tx, actor string) error {
			return fn(ctx, tx, actor, work)
		})
		if !errors.Is(err, errDesignWorkPending) {
			return err
		}
		rollbackAudit()
		if runs == designMaxRuns {
			return artifacts.ErrVersionConflict
		}
		work.err = work.run(r.Context())
		work.done = true
		if work.err != nil && r.Context().Err() != nil {
			return work.err
		}
	}
}
