package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

type networkApplyJob struct {
	crew, workspace, slug string
	revision              int64
}

func (s *Server) reconcileNetworkPolicies(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.reconcilePendingNetworkPolicies(ctx); err != nil && ctx.Err() == nil {
			s.logger.Warn("read pending crew network policies", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) reconcilePendingNetworkPolicies(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id,workspace_id,slug,network_policy_revision FROM crews WHERE deleted_at IS NULL AND network_apply_state IS NOT NULL AND network_apply_state <> 'active'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var jobs []networkApplyJob
	for rows.Next() {
		var j networkApplyJob
		if err := rows.Scan(&j.crew, &j.workspace, &j.slug, &j.revision); err != nil {
			return err
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.applyCrewNetworkPolicy(ctx, job)
	}
	return nil
}

func (s *Server) applyCrewNetworkPolicy(parent context.Context, j networkApplyJob) {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	runtime, ok := s.container.(interface {
		WithIdleNetworkRuntime(context.Context, string, string, func(string) error) error
	})
	var err error
	if !ok {
		err = errors.New("container provider cannot verify idle network changes")
	} else {
		err = runtime.WithIdleNetworkRuntime(ctx, j.crew, j.slug, func(id string) error {
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			// Reserve the writer before changing the sidecar. A revocation must
			// not commit and then be overwritten by this older runtime change.
			result, err := tx.ExecContext(ctx, `UPDATE crews SET network_policy_revision=network_policy_revision WHERE id=? AND network_policy_revision=? AND deleted_at IS NULL AND network_apply_state<>'active'`, j.crew, j.revision)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil || n == 0 {
				return err
			}
			state := "applied_on_next_start"
			if id != "" {
				spec := orchestrator.CrewSidecarSpec{CrewID: j.crew, WorkspaceID: j.workspace, ContainerID: id}
				var raw sql.NullString
				if err := tx.QueryRowContext(ctx, `SELECT network_mode,allowed_domains,allow_private_endpoints FROM crews WHERE id=?`, j.crew).Scan(&spec.NetworkMode, &raw, &spec.AllowPrivateEndpoints); err != nil {
					return err
				}
				if raw.Valid {
					if err := json.Unmarshal([]byte(raw.String), &spec.AllowedDomains); err != nil {
						return err
					}
				}
				if err := s.orchestrator.ApplyCrewNetworkPolicy(ctx, spec); err != nil {
					return err
				}
				state = "active"
			}
			if _, err := tx.ExecContext(ctx, `UPDATE crews SET network_runtime_domains=NULL,network_apply_state=?,network_apply_error=NULL WHERE id=?`, state, j.crew); err != nil {
				return err
			}
			return tx.Commit()
		})
	}
	if err == nil {
		return
	}
	state := "apply_failed"
	var reason any = "Runtime could not confirm the network policy"
	if errors.Is(err, provider.ErrRuntimeOccupied) {
		state, reason = "pending_idle", nil
	} else {
		s.logger.Warn("apply crew network policy", "crew_id", j.crew, "error", err)
	}
	recordCtx, cancelRecord := context.WithTimeout(parent, 3*time.Second)
	defer cancelRecord()
	_, writeErr := s.db.ExecContext(recordCtx, `UPDATE crews SET network_apply_state=?,network_apply_error=? WHERE id=? AND network_policy_revision=? AND network_apply_state<>'active'`, state, reason, j.crew, j.revision)
	if writeErr != nil {
		s.logger.Warn("record network policy apply result", "crew_id", j.crew, "error", writeErr)
	}
}
