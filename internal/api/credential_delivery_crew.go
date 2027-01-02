package api

// The CREW-scoped delivery set — what a crew's own infrastructure gets, as
// opposed to what one of its agents gets.
//
// credential_delivery.go says, with feeling, "Three arrivals, three near-misses,
// one shared definition now. Do not spell the query out here again." This is not
// a fourth copy of that query: it is a different SET, and the difference is the
// point.
//
// A sidecar belongs to the CREW, not to whichever agent happened to trigger the
// start. Its environment feeds the docker provider's spec hash, so resolving
// `env_refs` against an agent's delivered set gives the same crew a different
// Postgres per agent and recreates it — dropping every connection — whenever the
// trigger changes. So the agent-specific arms are deliberately absent:
//
//   - agent_credentials (explicit per-agent grants) — excluded.
//   - credential_bindings scope=AGENT — excluded.
//   - credential_bindings scope=CREW / WORKSPACE — included, resolved per slot
//     with CREW winning over WORKSPACE, exactly as the agent query resolves its
//     three scopes.
//   - credential_crews — included, delivered under credentials.name, and
//     suppressed when a binding already delivers that credential. Same rule and
//     same reason as the agent query: a bound-and-linked credential must not
//     arrive twice under two names.
//
// A handle-only or SEALED credential is never part of this set. The value of
// either is not revealable to the people who configure a crew, and a service's
// image and command are theirs to choose, so putting the value in its
// environment would be a reveal without the reveal ceremony (policy, reason,
// audit). Such a credential stays usable through the keeper and the proxy.
// It is withheld in loadCrewDeliveredEnv rather than filtered out of the
// query, so that, like a host-bound credential, it keeps its env-var name: a
// lower-ranked credential must not fill the slot with a different secret.
//
// The filters that arrived late to every OTHER loader (status = 'ACTIVE', the
// soft-delete check, the workspace match on both derived arms) are here from the
// start. The #1373 lease gate is not: it applies to the explicit agent arm only,
// because neither credential_bindings nor credential_crews has an expires_at
// column — the same note credential_delivery.go and internal_credentials.go
// already carry.

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/credhostgate"
	"github.com/crewship-ai/crewship/internal/encryption"
)

// crewDeliveredCredentialsSQL is the crew-scoped twin of
// agentDeliveredCredentialsSQL. Built with Sprintf for the same reason: the rank
// literals cannot be allowed to drift from the credSource* constants.
//
// Bind order is (crewID /* CTE */) — the WITH clause is first in the text, and
// every arm reads the crew from it.
var crewDeliveredCredentialsSQL = fmt.Sprintf(`
	WITH crew_scope AS (
		SELECT c.id AS crew_id, c.workspace_id AS workspace_id
		FROM crews c
		WHERE c.id = ? AND c.deleted_at IS NULL
	),
	applicable_bindings AS (
		SELECT s.workspace_id  AS workspace_id,
		       b.credential_id AS credential_id,
		       b.slot          AS slot,
		       CASE b.scope WHEN 'CREW' THEN %d ELSE %d END AS spec
		FROM crew_scope s
		JOIN credential_bindings b
		  ON b.workspace_id = s.workspace_id
		 AND (   (b.scope = 'CREW' AND b.crew_id = s.crew_id)
		      OR  b.scope = 'WORKSPACE')
	),
	resolved_bindings AS (
		SELECT ab.workspace_id, ab.credential_id, ab.slot, ab.spec
		FROM applicable_bindings ab
		WHERE ab.spec = (SELECT MIN(x.spec) FROM applicable_bindings x WHERE x.slot = ab.slot)
	)

	SELECT rb.slot          AS env_var_name,
	       c.encrypted_value AS encrypted_value,
	       rb.spec           AS source_rank,
	       c.id              AS credential_id,
	       c.handle_only     AS handle_only,
	       c.sensitivity     AS sensitivity,
	       COALESCE(c.name,'')           AS cred_name,
	       COALESCE(c.type,'')           AS cred_type,
	       COALESCE(c.provider,'')       AS cred_provider,
	       COALESCE(c.agent_delivery,'') AS agent_delivery
	FROM resolved_bindings rb
	JOIN credentials c ON c.id = rb.credential_id
	WHERE c.deleted_at IS NULL AND c.status = 'ACTIVE'
	  AND c.workspace_id = rb.workspace_id

	UNION ALL

	SELECT c.name           AS env_var_name,
	       c.encrypted_value AS encrypted_value,
	       %d                AS source_rank,
	       c.id              AS credential_id,
	       c.handle_only     AS handle_only,
	       c.sensitivity     AS sensitivity,
	       COALESCE(c.name,'')           AS cred_name,
	       COALESCE(c.type,'')           AS cred_type,
	       COALESCE(c.provider,'')       AS cred_provider,
	       COALESCE(c.agent_delivery,'') AS agent_delivery
	FROM crew_scope s
	JOIN credential_crews cc ON cc.crew_id = s.crew_id
	JOIN credentials c ON c.id = cc.credential_id
	WHERE c.deleted_at IS NULL AND c.status = 'ACTIVE'
	  AND c.workspace_id = s.workspace_id
	  AND NOT EXISTS (
	      SELECT 1 FROM resolved_bindings rb WHERE rb.credential_id = c.id
	  )

	ORDER BY source_rank ASC
`, credSourceBindingCrew, credSourceBindingWorkspace, credSourceCrewLink)

