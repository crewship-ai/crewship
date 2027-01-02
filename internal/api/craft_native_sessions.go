package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
)

type craftNativeStreamKey struct{}

func craftNativeOpaque() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
func (m *craftNativeHTTP) leaseAuthority(ctx context.Context, tx *sql.Tx, a mooring.EditLeaseAccess) error {
	if _, ok := ctx.Value(craftNativeAgentStoppedKey{}).(*craftNativeAgentStoppedProof); ok {
		if m.agents == nil {
			return errCraftNativeAgentDenied
		}
		return m.agents.authorizeStoppedLease(ctx, tx, a)
	}
	if _, ok := ctx.Value(craftNativeAgentCancelKey{}).(*craftNativeAgentCancelProof); ok {
		if m.agents == nil {
			return errCraftNativeAgentDenied
		}
		return m.agents.authorizeCancel(ctx, tx, a)
	}
	if _, ok := ctx.Value(craftNativeAgentContextKey{}).(*craftNativeAgentCall); ok {
		if m.agents == nil {
			return errCraftNativeAgentDenied
		}
		return m.agents.authorizeLease(ctx, tx, a)
	}
	m.mu.Lock()
	entry := m.sessionsByID[a.Principal.SessionID]
	m.mu.Unlock()
	if entry == nil || entry.scope != a.Scope || a.Principal.ActorID != "user:"+entry.source.UserID || a.Intent == "revoke" {
		return errCraftNativeAccess
	}
	// Letting go of the Sheet is allowed while its results are missing: a recalculation waits for it.
	if a.Intent == "release" {
		ctx = context.WithValue(ctx, sheetCalculationBypassKey{}, true)
	}
	_, err := m.checkEntry(ctx, tx, entry, a.Intent != "read")
	return err
}
func (m *craftNativeHTTP) checkEntry(ctx context.Context, tx *sql.Tx, entry *craftNativeSession, write bool) (craftNativeProof, error) {
	proof, err := m.pageAuthority(ctx, tx, entry.source, entry.scope, write)
	if err != nil {
		return proof, err
	}
	// No epoch rebinding after a revoke/regain cycle: the captured user and Page
	// generations move for every change whose recipients include this user or
	// this Page. The broad workspace delivery epoch is deliberately not compared;
	// it also moves for other Pages, other grantees and new members (dev3 F1).
	if proof.application != entry.application || (entry.application == "wordcraft" && proof.pin != entry.pin) || proof.memberID != entry.memberID || proof.memberRevision != entry.memberRevision {
		return proof, errCraftNativeAccess
	}
	if err = craftNativeGenerationsCurrent(ctx, tx, entry); err != nil {
		return proof, err
	}
	if entry.chatID != "" {
		linked, err := craftRealtimeChatLinked(ctx, tx, entry.scope, entry.chatID, entry.source.UserID)
		if err != nil {
			return proof, err
		}
		if !linked || !proof.privateRead {
			return proof, errCraftNativeAccess
		}
	}
	if write {
		if err = m.checkChatSheetWrite(ctx, tx, entry.scope, entry.application); err != nil {
			return proof, err
		}
		if entry.application == "gridcraft" && ctx.Value(sheetCalculationBypassKey{}) == nil {
			if err = m.recalculations.fence(ctx, tx, entry.scope, ctx.Value(sheetSavingKey{}) != nil, sheetPersonOf(entry)); err != nil {
				return proof, err
			}
		}
	}
	boot, now, err := m.clock.Now()
	if err != nil || boot != entry.boot || now < 0 || now >= entry.deadline {
		return proof, errCraftNativeAccess
	}
	return proof, nil
}
func (m *craftNativeHTTP) bound(r *http.Request) (*craftNativeSession, error) {
	return m.boundForDelivery(r, false, nil)
}

// A reader stream selects its visible version in the same snapshot as the
// authority check. Never derive it from a pending or completed operation.
func (m *craftNativeHTTP) boundForDelivery(r *http.Request, editor bool, version *int64) (*craftNativeSession, error) {
	if !m.enabled || m.pages == nil || m.clock == nil {
		return nil, errCraftNativeAccess
	}
	token := r.Header.Get("X-Craft-Session")
	if len(token) != 64 {
		return nil, errCraftNativeAccess
	}
	hash := sha256.Sum256([]byte(token))
	m.mu.Lock()
	entry := m.sessionsByHash[hash]
	m.mu.Unlock()
	if entry == nil {
		return nil, errCraftNativeAccess
	}
	source, err := craftNativeHuman(r.Context())
	if err != nil {
		return nil, err
	}
	original := entry.source
	// A renewed JWT may shorten its accepted horizon, never replace the captured
	// source identity/epoch or extend this admission's original monotonic cap.
	if source.UserID != original.UserID || source.Kind != original.Kind || source.ID != original.ID || source.Binding != original.Binding || source.UserAuthorityRevision != original.UserAuthorityRevision || WorkspaceIDFromContext(r.Context()) != entry.scope.WorkspaceID {
		return nil, errCraftNativeAccess
	}
	// This check only reads and always rolls back. ReadOnly keeps it from taking
	// the write lock; its snapshot starts here, so it sees every committed revoke.
	tx, err := m.pages.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	rec, err := m.pages.loadPageForRead(ctx, entry.scope.WorkspaceID, r.PathValue("slug"))
	if err != nil || rec.ID != entry.scope.ArtifactID {
		return nil, errCraftNativeAccess
	}
	// An established server stream may use a separately authenticated renewal
	// published for this same connection. Ordinary HTTP still validates its
	// own current JWT horizon; the private stream marker is never a wire input.
	if stream, ok := r.Context().Value(craftNativeStreamKey{}).(string); !ok || stream != entry.id {
		if _, err = validateOriginalHumanCredential(ctx, tx, source, "pages:read"); err != nil {
			return nil, err
		}
	}
	proof, err := m.checkEntry(ctx, tx, entry, false)
	if err != nil {
		return nil, err
	}
	// Recheck Edit in the same snapshot as Read, even for an admission
	// that still has private read or was originally a realtime writer.
	if editor {
		edit, err := m.checkEntry(ctx, tx, entry, true)
		if err != nil {
			return nil, err
		}
		if entry.chatID != "" && (!entry.realtimeWrite || !craftNativePersonalSpace(edit.record, entry.source.UserID) || !m.apps.in(tx).allows(ctx, entry.application, craftapps.OpContinue)) {
			return nil, errCraftNativeAccess
		}
	}
	if version != nil {
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(CASE WHEN ? THEN latest_version ELSE shared_version END,0)
   FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, proof.privateRead, entry.scope.WorkspaceID, entry.scope.ArtifactID).Scan(version)
		if err == sql.ErrNoRows {
			*version = 0
		} else if err != nil {
			return nil, err
		}
	}
	return entry, nil
}
func craftNativePrincipal(entry *craftNativeSession) mooring.EditLeasePrincipal {
	return mooring.EditLeasePrincipal{ActorID: "user:" + entry.source.UserID, SessionID: entry.id}
}
