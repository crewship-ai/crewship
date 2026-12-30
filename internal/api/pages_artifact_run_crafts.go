package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// Agent access modes for the other artifact kinds (#5317 step 5.3).
//
// A Design reuses the artifact project's run scope unchanged: the same reach
// kinds (referenced, created, consented, standing, folder), the same
// intersection with the human as an ordinary member, the same per-run read
// limit and the same audit row. Its exact-run consent is the artifact
// project's own (artifact_project_run_consents), so artifactRunReach already
// sees it. The kind's handler checks that its family is enabled, so the
// project family gate of checkScopedArtifactRun does not apply to it.

// scopedRunKindKey marks a flag-on run check made by a kind other than an
// artifact project. Only server code sets it, inside the access transaction.
type scopedRunKindKey struct{}

type scopedRunKind struct {
	// FamilyChecked: the kind's handler has already checked that its own
	// family is enabled for the workspace.
	FamilyChecked bool
	// AttachedWrites: attaching the document is itself the human's consent to
	// edit it (a native Craft document in chat). Any other attachment is read
	// only.
	AttachedWrites bool
	// DelegatedEdits: under the human's exact-run consent the run also writes a
	// document its human does not own, when the owner gave the agent Edit. The
	// kind checks the human's own Edit right itself (a Design).
	DelegatedEdits bool
}

func withScopedRunKind(ctx context.Context, k scopedRunKind) context.Context {
	return context.WithValue(ctx, scopedRunKindKey{}, k)
}

func scopedRunFamilyChecked(ctx context.Context) bool {
	k, _ := ctx.Value(scopedRunKindKey{}).(scopedRunKind)
	return k.FamilyChecked
}

func scopedRunAttachedWrites(ctx context.Context) bool {
	k, _ := ctx.Value(scopedRunKindKey{}).(scopedRunKind)
	return k.AttachedWrites
}

func scopedRunDelegatedEdits(ctx context.Context) bool {
	k, _ := ctx.Value(scopedRunKindKey{}).(scopedRunKind)
	return k.DelegatedEdits
}

// designScopedRunAuthority is designAuthority for a flag-on chat run. The
// scope check refuses an unreached Design like a missing one; a write also
// needs the human's own edit right as an ordinary member (the scope check
// already requires that the reach is created or consented, and that the human
// owns it or, when consented, that its owner gave the agent Edit).
func (h *PageHandler) designScopedRunAuthority(ctx context.Context, tx *sql.Tx, stamp *designAuthorityStamp, a *artifactRunAuthority, k artifacts.VersionKey, userID string, write bool) (string, error) {
	if a.WorkspaceID != k.WorkspaceID || a.HumanUserID != userID {
		return "", errDesignAccess
	}
	rec, err := h.loadPageForRead(ctx, k.WorkspaceID, "@"+k.PageID)
	if err != nil {
		return "", errArtifactRefNotFound
	}
	actor, err := h.authorizeScopedArtifactRun(withScopedRunKind(ctx, scopedRunKind{FamilyChecked: true, DelegatedEdits: true}), tx, a, k.WorkspaceID, rec, write, false)
	if err != nil {
		if errors.Is(err, errArtifactProjectAccess) {
			return "", errDesignAccess
		}
		return "", err
	}
	if write {
		edit, err := h.delegableEdit(ctx, k.WorkspaceID, a.HumanUserID, rec)
		if err != nil {
			return "", err
		}
		if !edit {
			return "", errDesignAccess
		}
	}
	if err = designCaptureGenerations(ctx, tx, k); err != nil {
		return "", err
	}
	revision, err := designAuthorityRevision(ctx, tx, k.WorkspaceID)
	if err != nil {
		return "", err
	}
	return stamp.admit(actor, revision)
}

// designScopedRunLive decides, for a flag-on run whose write probe failed,
// whether it still reads the latest version (amendment 7): an Editor's run
// reads the latest, a Viewer's or Commenter's the shared version. A folder's
// rule alone never opens more than the shared one. It is asked
// only after the read authorization admitted the run.
func (h *PageHandler) designScopedRunLive(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority, k artifacts.VersionKey) (bool, error) {
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	rec, err := h.loadPageForRead(ctx, k.WorkspaceID, "@"+k.PageID)
	if err != nil {
		return false, err
	}
	if sharedOnly, err := h.runReadsSharedOnly(ctx, tx, rec); err != nil || sharedOnly {
		return false, err
	}
	return h.delegableEdit(ctx, k.WorkspaceID, a.HumanUserID, rec)
}

// designScopedRun returns the run when this Design request is a flag-on chat
// run, read through the caller's transaction.
func (h *PageHandler) designScopedRun(ctx context.Context, tx *sql.Tx) *artifactRunAuthority {
	return h.artifactRunModesRun(context.WithValue(ctx, pageAuthReaderKey{}, tx))
}

// designAuditProbe marks a Design request whose authorization only checks
// access (a pre-read before the write's own transaction, or a capability
// probe): it records no agent-run audit row.
func designAuditProbe(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), artifactAuditProbeKey{}, true))
}

func designAuditProbeContext(ctx context.Context) context.Context {
	return artifactAuditProbeContext(ctx)
}

// artifactAuditProbeContext marks an authorization that only checks access:
// it records no agent-run audit row.
func artifactAuditProbeContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, artifactAuditProbeKey{}, true)
}

// recordConsentedRunAccess audits a chat run's access to an artifact
// that it reaches only through its kind's own exact-run consent: a GridCraft
// (Sheet) or Mooring mandate, or a Document drafting or iteration consent.
// Those kinds keep their consent path with the flag on, because their writes
// are bound to a mandate's targets, base revision and lease; the access is
// audited in its own transaction, failing closed. With the flag on it is also
// intersected with the human as an ordinary member; with it off the consent
// alone decides, as before, and the access is recorded all the same.
func (h *PageHandler) recordConsentedRunAccess(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority, pageID, operation string) error {
	return h.recordKindRunAccess(ctx, tx, a, pageID, runReachConsented, operation)
}

// recordKindRunAccess is recordConsentedRunAccess with an explicit reach: a
// Document an agent creates under its creation consent is recorded as created.
func (h *PageHandler) recordKindRunAccess(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority, pageID, reach, operation string) error {
	if tx != nil {
		ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	}
	if a == nil {
		return nil
	}
	if tx == nil {
		return errors.New("agent run artifact audit needs the access transaction")
	}
	if !h.artifactRunModesOn(ctx, a.WorkspaceID) {
		if reach == runReachCreated {
			return nil // document_creations already names the run and its human
		}
		return recordAgentRunArtifactAccess(ctx, tx, a, pageID, reach, operation)
	}
	viewer, err := h.delegableViewer(ctx, a.WorkspaceID, a.HumanUserID)
	if err != nil {
		return err
	}
	if ok, err := h.delegableRead(ctx, a.WorkspaceID, pageID, viewer); err != nil {
		return err
	} else if !ok {
		return errArtifactRefNotFound
	}
	return recordAgentRunArtifactAccess(ctx, tx, a, pageID, reach, operation)
}
