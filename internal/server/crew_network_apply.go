package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/egresspolicy"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

func (s *Server) loadCrewRuntimeNetwork(ctx context.Context, crewID string) (provider.CrewRuntimeNetwork, error) {
	var network provider.CrewRuntimeNetwork
	var domains sql.NullString
	var recycle bool
	if err := s.db.QueryRowContext(ctx, `SELECT network_mode,COALESCE(network_runtime_domains,allowed_domains),
		COALESCE(allow_private_endpoints,0),network_recycle_required FROM crews
		WHERE id=? AND deleted_at IS NULL`, crewID).Scan(&network.Mode, &domains, &network.AllowPrivateEndpoints, &recycle); err != nil {
		return provider.CrewRuntimeNetwork{}, err
	}
	if recycle {
		return provider.CrewRuntimeNetwork{}, errors.New("crew network revocation is waiting for a confirmed runtime stop")
	}
	if domains.Valid {
		if err := json.Unmarshal([]byte(domains.String), &network.AllowedDomains); err != nil {
			return provider.CrewRuntimeNetwork{}, err
		}
	}
	return network, nil
}

type networkApplyJob struct {
	crew, workspace, slug string
	revision              int64
	recycle               bool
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
	rows, err := s.db.QueryContext(ctx, `SELECT id,workspace_id,slug,network_policy_revision,network_recycle_required FROM crews WHERE deleted_at IS NULL AND network_apply_state IS NOT NULL AND network_apply_state NOT IN ('active','applied_on_next_start')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var jobs []networkApplyJob
	for rows.Next() {
		var j networkApplyJob
		if err := rows.Scan(&j.crew, &j.workspace, &j.slug, &j.revision, &j.recycle); err != nil {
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
		if job.recycle {
			if err := s.revokeCrewNetwork(ctx, job.crew); err != nil {
				s.logger.Warn("retry crew network revocation", "crew_id", job.crew, "error", err)
			}
		} else {
			s.applyCrewNetworkPolicy(ctx, job)
		}
	}
	return nil
}

func (s *Server) applyCrewNetworkPolicy(parent context.Context, j networkApplyJob) {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	runtime, ok := s.container.(interface {
		WithIdleNetworkRuntime(context.Context, string, string, func() (provider.CrewConfig, error), func(string) error) error
	})
	var err error
	if !ok {
		err = errors.New("container provider cannot verify idle network changes")
	} else {
		err = runtime.WithIdleNetworkRuntime(ctx, j.crew, j.slug, func() (provider.CrewConfig, error) {
			return goapi.BuildCrewRuntimeConfig(ctx, s.db, j.crew, j.workspace)
		}, func(id string) error {
			// Read the policy and apply it to the sidecar before taking the
			// writer: a sidecar restart can take seconds and SQLite runs with
			// _txlock=immediate, so doing it inside the transaction stalled
			// every write in the server. The idle gate is held throughout, and
			// a revocation always stops the runtime, so an older policy applied
			// here cannot outlive a newer narrowing; the revision check below
			// only records the result when nothing changed in between.
			spec := orchestrator.CrewSidecarSpec{CrewID: j.crew, WorkspaceID: j.workspace, ContainerID: id}
			var raw sql.NullString
			if err := s.db.QueryRowContext(ctx, `SELECT network_mode,allowed_domains,allow_private_endpoints FROM crews WHERE id=? AND network_policy_revision=? AND deleted_at IS NULL`, j.crew, j.revision).Scan(&spec.NetworkMode, &raw, &spec.AllowPrivateEndpoints); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil // superseded; the next pass picks up the newer revision
				}
				return err
			}
			if raw.Valid {
				if err := json.Unmarshal([]byte(raw.String), &spec.AllowedDomains); err != nil {
					return err
				}
			}
			// A stopped crew starts with allowed_domains (network_runtime_domains
			// is cleared below), so its requests are as available as a live one's.
			state := "applied_on_next_start"
			if id != "" {
				if err := s.orchestrator.ApplyCrewNetworkPolicy(ctx, spec); err != nil {
					return err
				}
				state = "active"
			}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			result, err := tx.ExecContext(ctx, `UPDATE crews SET network_runtime_domains=NULL,network_apply_state=?,network_apply_error=NULL WHERE id=? AND network_policy_revision=? AND deleted_at IS NULL AND network_recycle_required=0 AND network_apply_state<>'active'`, state, j.crew, j.revision)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil || n == 0 {
				return err
			}
			if err := egresspolicy.UpdateRequestAvailability(ctx, tx, j.crew, spec.NetworkMode, spec.AllowedDomains, true); err != nil {
				return err
			}
			return tx.Commit()
		})
	}
	if err == nil {
		s.pokeNetworkWaits()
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
	_, writeErr := s.db.ExecContext(recordCtx, `UPDATE crews SET network_apply_state=?,network_apply_error=? WHERE id=? AND network_policy_revision=? AND network_recycle_required=0 AND network_apply_state<>'active'`, state, reason, j.crew, j.revision)
	if writeErr != nil {
		s.logger.Warn("record network policy apply result", "crew_id", j.crew, "error", writeErr)
	}
}

func (s *Server) handleNetworkRevocation(w http.ResponseWriter, r *http.Request) {
	if err := s.revokeCrewNetwork(r.Context(), r.PathValue("id")); err != nil {
		s.logger.Warn("stop revoked crew network", "crew_id", r.PathValue("id"), "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime stop unconfirmed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
}

func (s *Server) revokeCrewNetwork(ctx context.Context, crew string) error {
	done := make(chan struct{})
	for {
		existing, busy := s.networkRevocations.LoadOrStore(crew, done)
		if !busy {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-existing.(chan struct{}):
		}
	}
	defer func() { s.networkRevocations.Delete(crew); close(done) }()
	var slug string
	var revision int64
	err := s.db.QueryRowContext(ctx, `SELECT slug,network_policy_revision FROM crews WHERE id=? AND network_recycle_required=1 AND deleted_at IS NULL`, crew).Scan(&slug, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if s.container == nil {
		return errors.New("container provider unavailable")
	}
	stopCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	provider.NoteCrewStop(crew, provider.StopReasonNetworkRevoked)
	if runtime, ok := s.container.(interface {
		StopRevokedNetworkRuntime(context.Context, string, string) error
	}); ok {
		err = runtime.StopRevokedNetworkRuntime(stopCtx, crew, slug)
	} else {
		name := s.container.CrewContainerName(crew, slug)
		err = s.container.StopCrewRuntime(stopCtx, name)
		if containerGone(err) {
			err = nil
		}
	}
	if err != nil {
		provider.ForgetCrewStop(crew)
		_, recordErr := s.db.ExecContext(ctx, `UPDATE crews SET network_apply_state='apply_failed',network_apply_error='Could not confirm runtime stop' WHERE id=? AND network_policy_revision=?`, crew, revision)
		return errors.Join(err, recordErr)
	}
	// The runtime is gone; the next start reads allowed_domains. Requests for
	// hosts that policy still allows (a PATCH can remove one host and add
	// another) are available from that start on, so their waits can resume.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var mode string
	var raw sql.NullString
	err = tx.QueryRowContext(ctx, `UPDATE crews SET network_recycle_required=0,network_runtime_domains=NULL,network_apply_state='applied_on_next_start',network_apply_error=NULL
        WHERE id=? AND network_policy_revision=? RETURNING network_mode,allowed_domains`, crew, revision).Scan(&mode, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var domains []string
	if raw.Valid {
		if err := json.Unmarshal([]byte(raw.String), &domains); err != nil {
			return err
		}
	}
	if err := egresspolicy.UpdateRequestAvailability(ctx, tx, crew, mode, domains, true); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.pokeNetworkWaits()
	return nil
}
