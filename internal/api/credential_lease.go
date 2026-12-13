package api

// Credential lease ISSUANCE (#1373, second increment).
//
// v149 gave agent_credentials an `expires_at` and every injection path a
// fail-closed gate on it — the grant could CARRY and ENFORCE a lease. Nothing
// ever MINTED one except an operator typing `crewship credential assign --ttl`,
// so in practice every grant stayed standing and the ephemerality guarantee the
// issue asks for ("agents/sidecar hold only a lease, not the durable secret")
// was unmet.
//
// This file is the minting side: on a Keeper ALLOW, and on the approval of an
// agent-proposed CREDENTIAL escalation, the requesting agent's grant is
// re-issued as a short-lived lease whose TTL comes from the per-workspace
// keeper_governance_settings.auto_lease_seconds knob.
//
// Three deliberate constraints, all of which exist so turning this on cannot
// break a working deployment:
//
//   - OPT-IN. auto_lease_seconds defaults to 0 (off) and every pre-migration
//     workspace backfills to 0, so behaviour is unchanged until an OWNER/ADMIN
//     sets it.
//   - L3/L4 ONLY. L1/L2 are the boot-delivered self-service tier whose whole
//     point is that the agent holds the value for the run; expiring those
//     mid-run would break the agent's own LLM calls. Only Keeper-mediated
//     (L3) and human-escalation (L4) credentials are auto-leased. Which tiers
//     those are is not decided here — it is keeper.TierPolicy.SelfServiceDelivery
//     (see autoLeasedTier below).
//   - NEVER SHORTENS AN EXPLICIT LONGER LEASE. A standing grant (NULL) is
//     narrowed to now+TTL — that IS the feature — but a grant an operator
//     already leased for longer wins, so `--ttl 7d` is not silently rewritten
//     to 15 minutes on the next ALLOW.

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/keeper/governance"
)

// Lease provenance values written to agent_credentials.lease_source. They answer
// "why is this grant expiring?" in an incident review, which a bare expires_at
// cannot.
const (
	// leaseSourceManual: an operator set the TTL explicitly
	// (`crewship credential assign --ttl`, POST .../credentials ttl_seconds).
	leaseSourceManual = "manual"
	// leaseSourceKeeperAllow: the Keeper gatekeeper ALLOWed a request/execute
	// for an L3/L4 credential and the workspace has auto-issuance configured.
	leaseSourceKeeperAllow = "keeper_allow"
	// leaseSourceEscalationApprove: a human approved an agent-proposed
	// CREDENTIAL escalation, which grants the proposing agent access.
	leaseSourceEscalationApprove = "escalation_approve"
	// leaseSourceEscalationSupply: a human supplied the value an agent asked
	// for (#2376). The grant is the answer the agent receives, so it is minted
	// in the same transaction as the value; the lease, when the workspace has
	// opted in, is issued on top of it exactly as on approve.
	leaseSourceEscalationSupply = "escalation_supply"
)

// leaseIssueInput identifies the grant to lease and the approval that authorised
// it. Everything here is already resolved by the caller (the Keeper handlers all
// hold the agent/credential names for their audit rows), so issuance costs one
// UPDATE plus the two best-effort audit writes.
type leaseIssueInput struct {
	WorkspaceID    string
	CrewID         string
	AgentID        string
	AgentName      string
	CredentialID   string
	CredentialName string
	// SecurityLevel gates issuance, via autoLeasedTier: on a self-service tier
	// the credential is boot-delivered and must not start expiring underneath a
	// running agent. Which tiers those are is the tier table's answer, not a
	// threshold spelled out here.
	SecurityLevel int
	// Source is one of the leaseSource* constants.
	Source string
	// RequestID is the keeper_requests.id (Keeper ALLOW) or escalations.id
	// (escalation approve) that authorised the lease. Recorded on the grant so
	// the audit trail links the lease back to its decision.
	RequestID string
	// TTLSeconds is the resolved auto-lease TTL. <= 0 means auto-issuance is off
	// for this workspace and the call is a no-op.
	TTLSeconds int
}

// autoLeasedTier reports whether a credential at this security level is subject
// to auto-issuance, by asking the tier table rather than comparing to a literal
// (#1557).
//
// The rule — L1/L2 are the boot-delivered self-service tier, L3/L4 are
// Keeper-mediated and therefore leasable — lives on keeper.TierPolicy alongside
// AutoAllow, HumanApproval and the rest, so this file cannot drift from it. The
// previous `level >= int(keeper.SecurityLevelL3)` spelled the same boundary a
// second time, and a second spelling of an authorization rule is a second thing
// to keep in sync.
//
// Out-of-range levels inherit Tier()'s fail-closed default (unknown resolves to
// L4), so an out-of-range security_level now yields a LEASED grant rather than a
// standing one. That is the safe direction and the same reading every other tier
// control already takes.
//
// Not a hypothetical: credentials.security_level is INTEGER NOT NULL DEFAULT 1
// with NO CHECK constraint, and while the API and CLI write paths all gate on
// SecurityLevel.Valid(), the admin backup restore inserts the bundle's row values
// verbatim (internal/backup/dbdump.go — it whitelists column names, not values).
// A bundle from a foreign or older instance can therefore carry a level outside
// 1..4, and under the old literal that row bought a STANDING grant. Constraining
// the column is a separate change; this gate no longer depends on it.
func autoLeasedTier(level int) bool {
	return !keeper.SecurityLevel(level).Tier().SelfServiceDelivery
}

