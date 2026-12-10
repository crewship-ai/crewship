package api

import (
	"context"
	"database/sql"
	"errors"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/mooring"
)

var errCraftNativeAccess = errors.New("native Craft access denied")

// errCraftNativeShareOwner refuses a share from someone who may edit but does
// not own the Page. They already hold a session, so the refusal reveals nothing.
var errCraftNativeShareOwner = errors.New("only the page owner may share a version")

// craftNativeShareIntentKey marks the authorization of a shared-pin write.
type craftNativeShareIntentKey struct{}

// craftNativeMayShare is PRD §5's "only the owner can share a version" over a proof
// read in the caller's transaction. Owner is the person named on the Page. Edit
// rights, a folder ACL and the workspace OWNER/ADMIN roles never qualify, and a
// crew-owned Page names no person, so nobody shares it, as on Project and Design.
func craftNativeMayShare(proof craftNativeProof, entry *craftNativeSession) bool {
	return proof.record != nil && proof.record.OwnerUserID != "" && proof.record.OwnerUserID == entry.source.UserID
}

type craftNativeProof struct {
	workspaceEpoch, memberID string
	memberRevision           int64
	expiry                   time.Time
	record                   *pageRecord
	application              string
	pin                      craftNativeDocumentPin
	// privateRead is current authority over everything but the shared pin:
	// latest bytes, history and proposals. Read and Comment never carry it.
	privateRead bool
	// crewRead: this reader reaches the page as a crew's shared document
	// (crew_shared_documents.go), so its preview is the latest saved version.
	crewRead bool
}

// Canonical Page policy, evaluated in the caller's protected SQL transaction.
// This has no collaboration document, Yrs session, or agent admission dependency.
func (m *craftNativeHTTP) pageAuthority(ctx context.Context, tx *sql.Tx, source auth.OriginalCredential, scope mooring.EditLeaseScope, write bool) (craftNativeProof, error) {
	return m.pageAuthorityForView(ctx, tx, source, scope, write, false)
}

// sharedPreview permits canonical Comment visibility only for the separate
// shared snapshot selector. It cannot open a native editor admission.
func (m *craftNativeHTTP) pageAuthorityForView(ctx context.Context, tx *sql.Tx, source auth.OriginalCredential, scope mooring.EditLeaseScope, write, sharedPreview bool) (craftNativeProof, error) {
	var result craftNativeProof
	required := "pages:read"
	if write {
		required = "pages:write"
	}
	expiry, err := validateOriginalHumanCredential(ctx, tx, source, required)
	if err != nil {
		return result, err
	}
	ctx = context.WithValue(context.WithValue(ctx, pageAuthReaderKey{}, tx), ctxRole, "")
	// The page is loaded as the original human whose authority this is. An
	// agent's tool call carries no session user, so without this a private
	// document in the author's personal space was unreachable for the very
	// task Q16 lets change it directly (#5579). Docs iteration does the same.
	ctx = context.WithValue(ctx, ctxUser, &AuthUser{ID: source.UserID})
	rec, err := m.pages.loadPageForRead(ctx, scope.WorkspaceID, "@"+scope.ArtifactID)
	if err != nil {
		return result, err
	}
	if rec.FolderID != "" {
		var local bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM page_folders WHERE id=? AND workspace_id=?)`, rec.FolderID, scope.WorkspaceID).Scan(&local); err != nil {
			return result, err
		}
		if !local {
			return result, errCraftNativeAccess
		}
	}
	role, err := m.pages.liveContentHumanRole(ctx, scope.WorkspaceID, source.UserID)
	if err != nil {
		return result, err
	}
	ctx = context.WithValue(ctx, ctxRole, role)
	viewer, err := m.pages.loadViewer(ctx, scope.WorkspaceID, source.UserID)
	if err != nil {
		return result, err
	}
	visible, err := m.pages.canSeePage(ctx, scope.WorkspaceID, rec, nil, viewer)
	if err != nil {
		return result, err
	}
	// A crew's shared document: content access by crew membership (crew_shared_documents.go).
	crewRead, crewWrite, err := crewSharedContentAccess(ctx, tx, scope.WorkspaceID, rec.ID, source.UserID, role)
	if err != nil {
		return result, err
	}
	if !write && !sharedPreview && !crewRead && !m.pages.mayReadNativeWithoutComment(ctx, scope.WorkspaceID, rec, viewer) {
		return result, errCraftNativeAccess
	}
	if !visible && !crewRead || write && !crewWrite && !m.pages.mayEditSpec(ctx, scope.WorkspaceID, source.UserID, role, rec) {
		return result, errCraftNativeAccess
	}
	if err = tx.QueryRowContext(ctx, `SELECT d.application_id,d.engine_revision,d.engine_sha256,d.editor_bundle,CAST(w.authority_revision AS TEXT),wm.id,wm.access_revision FROM craft_native_documents d JOIN workspaces w ON w.id=d.workspace_id JOIN workspace_members wm ON wm.workspace_id=w.id WHERE d.page_id=? AND d.workspace_id=? AND wm.user_id=? AND w.deleted_at IS NULL`, scope.ArtifactID, scope.WorkspaceID, source.UserID).Scan(&result.application, &result.pin.revision, &result.pin.sha256, &result.pin.bundle, &result.workspaceEpoch, &result.memberID, &result.memberRevision); err != nil {
		return result, err
	}
	if !craftapps.IsApplication(result.application) {
		return result, errCraftNativeAccess
	}
	if result.memberID == "" || result.memberRevision < 1 || result.workspaceEpoch == "" || !expiry.IsZero() && !time.Now().Before(expiry) {
		return result, errCraftNativeAccess
	}
	result.record = rec
	result.expiry = expiry
	result.crewRead = crewRead
	result.privateRead = write || crewRead || m.pages.mayReadNativePrivate(ctx, scope.WorkspaceID, source.UserID, role, rec)
	return result, nil
}

// Authentication precedes admission. A source reference alone is never a bearer.
func craftNativeHuman(ctx context.Context) (auth.OriginalCredential, error) {
	var zero auth.OriginalCredential
	user, source := UserFromContext(ctx), auth.OriginalCredentialFromContext(ctx)
	if user == nil || source == nil || !source.Valid() || user.OriginalCredential == nil || *user.OriginalCredential != *source || source.UserID != user.ID || AuthKindFromContext(ctx) != source.Kind || InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" || projectAgentFrom(ctx) != nil || ctx.Value(artifactRunKey{}) != nil {
		return zero, errCraftNativeAccess
	}
	switch source.Kind {
	case AuthKindSession:
		if user.SessionID != source.ID || user.TokenID != "" {
			return zero, errCraftNativeAccess
		}
	case AuthKindCLIToken:
		if user.TokenID != source.ID || user.SessionID != "" {
			return zero, errCraftNativeAccess
		}
	default:
		return zero, errCraftNativeAccess
	}
	return *source, nil
}
