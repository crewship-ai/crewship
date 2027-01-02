package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

const journalCraftNativePreviewShared journal.EntryType = "craft.native_preview_shared"

var errCraftNativeShareAudit = errors.New("native preview audit unavailable")

// craftNativePreviewAfterProof runs between the reader's proof and the read in
// tests, which change the reader's access there.
var craftNativePreviewAfterProof func()

type craftNativePreviewResponse struct {
	craftNativePreviewMetadata
	Bytes []byte `json:"bytes"`
}

type craftNativePreviewMetadata struct {
	Version       string `json:"version"`
	Format        string `json:"format,omitempty"`
	ApplicationID string `json:"applicationId"`
	EnginePin     string `json:"enginePin"`
	EditorBundle  string `json:"editorBundle"`
	EditorURL     string `json:"editorURL"`
	// Latest: this is the document's latest saved version (a crew reader of
	// the crew's document), not the version its owner published.
	Latest bool `json:"latest,omitempty"`
	// CalculationWarning says that results in this version may be missing or wrong.
	CalculationWarning string `json:"calculationWarning,omitempty"`
}

func (d *craftNativeDocumentsHTTP) preview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if d == nil || d.human == nil || !d.human.enabled {
		craftNativeDocumentError(w, mooring.ErrNativeDisabled)
		return
	}
	h := d.human
	source, err := craftNativeHuman(r.Context())
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	scope := mooring.EditLeaseScope{WorkspaceID: WorkspaceIDFromContext(r.Context())}
	tx, err := h.pages.db.BeginTx(r.Context(), nil)
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	rec, err := h.pages.loadPageForRead(ctx, scope.WorkspaceID, r.PathValue("slug"))
	if err != nil {
		_ = tx.Rollback()
		craftNativeHTTPError(w, err)
		return
	}
	scope.ArtifactID = rec.ID
	proof, err := h.pageAuthorityForView(ctx, tx, source, scope, false, true)
	_ = tx.Rollback()
	// The crew works on one document, so a reader who reaches it through the
	// crew (a crew VIEWER, or a member while someone else holds the lock)
	// previews its latest saved version. Anyone else, including a person the
	// owner granted read or comment, keeps getting the published version. The
	// choice is this reader's, and is held again in the read's transaction.
	latest := proof.crewRead
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	if craftNativePreviewAfterProof != nil {
		craftNativePreviewAfterProof()
	}
	qualified, ok := d.resolveDocument(proof.application, proof.pin)
	if !ok {
		craftNativeDocumentError(w, missingNativeDocumentProfile(proof.application))
		return
	}
	profile := qualified.application
	cfg := profile.Store
	cfg.Enabled = true
	cfg.Leases = h.leases
	var readRecord *pageRecord
	cfg.Authorize = func(ctx context.Context, tx *sql.Tx, k mooring.EditLeaseScope, intent string) (mooring.EditLeasePrincipal, error) {
		readRecord = nil
		if k != scope || !(intent == "preview" && !latest || intent == "read" && latest) {
			return mooring.EditLeasePrincipal{}, errCraftNativeAccess
		}
		current, err := h.pageAuthorityForView(ctx, tx, source, k, false, true)
		if err != nil {
			return mooring.EditLeasePrincipal{}, err
		}
		if current.crewRead != latest {
			return mooring.EditLeasePrincipal{}, errCraftNativeAccess
		}
		if current.application != proof.application || (proof.application == "wordcraft" && current.pin != proof.pin) || current.workspaceEpoch != proof.workspaceEpoch || current.memberID != proof.memberID || current.memberRevision != proof.memberRevision || current.record == nil || current.record.ID != rec.ID {
			return mooring.EditLeasePrincipal{}, errCraftNativeAccess
		}
		// The audit below decides on the custodian of this transaction's read.
		readRecord = current.record
		return mooring.EditLeasePrincipal{ActorID: "user:" + source.UserID}, nil
	}
	store := mooring.NewNativeStore(h.pages.db, cfg)
	var state artifacts.VersionState
	if latest {
		state, err = store.Read(r.Context(), scope)
	} else {
		state, err = store.ReadShared(r.Context(), scope)
	}
	if errors.Is(err, artifacts.ErrVersionNotFound) {
		replyError(w, 404, "shared native preview unavailable")
		return
	}
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	file, err := store.DocumentFile(state.Manifest)
	format := craftWorkbookResponseFormat(file)
	if errors.Is(err, mooring.ErrNativeLegacy) {
		format = file.Format
	} else if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if readRecord == nil {
		craftNativeDocumentError(w, errCraftNativeAccess)
		return
	}
	if !h.pages.auditPrivateOwnerAccess(w, r, readRecord) {
		return
	}
	out := craftNativePreviewMetadata{Version: strconv.FormatInt(state.Manifest.Version, 10), Format: format, ApplicationID: proof.application, EnginePin: store.EnginePin(), EditorBundle: cfg.EditorBundle, EditorURL: profile.EditorURL, Latest: latest}
	if proof.application == craftapps.Sheet {
		if out.CalculationWarning, err = d.recalculations.warning(r.Context(), scope, state.Manifest.Version); err != nil {
			replyError(w, 503, "Sheet calculation state unavailable")
			return
		}
	}
	w.Header().Add("Vary", "Accept")
	binary := (format == "xlsx" || format == "xlsm") && wantsWorkbookBinary(r)
	if craftReadUnchanged(w, r, craftReadPreview, scope, binary, out, file.Content) {
		return
	}
	if binary {
		writeWorkbookBinary(w, out, file.Content)
		return
	}
	writeJSON(w, 200, craftNativePreviewResponse{craftNativePreviewMetadata: out, Bytes: file.Content})
}

