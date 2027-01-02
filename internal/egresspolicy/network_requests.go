package egresspolicy

import (
	"context"
	"database/sql"

	"github.com/crewship-ai/crewship/internal/egressallow"
)

// UpdateRequestAvailability uses the same host matching as the proxy. The caller
// owns the transaction confirming a live policy or persisting a revocation.
func UpdateRequestAvailability(ctx context.Context, tx *sql.Tx, crew, mode string, domains []string, active bool) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,host,state FROM crew_network_requests WHERE crew_id=? AND state IN ('pending_idle','active')`, crew)
	if err != nil {
		return err
	}
	allow := egressallow.NewDomainAllowlist(domains)
	type change struct{ id, state string }
	var changes []change
	for rows.Next() {
		var id, host, prior string
		if err := rows.Scan(&id, &host, &prior); err != nil {
			rows.Close()
			return err
		}
		state := prior
		if mode != "free" && !allow.IsAllowed(host) {
			state = "revoked"
		} else if active {
			state = "active"
		}
		if state != prior {
			changes = append(changes, change{id, state})
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, c := range changes {
		if c.state == "revoked" {
			// A continuation may depend on several requests. Retire the entire
			// wait and its pending message in this policy transaction. A claim
			// cannot reach the transcript without consuming this same row.
			if _, err := tx.ExecContext(ctx, `DELETE FROM chat_queued_messages WHERE id IN (
				SELECT queued_message_id FROM crew_network_request_runs WHERE request_id=?)`, c.id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE crew_network_request_runs SET wait_authority=NULL,wait_closed_reason='revoked'
				WHERE wait_authority IS NOT NULL AND run_id IN (SELECT run_id FROM crew_network_request_runs WHERE request_id=? AND wait_authority IS NOT NULL)`, c.id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE crew_network_requests SET state=? WHERE id=?`, c.state, c.id); err != nil {
			return err
		}
	}
	return nil
}