// leaseEligible reports whether auto-issuance applies at all. Split out so both
// the issuer and its tests can assert the gate without a DB.
func (in leaseIssueInput) leaseEligible() bool {
	return in.TTLSeconds > 0 &&
		in.AgentID != "" && in.CredentialID != "" &&
		autoLeasedTier(in.SecurityLevel)
}

// issueCredentialLease re-issues (agent, credential) as a short-lived lease and
// returns the resulting expiry in RFC3339 UTC. issued is false when auto-lease
// is off, the credential is on a self-service tier (autoLeasedTier), no grant row
// exists, or the grant already carries a lease that outlives the one we would
// mint.
//
// The expires_at written here is the SAME fixed-width RFC3339 UTC form every
// enforcement site compares against (keeper_execute's injection gate, the
// crew-scoped internal listing, the boot credential resolvers), so the TEXT
// comparison those queries do orders correctly.
//
// Best-effort by contract: the approval it accompanies has already been decided
// and recorded, so a failed lease write is logged and reported as not-issued
// rather than failing the caller's request. Failing an ALLOW because the lease
// bookkeeping hiccuped would turn a security nicety into an availability
// incident — and the un-leased outcome is the pre-#1373 status quo, not an
// escalation of privilege.
func issueCredentialLease(
	ctx context.Context,
	db *sql.DB,
	logger *slog.Logger,
	j journal.Emitter,
	in leaseIssueInput,
) (expiresAt string, issued bool) {
	if db == nil || !in.leaseEligible() {
		return "", false
	}

	// One transaction for the UPDATE and its audit row, the same writer the
	// Keeper ALLOW path uses inside its admission transaction.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		if logger != nil {
			logger.Error("credential lease: issue failed",
				"error", err, "agent_id", in.AgentID, "credential_id", in.CredentialID)
		}
		return "", false
	}
	defer func() { _ = tx.Rollback() }()
	effect, err := issueKeeperLeaseTx(ctx, tx, in)
	if err == nil && effect.issued {
		err = tx.Commit()
	}
	if err != nil {
		if logger != nil {
			logger.Error("credential lease: issue failed",
				"error", err, "agent_id", in.AgentID, "credential_id", in.CredentialID)
		}
		return "", false
	}
	if !effect.issued {
		// The normal "operator's longer lease wins" / "grant was concurrently
		// unassigned" outcome, not an error.
		return "", false
	}
	effect.emit(ctx, j, logger)
	if logger != nil {
		logger.Info("credential lease issued",
			"credential", in.CredentialName, "agent", in.AgentName,
			"source", in.Source, "expires_at", effect.expiry)
	}
	return effect.expiry, true
}