type craftNativeShareBody struct {
	WorkspaceID   string `json:"workspaceId"`
	PageID        string `json:"pageId"`
	ApplicationID string `json:"applicationId"`
	EnginePin     string `json:"enginePin"`
	SessionID     string `json:"sessionId"`
	Generation    string `json:"generation"`
	BaseVersion   string `json:"baseVersion"`
	TargetVersion string `json:"targetVersion"`
}

func (d *craftNativeDocumentsHTTP) shareSnapshot(w http.ResponseWriter, r *http.Request) {
	r, entry, store, _, err := d.bind(r)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if !d.human.apps.allows(r.Context(), entry.application, craftapps.OpContinue) {
		d.human.apps.refuse(w, r.Context(), entry.application)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var body craftNativeShareBody
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	var trailing any
	if decoder.Decode(&body) != nil || decoder.Decode(&trailing) != io.EOF {
		replyError(w, 400, "invalid native share request")
		return
	}
	generation, err := craftNativeGeneration(body.Generation)
	base, baseErr := craftNativeVersion(body.BaseVersion)
	target, targetErr := craftNativeVersion(body.TargetVersion)
	if err != nil || baseErr != nil || targetErr != nil || body.WorkspaceID != entry.scope.WorkspaceID || body.PageID != entry.scope.ArtifactID || body.ApplicationID != entry.application || body.SessionID != entry.id || body.EnginePin != store.EnginePin() {
		replyError(w, 400, "native share binding mismatch")
		return
	}
	lease := mooring.EditLease{Scope: entry.scope, Holder: craftNativePrincipal(entry), Generation: generation}
	if entry.application == craftapps.Sheet {
		if err = d.recalculations.shareGate(r.Context(), entry.scope, target, sheetPersonOf(entry)); err != nil {
			replyNativeShareError(w, err)
			return
		}
	}
	var notify func()
	err = store.Share(context.WithValue(r.Context(), craftNativeShareIntentKey{}, true), lease, base, target, func(ctx context.Context, tx *sql.Tx, actor string) error {
		if actor != craftNativePrincipal(entry).ActorID {
			return errCraftNativeAccess
		}
		if entry.application == craftapps.Sheet {
			if e := d.recalculations.shareFence(ctx, tx, entry.scope, target, sheetPersonOf(entry)); e != nil {
				return e
			}
		}
		user := entry.source.UserID
		if _, e := tx.ExecContext(ctx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at) VALUES(?,?,?,?,?,?,?,?)`, generateCUID(), entry.scope.WorkspaceID, user, string(journalCraftNativePreviewShared), "page", entry.scope.ArtifactID, fmt.Sprintf(`{"version":%d}`, target), tsformat.Format(d.human.pages.clock.Now())); e != nil {
			return fmt.Errorf("%w: %w", errCraftNativeShareAudit, e)
		}
		var e error
		notify, e = appendAuthorizationAudit(ctx, tx, d.human.pages.journal, journal.Entry{WorkspaceID: entry.scope.WorkspaceID, Type: journalCraftNativePreviewShared, ActorType: journal.ActorUser, ActorID: user, Summary: "Native Craft shared preview selected", Payload: map[string]any{"page_id": entry.scope.ArtifactID, "version": target, "application": entry.application}})
		if e != nil {
			return fmt.Errorf("%w: %w", errCraftNativeShareAudit, e)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errCraftNativeShareAudit) {
			replyError(w, 500, "native preview publication audit unavailable")
		} else if errors.Is(err, errCraftNativeShareOwner) {
			replyError(w, 403, errCraftNativeShareOwner.Error())
		} else {
			replyNativeShareError(w, err)
		}
		return
	}
	if notify != nil {
		notify()
	}
	writeJSON(w, 200, craftNativeRestoreResponse{Version: body.TargetVersion, Durability: "node", IssuedBy: "crewship", Phase: "shared"})
}

// replyNativeShareError says why a Sheet version cannot be shared, or answers
// as for any other document.
func replyNativeShareError(w http.ResponseWriter, err error) {
	var refused *sheetShareRefused
	if errors.As(err, &refused) {
		replyCode(w, http.StatusConflict, refused.code, refused.message)
		return
	}
	craftNativeDocumentError(w, err)
}
