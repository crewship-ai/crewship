package api

import (
	"context"
	"database/sql"
	"errors"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// The slot's value is an inert sample label. It is sealed locally and cannot
// authenticate to a provider. Never adopt or replace an existing credential.
func createDemoKeeperSlot(ctx context.Context, tx *sql.Tx, ws, owner, agent string) error {
	const slot = "DEMO_DISPATCH_RECEIPT"
	var taken bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_credentials WHERE agent_id=? AND env_var_name=?)`, agent, slot).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return errors.New("dispatch receipt slot already occupied")
	}
	value, err := encryption.Encrypt("Local dispatch receipt sample")
	if err != nil {
		return err
	}
	id := "cred_demo_dispatch_v1_" + ws
	if _, err := tx.ExecContext(ctx, `INSERT INTO credentials(id,workspace_id,name,encrypted_value,scope,type,provider,status,security_level,created_by) VALUES(?,?,'Demo dispatch receipt',?,'WORKSPACE','SECRET','NONE','ACTIVE',4,?)`, id, ws, value, owner); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES(?,?,?,?)`, generateCUID(), agent, id, slot)
	return err
}