// grantLeasedCredentialOnApprove issues the proposing agent a LEASED grant when
// a human approves the agent-proposed CREDENTIAL escalation that carried it
// (#1373: "issue a lease on … escalation approve").
//
// Why this is gated on auto_lease_seconds > 0 rather than always running:
// approving such an escalation currently activates the credential but creates NO
// agent_credentials row, so the proposing agent still cannot reach the value
// through any delivery path. Creating one unconditionally would therefore be a
// silent privilege GRANT layered onto an unrelated security PR — the wrong way
// to change an authorization default. With the workspace opted in, the grant we
// create is time-boxed by construction, which is the behaviour the issue asks
// for; with it off, nothing changes and the pre-existing gap stays as it is
// (tracked separately).
//
// Best-effort: the escalation has already transitioned, so a failure here is
// logged and the caller continues. The agent is then simply un-granted, which is
// exactly the status quo.
func (h *QueryHandler) grantLeasedCredentialOnApprove(
	ctx context.Context,
	workspaceID, crewID, agentID, agentName, credentialID, escalationID string,
) {
	if agentID == "" || credentialID == "" {
		return
	}
	ttl := governance.Resolve(ctx, h.db, h.logger, workspaceID).AutoLeaseSeconds
	if ttl <= 0 {
		return
	}

	var credName string
	var secLevel int
	if err := h.db.QueryRowContext(ctx, `
		SELECT c.name, `+credentialEffectiveLevelSQL("c")+` FROM credentials c
		WHERE c.id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL`,
		credentialID, workspaceID).Scan(&credName, &secLevel); err != nil {
		h.logger.Warn("credential lease on approve: credential lookup failed",
			"error", err, "credential_id", credentialID)
		return
	}
	// L1/L2 are the boot-delivered self-service tier: leasing them would expire
	// a key underneath a running agent. issueCredentialLease enforces the same
	// floor — through the same tier-table lookup — but bail early so we don't
	// create a grant we would not lease.
	if !autoLeasedTier(secLevel) {
		return
	}

	// Derive a safe env var name from the credential name, using the same
	// sanitizer /keeper/execute falls back to, so the two agree on what a
	// credential called "Deploy Key" is called in the environment.
	envVar := envVarSanitizePattern.ReplaceAllString(strings.ToUpper(credName), "_")
	if envVar == "" || !envVarNamePattern.MatchString(envVar) {
		envVar = "KEEPER_SECRET"
	}

	// INSERT the grant as a plain STANDING row, then let issueKeeperLeaseTx be
	// the SOLE place that mints the lease. The UNIQUE constraint on
	// (agent_id, credential_id) makes the INSERT a no-op when the operator had
	// already assigned the credential.
	//
	// The grant deliberately carries NO lease columns here. Setting expires_at in
	// this INSERT looks harmless but silently defeats the audit trail: both
	// timestamps are RFC3339 (second precision) computed microseconds apart, so
	// they land on the same second, and the lease writer's strict
	// `expires_at < newExpiry` gate then matches 0 rows and returns not-issued —
	// skipping the LEASED audit row and the credential.lease_issued journal entry
	// for the common fresh-grant case, which is exactly the case the provenance
	// trail exists to explain. Keeping ONE writer for the lease keeps the
	// semantics (narrow standing, extend shorter, never shorten longer) and the
	// trail in one place, which is what the code below already assumes.
	//
	// The grant and its lease share one transaction. Written separately, a
	// failed or interrupted lease write left the agent a STANDING grant, which
	// is the very thing this opt-in exists to prevent. Everything the
	// transaction needs was resolved above, so it holds the writer lock only
	// for its own statements.
	in := leaseIssueInput{
		WorkspaceID:    workspaceID,
		CrewID:         crewID,
		AgentID:        agentID,
		AgentName:      agentName,
		CredentialID:   credentialID,
		CredentialName: credName,
		SecurityLevel:  secLevel,
		Source:         leaseSourceEscalationApprove,
		RequestID:      escalationID,
		TTLSeconds:     ttl,
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		h.logger.Warn("credential lease on approve: begin tx failed",
			"error", err, "agent_id", agentID, "credential_id", credentialID)
		return
	}
	defer func() { _ = tx.Rollback() }()
	// Re-read the lease rule and the credential's tier under the writer: the
	// reads above only decide whether to try. If either changed, or cannot be
	// read, write nothing rather than a grant without an expiry.
	gov, _, err := governance.Get(ctx, tx, workspaceID)
	if err != nil {
		h.logger.Warn("credential lease on approve: lease rule read failed, grant not written",
			"error", err, "agent_id", agentID, "credential_id", credentialID)
		return
	}
	if gov.AutoLeaseSeconds <= 0 {
		return
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT `+credentialEffectiveLevelSQL("c")+` FROM credentials c
		WHERE c.id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL`,
		credentialID, workspaceID).Scan(&secLevel); err != nil {
		h.logger.Warn("credential lease on approve: credential re-read failed, grant not written",
			"error", err, "credential_id", credentialID)
		return
	}
	if !autoLeasedTier(secLevel) {
		return
	}
	in.TTLSeconds = gov.AutoLeaseSeconds
	in.SecurityLevel = secLevel
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO agent_credentials
			(id, agent_id, credential_id, env_var_name, priority, created_at)
		VALUES (?, ?, ?, ?, 0, ?)`,
		generateCUID(), agentID, credentialID, envVar,
		time.Now().UTC().Format(time.RFC3339),
	); err != nil {
		h.logger.Warn("credential lease on approve: grant insert failed",
			"error", err, "agent_id", agentID, "credential_id", credentialID)
		return
	}
	effect, err := issueKeeperLeaseTx(ctx, tx, in)
	if err != nil {
		h.logger.Warn("credential lease on approve: lease failed, grant not written",
			"error", err, "agent_id", agentID, "credential_id", credentialID)
		return
	}
	if err := tx.Commit(); err != nil {
		h.logger.Warn("credential lease on approve: commit failed",
			"error", err, "agent_id", agentID, "credential_id", credentialID)
		return
	}
	effect.emit(ctx, h.journal, h.logger)
}

// credentialLeaseGateSQL is the single canonical spelling of the lease gate,
// shared by every path that hands a per-agent grant's plaintext to an agent.
// Duplicating this predicate by hand is how #1373's first increment ended up
// enforcing the lease at /keeper/execute but not at boot: three other resolvers
// were reading agent_credentials with no expiry filter at all.
//
// The bound parameter is the caller's `now` in RFC3339 UTC (see
// leaseComparisonNow). NULL expires_at is a standing grant and always passes.
const credentialLeaseGateSQL = `(ac.expires_at IS NULL OR ac.expires_at > ?)`

// leaseComparisonNow returns the value to bind against credentialLeaseGateSQL.
// It exists so every site formats the comparison timestamp identically —
// fixed-width RFC3339 UTC, matching how issueCredentialLease and AddCredential
// WRITE the column, which is what makes the TEXT comparison a valid ordering.
func leaseComparisonNow() string {
	return time.Now().UTC().Format(time.RFC3339)
}
