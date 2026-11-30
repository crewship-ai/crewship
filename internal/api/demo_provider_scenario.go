package api

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/providerlogin"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A local expired subscription has no grant to renew. The actual provider
// adapter classifies this before any network request. Persist the same verdict
// as an ordinary refresh, guarded against a simultaneous human re-import.
func (r *Router) demoExpiredLogin(ctx context.Context, owner string) (string, bool, error) {
	ws := r.demoWorkspace
	id := "cred_demo_expired_v1_" + ws
	const name = "Demo expired subscription"
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	recipient, err := demoInstanceRecipient(ctx, tx, ws, owner)
	if err != nil || recipient == "" {
		return "", false, err
	}
	source := "provider-login-relogin:" + id
	var card string
	err = tx.QueryRowContext(ctx, `SELECT i.id FROM inbox_items i JOIN credentials c ON c.workspace_id=i.workspace_id AND c.id=json_extract(i.payload_json,'$.credential_id') AND c.deleted_at IS NULL WHERE i.workspace_id=? AND i.source_id=? AND c.id=? AND i.target_user_id=? AND i.target_role IS NULL`, ws, source, id, recipient).Scan(&card)
	if !errors.Is(err, sql.ErrNoRows) {
		return card, false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO credentials(id,name,workspace_id,created_by,type,provider,scope,status,encrypted_value) VALUES(?,?,?,?,'PROVIDER_LOGIN','OPENAI','WORKSPACE','EXPIRED','') ON CONFLICT(id) DO NOTHING`, id, name, ws, owner)
	if err != nil {
		return "", false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", false, err
	}
	if n == 1 {
		if err := storeProviderLoginParts(ctx, tx, id, providerlogin.Login{Provider: "OPENAI", Mode: providerlogin.ModeSubscription}, tsformat.Format(time.Now())); err != nil {
			return "", false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO provider_login_refresh(credential_id,status) VALUES(?,'ok')`, id); err != nil {
			return "", false, err
		}
	}
	var eligible bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credentials c JOIN credential_fields m ON m.credential_id=c.id AND m.key='mode' AND m.value=? WHERE c.id=? AND c.workspace_id=? AND c.name=? AND c.created_by=? AND c.status='EXPIRED' AND c.deleted_at IS NULL AND c.encrypted_value='' AND c.type='PROVIDER_LOGIN' AND c.provider='OPENAI' AND NOT EXISTS(SELECT 1 FROM credential_fields f WHERE f.credential_id=c.id AND f.key='refresh_token'))`, providerlogin.ModeSubscription, id, ws, name, owner).Scan(&eligible); err != nil || !eligible {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	_, denial := providerlogin.NewOpenAIRefresher(nil).Refresh(ctx, "")
	if !providerlogin.IsPermanent(denial) {
		return "", false, errors.New("empty grant was not rejected locally")
	}
	refresher := ProviderLoginRefresher{db: r.db, logger: r.logger}
	refresher.recordFailureForRecipient(inbox.WithInternalDelivery(ctx), id, ws, name, "", denial, time.Now().UTC(), recipient)
	err = r.db.QueryRowContext(ctx, `SELECT i.id FROM inbox_items i JOIN provider_login_refresh p ON p.credential_id=json_extract(i.payload_json,'$.credential_id') WHERE i.workspace_id=? AND i.source_id=? AND p.credential_id=? AND p.status='needs_relogin'`, ws, source, id).Scan(&card)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return card, err == nil, err
}