// loadCrewDeliveredEnv returns env-var name → plaintext value for one crew,
// for the env-var names in refs (the env_refs its services name) and nothing
// else. A slot no service references is not decided, decrypted or audited
// (security review 5, finding 3).
//
// First writer wins, and the ORDER BY is what makes that meaningful: a binding
// (the deliberate statement about an env var) outranks a crew link (a name that
// happens to look like one), exactly as it does for an agent.
//
// A credential that will not decrypt, or that carries a PENDING sentinel, is
// dropped rather than delivered: half a secret in a sidecar's environment is
// worse than none, because the container starts and then misbehaves.
func loadCrewDeliveredEnv(ctx context.Context, db *sql.DB, crewID string, refs map[string]bool) (map[string]string, error) {
	out := map[string]string{}
	all, err := loadCrewServiceRows(ctx, db, crewID, refs)
	if err != nil || len(all) == 0 {
		return out, err
	}
	// #5045: a host-bound credential reaches a service only when this crew's
	// egress allowlist covers its approved hosts. Unknown policy withholds.
	ids := make([]string, 0, len(all))
	for _, r := range all {
		ids = append(ids, r.meta.ID)
	}
	withheld := map[string]bool{}
	gate := newCredDeliveryGate(db, slog.Default(), processCredentialDeliveryV2.Load(), "", "crew_service")
	gate.withholdOnly = true
	// Every agent resolve and crew start decides the same slots again: one
	// row per crew, credential and outcome an hour, like the run gate
	// (security review 6, finding 5).
	gate.crewID, gate.dedup = crewID, crewServiceAuditDedup
	allowed := credhostgate.DeliverableManyForCrew(ctx, db, crewID, ids)
	for _, r := range all {
		if r.envVar == "" {
			continue
		}
		// A withheld winner still occupies its name: letting a lower-ranked
		// credential fill the slot would substitute a different secret.
		if _, taken := out[r.envVar]; taken || withheld[r.envVar] {
			continue
		}
		if !allowed[r.meta.ID] {
			withheld[r.envVar] = true
			continue
		}
		// Credentials v2: decided before decryption. handle_only and SEALED
		// are always withheld; other refusals only with delivery_v2.
		if !gate.allowDelivery(ctx, r.meta, creddelivery.PartValue, creddelivery.ConsumerCrewService) {
			withheld[r.envVar] = true
			continue
		}
		plain, err := encryption.Decrypt(r.encrypted)
		if err != nil || isPendingSentinel(plain) {
			continue
		}
		out[r.envVar] = plain
	}
	return out, nil
}

// crewServiceAuditDedup deduplicates the crew-service gate's audit rows for
// the process: the agent resolve, the DB start paths and managed-service
// restarts all decide the same crew's slots.
var crewServiceAuditDedup = newCredDeliveryAuditDedup()

// crewServiceRow is one candidate of the crew's delivery set for a service
// env_ref, still encrypted.
type crewServiceRow struct {
	envVar, encrypted string
	meta              credDeliveryMeta
}

// loadCrewServiceRows is the crew's delivery set narrowed to the env-var
// names in refs, in rank order (best first per slot). Nothing is decrypted.
func loadCrewServiceRows(ctx context.Context, db *sql.DB, crewID string, refs map[string]bool) ([]crewServiceRow, error) {
	if db == nil || crewID == "" || len(refs) == 0 {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, crewDeliveredCredentialsSQL, crewID)
	if err != nil {
		return nil, fmt.Errorf("query crew delivered credentials: %w", err)
	}
	defer rows.Close()
	var all []crewServiceRow
	for rows.Next() {
		var r crewServiceRow
		var rank int
		if err := rows.Scan(&r.envVar, &r.encrypted, &rank, &r.meta.ID, &r.meta.HandleOnly, &r.meta.Sensitivity,
			&r.meta.Name, &r.meta.Type, &r.meta.Provider, &r.meta.AgentDelivery); err != nil {
			return nil, fmt.Errorf("scan crew delivered credential: %w", err)
		}
		if r.envVar == "" || !refs[r.envVar] {
			continue
		}
		all = append(all, r)
	}
	return all, rows.Err()
}

// crewServiceSlotHolders is the set of credential ids that hold a slot of
// the crew's services (a referenced env_ref, won by rank, not withheld by the
// host gate): the credentials loadCrewDeliveredEnv decides for crew_service.
// The mode view lists them on their own line.
func crewServiceSlotHolders(ctx context.Context, db *sql.DB, crewID, servicesJSON string) (map[string]bool, error) {
	all, err := loadCrewServiceRows(ctx, db, crewID, serviceEnvRefs(servicesJSON))
	if err != nil || len(all) == 0 {
		return nil, err
	}
	ids := make([]string, 0, len(all))
	for _, r := range all {
		ids = append(ids, r.meta.ID)
	}
	allowed := credhostgate.DeliverableManyForCrew(ctx, db, crewID, ids)
	taken := map[string]bool{}
	out := map[string]bool{}
	for _, r := range all {
		if taken[r.envVar] {
			continue
		}
		taken[r.envVar] = true
		if allowed[r.meta.ID] {
			out[r.meta.ID] = true
		}
	}
	return out, nil
}
