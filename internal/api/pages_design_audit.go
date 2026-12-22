package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

type designAdminAuditKey struct{}
type designAdminAuditScope struct {
	id, created, operation string
	action                 string
	// version, when set, is named in the record's metadata.
	version int64
	mu      sync.Mutex
	chain   []any
	notify  func()
}

func newDesignAdminAuditRequest(r *http.Request, operation string) *http.Request {
	scope := &designAdminAuditScope{id: generateCUID(), created: tsformat.Format(time.Now()), operation: operation}
	return r.WithContext(context.WithValue(r.Context(), designAdminAuditKey{}, scope))
}
func ensureDesignAdminAuditRequest(r *http.Request, write bool) *http.Request {
	if _, ok := r.Context().Value(designAdminAuditKey{}).(*designAdminAuditScope); ok {
		return r
	}
	operation := "read"
	if write {
		operation = "write"
	}
	return newDesignAdminAuditRequest(r, operation)
}

// A request/connection admission has one audit ID. Permission probes and
// websocket heartbeats verify that record instead of producing new events.
// An incoming websocket edit gets a fresh ID and commits its audit with data.
func (h *PageHandler) recordDesignAdminAccess(ctx context.Context, tx *sql.Tx, r *http.Request, k artifacts.VersionKey, actor, ownerUser, ownerCrew string) error {
	return h.recordWorkspaceAdminArtifactAccess(ctx, tx, r, k, actor, ownerUser, ownerCrew, "design.workspace_admin_accessed", "Workspace administrator accessed a Design")
}

// recordWorkspaceAdminArtifactAccess is the in-transaction audit of PRD §5
// for versioned artifact engines (Design, artifact Projects and the Slides,
// Dashboard data and comments built on them): one audit_logs row plus its
// chained journal entry per request admission, committed with the read it
// authorizes. Repeated authority callbacks of the same request (fenced
// rechecks, comments, write probes) re-verify that one row instead of adding
// rows, so every admission stays traceable to exactly one record.
func (h *PageHandler) recordWorkspaceAdminArtifactAccess(ctx context.Context, tx *sql.Tx, r *http.Request, k artifacts.VersionKey, actor, ownerUser, ownerCrew, action, summary string) error {
	scope, ok := r.Context().Value(designAdminAuditKey{}).(*designAdminAuditScope)
	if !ok {
		return errors.New("administrator artifact audit scope unavailable")
	}
	human := UserFromContext(ctx)
	if human == nil {
		return errDesignAccess
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	metadata := map[string]string{"operation": scope.operation, "owner_user_id": ownerUser, "owner_crew_id": ownerCrew, "actor": actor}
	if scope.version > 0 {
		metadata["version"] = strconv.FormatInt(scope.version, 10)
	}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	if scope.action != "" && scope.action != action {
		return errors.New("administrator artifact audit scope reused for another action")
	}
	scope.action = action
	args := []any{scope.id, k.WorkspaceID, human.ID, action, k.PageID, string(raw), scope.created}
	if _, err = tx.ExecContext(ctx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at) VALUES(?,?,?,?,'page',?,?,?) ON CONFLICT(id) DO NOTHING`, args...); err != nil {
		return err
	}
	// A read of a private artifact stays in audit_logs only, where the audit
	// listing shows it to the workspace OWNER and the artifact's owner alone.
	// The journal has no such audience filter (any member reads
	// GET /api/v1/journal), so publishing there would reveal the private
	// artifact, its owner and who read it.
	var private bool
	if err = tx.QueryRowContext(ctx, `SELECT private_audience FROM pages WHERE workspace_id=? AND id=?`, k.WorkspaceID, k.PageID).Scan(&private); err != nil {
		return err
	}
	if private {
		return h.acknowledgeWorkspaceAdminArtifactAudit(ctx, tx, args)
	}
	if scope.chain == nil {
		stamp, err := time.Parse(time.RFC3339Nano, scope.created)
		if err != nil {
			return err
		}
		notify, err := appendAuthorizationAudit(ctx, tx, h.journal, journal.Entry{
			ID: scope.id, TS: stamp, WorkspaceID: k.WorkspaceID,
			Type: classifyAuditAction(action), Severity: journal.SeverityNotice,
			ActorType: journal.ActorUser, ActorID: human.ID,
			Summary: summary,
			Payload: map[string]any{"action": action, "entity_type": "page", "entity_id": k.PageID, "metadata": metadata},
			Refs:    map[string]any{"entity_type": "page", "entity_id": k.PageID},
		})
		if err != nil {
			return err
		}
		// AppendTx acknowledges the exact keyed row. Keep its native frame so
		// later permission probes cannot bless a changed or missing receipt.
		scope.chain, err = pageGrantEventFrame(ctx, tx, scope.id)
		if err != nil {
			return err
		}
		scope.notify = notify
	}
	frame, err := pageGrantEventFrame(ctx, tx, scope.id)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(frame, scope.chain) {
		return errors.New("administrator artifact chained audit changed")
	}
	// Check the compliance row after the chained append too: a journal
	// trigger may otherwise change a previously acknowledged legacy row.
	return h.acknowledgeWorkspaceAdminArtifactAudit(ctx, tx, args)
}

// acknowledgeWorkspaceAdminArtifactAudit verifies the request's exact
// audit_logs row inside the read's transaction.
func (h *PageHandler) acknowledgeWorkspaceAdminArtifactAudit(ctx context.Context, tx *sql.Tx, args []any) error {
	var acknowledged bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM audit_logs WHERE id COLLATE BINARY=? AND workspace_id COLLATE BINARY=? AND user_id COLLATE BINARY=? AND action COLLATE BINARY=? AND entity_type='page' AND entity_id COLLATE BINARY=? AND metadata COLLATE BINARY=? AND created_at COLLATE BINARY=? AND ip_address IS NULL AND user_agent IS NULL)`, args...).Scan(&acknowledged)
	if err != nil {
		return err
	}
	if !acknowledged {
		return errors.New("administrator artifact audit was not durably acknowledged")
	}
	return nil
}

// designAdminAuditCheckpoint returns a function that restores the request's
// receipt to its state now. Call it after rolling back a transaction that will
// run again: its receipt row is gone and must be recorded anew.
func designAdminAuditCheckpoint(r *http.Request) func() {
	scope, ok := r.Context().Value(designAdminAuditKey{}).(*designAdminAuditScope)
	if !ok {
		return func() {}
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	action, chain, notify := scope.action, scope.chain, scope.notify
	return func() {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		scope.action, scope.chain, scope.notify = action, chain, notify
	}
}

// Call only after the transaction owning this request's receipt committed.
// Repeated websocket permission probes publish the admission receipt once.
func notifyDesignAdminAudit(r *http.Request) {
	scope, ok := r.Context().Value(designAdminAuditKey{}).(*designAdminAuditScope)
	if !ok {
		return
	}
	scope.mu.Lock()
	notify := scope.notify
	scope.notify = nil
	scope.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// Read-scoped manager credentials retain full Design read authority without
// becoming write credentials. Normal readers/commenters remain shared-only.
func (h *PageHandler) designManagerRead(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey) (bool, error) {
	human := UserFromContext(ctx)
	if human == nil {
		return false, sql.ErrNoRows
	}
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	role, err := h.liveContentHumanRole(ctx, k.WorkspaceID, human.ID)
	return canRole(role, "manage"), err
}
