package api

// Agent-scoped credential readiness (#2183): does a credential the runtime
// will actually deliver authenticate this agent's model?
//
// The second member of the readiness family. The crew one
// (crew_credential_readiness.go) answers "which credentials need a CLI the
// container lacks"; this one answers the question #2169 was filed about and
// #2177's overview guard could not: an agent whose only reachable credential
// is a crew's GH_TOKEN binding has a non-empty credential list and no way to
// call its model.
//
// The classification is NOT done here. It is the orchestrator's
// (orchestrator.ModelCredentialReadiness), built from the same selectors the
// run uses — credTypeToProvider, credentialOAuthKind, the adapter's
// AuthDelivery — over the same delivery set (loadDeliveredCredentials, the
// chokepoint every boot path reads). This handler loads the agent, loads the
// set, opens Bedrock policy only in-process, asks, and renders. Putting the provider
// tables in a second place — this file, or TypeScript — is how the two guards
// before it went wrong.
//
// Same posture as the crew report: strictly read-only and advisory, and
// "unknown" wherever the runtime has no opinion, because a false "missing"
// on a healthy agent is the inverse of the bug and teaches the operator to
// ignore the report.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/bedrock"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// agentModelCredential is the verdict for the model slot.
type agentModelCredential struct {
	// State is ready, missing or unknown (orchestrator.ModelCredentialState).
	State string `json:"state"`
	// CredentialName, Source and Delivery describe the match when ready.
	// Source uses the vocabulary of `crewship credential resolve`
	// (agent_grant, agent_binding, crew_binding, workspace_binding,
	// crew_link); Delivery says which channel carries it (sidecar,
	// login_env, login_file, env) — so "ready" beside a dummy
	// ANTHROPIC_API_KEY in the env reads as the design it is.
	CredentialName string `json:"credential_name,omitempty"`
	CredentialID   string `json:"credential_id,omitempty"`
	Source         string `json:"source,omitempty"`
	Delivery       string `json:"delivery,omitempty"`
	// Provider is the LLM provider the adapter pays through, empty when the
	// state is unknown for want of one.
	Provider string `json:"provider,omitempty"`
	// LoginExpired: the ready credential is a provider login whose access
	// token has expired and whose refresh already failed for good, so a run
	// leaves it out until someone logs in again. A login that was never
	// refreshed is not reported: only a refresh can tell.
	LoginExpired bool `json:"login_expired,omitempty"`
	// Rejected is the provider's answer when the last check of this
	// credential's current value failed (credential test, or the check that
	// follows a create whose probe failed), and RejectedAt is when. A
	// rotation clears it. State stays ready: the credential IS delivered,
	// and the run is what fails, so the caller is told why it will.
	Rejected   string `json:"rejected,omitempty"`
	RejectedAt string `json:"rejected_at,omitempty"`
}

type agentCredentialReadinessResponse struct {
	AgentID         string               `json:"agent_id"`
	AgentSlug       string               `json:"agent_slug"`
	Adapter         string               `json:"adapter"`
	ModelCredential agentModelCredential `json:"model_credential"`
	// Notes is operator-facing prose: why an unknown is unknown, what a
	// missing is missing. Never null.
	Notes []string `json:"notes"`
	// HostBoundWithheld lists credentials a human bound to approved hosts that
	// are NOT delivered because the crew's egress allowlist cannot satisfy
	// them. Never null. A delivery precondition only — see
	// credential_allowed_hosts.go for what it does not guarantee.
	HostBoundWithheld []hostBoundWithheldReport `json:"host_bound_withheld"`
	// NotDelivered lists credentials granted to the agent that delivery
	// drops because the variable they ask for is not usable (not a legal
	// variable and not foldable, or taken by another credential). Never null.
	NotDelivered []notDeliveredReport `json:"not_delivered"`
	// SharedEnvVars lists variables more than one delivered credential asks
	// for. The run uses the first in delivery order (priority, then source,
	// then id); the others are delivered but never read. Never null.
	SharedEnvVars []sharedEnvVarReport `json:"shared_env_vars"`
}

type notDeliveredReport struct {
	CredentialID   string `json:"credential_id"`
	CredentialName string `json:"credential_name,omitempty"`
	// Requested is the variable asked for. Omitted whenever the credential's
	// name is withheld from the caller: an auto-assigned grant stored the
	// display name here.
	Requested string `json:"requested_env_var_name,omitempty"`
	// Source is where the credential reaches the agent from, in the
	// vocabulary of `crewship credential resolve` (agent_grant, crew_link…).
	Source   string `json:"source"`
	Provider string `json:"provider,omitempty"`
	Reason   string `json:"reason"`
}

type sharedEnvVarReport struct {
	EnvVar string `json:"env_var_name"`
	// Used is the credential the run reads; Unused are the others.
	Used   sharedEnvVarCredential   `json:"used"`
	Unused []sharedEnvVarCredential `json:"unused"`
}

type sharedEnvVarCredential struct {
	CredentialID   string `json:"credential_id"`
	CredentialName string `json:"credential_name,omitempty"`
	Source         string `json:"source"`
}

type hostBoundWithheldReport struct {
	CredentialID   string   `json:"credential_id"`
	CredentialName string   `json:"credential_name,omitempty"`
	AllowedHosts   []string `json:"allowed_hosts"`
	Reason         string   `json:"reason"`
}

// resolveAgentCredentialReadiness computes the report for one agent. The
// agent is assumed to exist in workspaceID (the handler checks); the row's
// adapter, provider and model are read here because they are the inputs.
func resolveAgentCredentialReadiness(r *http.Request, db *sql.DB, workspaceID, agentID string) (*agentCredentialReadinessResponse, error) {
	ctx := r.Context()
	var slug, adapter, llmProvider, llmModel string
	if err := db.QueryRowContext(ctx,
		`SELECT slug, COALESCE(cli_adapter, ''), COALESCE(llm_provider, ''), COALESCE(llm_model, '')
		 FROM agents WHERE id = ? AND deleted_at IS NULL`, agentID).
		Scan(&slug, &adapter, &llmProvider, &llmModel); err != nil {
		return nil, err
	}

	// The delivery set. Readiness must see each value exactly as the run's
	// resolve (resolvedDeliveredCredentialEntries) projects it, because the
	// runtime's selectors read the value too: an API_KEY holding a Claude
	// subscription token (sk-ant-oat…) is a login to credentialOAuthKind and
	// never reaches OPENCODE's ANTHROPIC_API_KEY. Judged by type alone this
	// endpoint said "ready" while every chat run was refused. Values are
	// opened in-process only; the response carries the verdict, never a value.
	delivered, slotNotices, err := loadDeliveredCredentials(ctx, db, agentID)
	if err != nil {
		return nil, err
	}
	// #1032: a privileged crew without the workspace opt-in boots with no
	// credentials at all, so nothing here can pay for its model either.
	if data, derr := (&InternalHandler{db: db}).loadAgentData(r, agentID); derr == nil && data.crewIsPrivileged() && data.wsAllowPrivilegedCredentials == 0 {
		delivered = nil
	}
	creds := make([]orchestrator.Credential, 0, len(delivered))
	byID := make(map[string]deliveredCredential, len(delivered))
	subscriptionAsKey := false
	for _, d := range delivered {
		byID[d.ID] = d
		plain := ""
		if !d.HandleOnly {
			// The value refines the verdict only where the runtime's
			// selectors read it (Bedrock policy, a subscription token stored
			// as a key). A value that does not open is judged by its type,
			// as before: this report is advisory and the run's own resolve
			// logs a value it cannot decrypt.
			if dec, derr := decryptCredential(d.EncryptedValue); derr == nil {
				if isPendingSentinel(dec) {
					continue
				}
				plain = dec
				if providerNeedsEndpointValue(d.Provider) {
					if token, _, _, perr := providerEndpointFromValue(d.Provider, dec); perr == nil {
						plain = token
					}
				}
			}
			if d.Type == "API_KEY" && strings.HasPrefix(plain, "sk-ant-oat") {
				subscriptionAsKey = true
			}
		}
		c := orchestrator.Credential{
			ID: d.ID, EnvVarName: d.EnvVar, Priority: d.Priority, Type: d.Type,
			OAuthPrimary: d.Type == CredTypeOAuth2,
			Provider:     d.Provider, LeaseExpiresAt: d.LeaseExpiresAt, HandleOnly: d.HandleOnly,
		}
		// A provider login's mode part decides whether it is a seat or a
		// metered key (credentialOAuthKind); the part is cleartext, so it
		// travels. Secret parts are left sealed.
		for _, f := range d.Fields {
			if f.IsSecret {
				continue
			}
			c.Fields = append(c.Fields, orchestrator.CredentialField{Key: f.Key, EnvVar: f.EnvVar, Value: f.Value})
		}
		// Bedrock validity (expiry, model allowlist) and the login/key split
		// both read the value, opened only in-process above.
		c.PlainValue = plain
		creds = append(creds, c)
	}

	rep := orchestrator.ModelCredentialReadiness(adapter, llmProvider, llmModel, creds)
	if rep.State == orchestrator.ModelCredentialMissing && subscriptionAsKey {
		rep.Notes = append(rep.Notes, "an API key credential delivered to this agent holds a Claude subscription token (sk-ant-oat…); "+adapter+" cannot use it as an API key")
	}
	out := &agentCredentialReadinessResponse{
		AgentID:   agentID,
		AgentSlug: slug,
		Adapter:   adapter,
		ModelCredential: agentModelCredential{
			State:    string(rep.State),
			Provider: rep.Provider,
		},
		Notes: rep.Notes,
	}
	if llmProvider == bedrock.Provider {
		out.Notes = append(out.Notes, "This verdict validates local credentials and model policy; it does not verify live AWS model access.")
	}
	if out.Notes == nil {
		out.Notes = []string{}
	}
	out.HostBoundWithheld = []hostBoundWithheldReport{}
	out.NotDelivered = []notDeliveredReport{}
	out.SharedEnvVars = []sharedEnvVarReport{}
	var names map[string]string
	loadNames := func() error {
		if names != nil {
			return nil
		}
		names, err = visibleCredentialNames(r, db, workspaceID)
		return err
	}
	for _, n := range slotNotices {
		if err := loadNames(); err != nil {
			return nil, err
		}
		if !n.HostBound {
			if n.Delivered == "" {
				nd := notDeliveredReport{
					CredentialID: n.CredentialID, CredentialName: names[n.CredentialID],
					Source: bindingSourceLabel(n.Source), Provider: n.Provider, Reason: n.Reason,
				}
				if nd.CredentialName != "" {
					nd.Requested = n.Requested
				}
				out.NotDelivered = append(out.NotDelivered, nd)
			}
			continue
		}
		out.HostBoundWithheld = append(out.HostBoundWithheld, hostBoundWithheldReport{
			CredentialID: n.CredentialID, CredentialName: names[n.CredentialID],
			AllowedHosts: n.Hosts, Reason: n.Reason,
		})
	}
	// A credential delivered more than once (one per slot) is not a clash;
	// two credentials asking for the same variable are.
	firstFor := map[string]int{}
	for _, d := range delivered {
		i, seen := firstFor[d.EnvVar]
		if !seen {
			firstFor[d.EnvVar] = -1
			continue
		}
		if err := loadNames(); err != nil {
			return nil, err
		}
		if i == -1 {
			for _, u := range delivered {
				if u.EnvVar == d.EnvVar {
					out.SharedEnvVars = append(out.SharedEnvVars, sharedEnvVarReport{EnvVar: d.EnvVar,
						Used:   sharedEnvVarCredential{CredentialID: u.ID, CredentialName: names[u.ID], Source: bindingSourceLabel(u.Source)},
						Unused: []sharedEnvVarCredential{}})
					break
				}
			}
			i = len(out.SharedEnvVars) - 1
			firstFor[d.EnvVar] = i
		}
		if out.SharedEnvVars[i].Used.CredentialID == d.ID {
			continue
		}
		out.SharedEnvVars[i].Unused = append(out.SharedEnvVars[i].Unused,
			sharedEnvVarCredential{CredentialID: d.ID, CredentialName: names[d.ID], Source: bindingSourceLabel(d.Source)})
	}
	for i := len(out.SharedEnvVars) - 1; i >= 0; i-- {
		if len(out.SharedEnvVars[i].Unused) == 0 {
			out.SharedEnvVars = append(out.SharedEnvVars[:i], out.SharedEnvVars[i+1:]...)
		}
	}
	if rep.State == orchestrator.ModelCredentialReady {
		d := byID[rep.CredentialID]
		out.ModelCredential.CredentialID = d.ID
		out.ModelCredential.Source = bindingSourceLabel(d.Source)
		out.ModelCredential.Delivery = string(rep.Delivery)
		// The name is display metadata the management surface redacts per
		// caller (visibleCredentialNames); the verdict itself is not
		// redacted, because the run outcome it predicts is not either.
		visible, err := visibleCredentialNames(r, db, workspaceID)
		if err != nil {
			return nil, err
		}
		out.ModelCredential.CredentialName = visible[d.ID]
		rejected, at, err := credentialLastCheckRejected(r.Context(), db, d.ID)
		if err != nil {
			return nil, err
		}
		out.ModelCredential.Rejected, out.ModelCredential.RejectedAt = rejected, at
		if d.Type == CredTypeProviderLogin {
			expired, err := providerLoginBlocksRun(r.Context(), db, d.ID, time.Now())
			if err != nil {
				return nil, err
			}
			out.ModelCredential.LoginExpired = expired
		}
	}
	return out, nil
}

// providerLoginBlocksRun reports whether a run start would leave this
// login out as expired without being able to renew it first, using only the
// stored state (no token endpoint call), so the chat preflight says what the
// run will do: the access token has expired and either the login is marked
// needs_relogin, has nothing to renew it with, or is backing off after a
// failed refresh. An expired login whose refresh may still succeed is not
// reported; the run tries it.
func providerLoginBlocksRun(ctx context.Context, db *sql.DB, credID string, now time.Time) (bool, error) {
	var expiresAt, status, nextAt string
	var hasRefresh bool
	err := db.QueryRowContext(ctx, `
		SELECT COALESCE((SELECT value FROM credential_fields WHERE credential_id = ? AND key = ?), ''),
		       EXISTS (SELECT 1 FROM credential_fields WHERE credential_id = ? AND key = ? AND COALESCE(encrypted_value, '') <> ''),
		       COALESCE((SELECT status FROM provider_login_refresh WHERE credential_id = ?), ''),
		       COALESCE((SELECT next_at FROM provider_login_refresh WHERE credential_id = ?), '')`,
		credID, providerlogin.PartExpiresAt, credID, providerlogin.PartRefreshToken, credID, credID).Scan(&expiresAt, &hasRefresh, &status, &nextAt)
	if err != nil {
		return false, fmt.Errorf("provider login state: %w", err)
	}
	exp, perr := time.Parse(time.RFC3339, expiresAt)
	if expiresAt == "" || perr != nil {
		// Unknown expiry: a login with a refresh flow is refreshed at run
		// start; one without is delivered as it is.
		return false, nil
	}
	if exp.After(now) {
		return false, nil
	}
	switch {
	case status == providerlogin.StatusNeedsRelogin, !hasRefresh:
		return true, nil
	case status == providerlogin.StatusFailed:
		next, nerr := time.Parse(time.RFC3339, nextAt)
		return nerr == nil && next.After(now), nil
	}
	return false, nil
}

// CredentialReadiness GET /api/v1/agents/{agentId}/credential-readiness
//
// Read-only: reports whether a credential the runtime delivers to this
// agent authenticates its adapter's model provider. Never mutates.
func (h *AgentHandler) CredentialReadiness(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	if agentID == "" {
		replyError(w, http.StatusBadRequest, "agentId is required")
		return
	}

	// Existence + isolation in one query: an agent outside the caller's
	// workspace must 404 rather than have its credential posture described.
	found, err := agentExists(r.Context(), h.db, agentID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "credential readiness: check agent exists", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}

	res, err := resolveAgentCredentialReadiness(r, h.db, workspaceID, agentID)
	if err != nil {
		replyInternalError(w, h.logger, "credential readiness: resolve", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// credentialLastCheckRejected reports the provider's refusal when the latest
// verdict on the credential's CURRENT value is a 401/403. A verdict is either
// a check (credential test, or the check after a create) or a run the
// provider answered with 401 while this was the agent's model credential
// (RUN_REJECTED, run_credential_rejected.go). Each records a fingerprint of
// the ciphertext it concerns (credentialValueVersion); every write of a new
// value (rotation, refresh, OAuth renewal, sidecar write-back, escalation
// supply) stores new ciphertext, so a verdict about an older value no longer
// matches and is dropped. A later passing check clears it; a later
// successful run does not, as runs record no verdict when they succeed.
// Returns "" when the value was never checked, passed, could not be checked
// (no probe, or a failure other than 401/403, which says nothing about the
// key), or was checked before checks recorded the fingerprint.
func credentialLastCheckRejected(ctx context.Context, db *sql.DB, credID string) (string, string, error) {
	var event, meta, at, enc string
	err := db.QueryRowContext(ctx, `SELECT a.event_type, COALESCE(a.metadata_json,''), a.occurred_at, COALESCE(c.encrypted_value,'')
		FROM credential_audit a
		JOIN credentials c ON c.id = a.credential_id
		WHERE a.credential_id = ? AND a.event_type IN (?, ?)
		ORDER BY a.occurred_at DESC, a.rowid DESC LIMIT 1`,
		credID, string(AuditEventTest), string(AuditEventRunRejected)).Scan(&event, &meta, &at, &enc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	var m struct {
		Supported    bool   `json:"supported"`
		Valid        *bool  `json:"valid"`
		Status       int    `json:"status"`
		Error        string `json:"error"`
		ValueVersion string `json:"value_version"`
		RunID        string `json:"run_id"`
	}
	if meta == "" || json.Unmarshal([]byte(meta), &m) != nil {
		return "", "", nil
	}
	if event == string(AuditEventTest) && (!m.Supported || m.Valid == nil || *m.Valid) {
		return "", "", nil
	}
	if m.Status != http.StatusUnauthorized && m.Status != http.StatusForbidden {
		return "", "", nil
	}
	if m.ValueVersion == "" || m.ValueVersion != credentialValueVersion(enc) {
		return "", "", nil
	}
	if event == string(AuditEventRunRejected) {
		reason := "401 during a run"
		if m.RunID != "" {
			reason = "401 during run " + m.RunID
		}
		return reason, at, nil
	}
	reason := strings.TrimSpace(m.Error)
	if reason == "" {
		reason = "the provider did not accept it"
	}
	return reason, at, nil
}

// credentialValueVersion fingerprints a stored ciphertext. Encryption uses a
// fresh nonce per write, so two writes of the same plaintext differ too: the
// fingerprint names one stored value, not a secret, and reveals nothing of it.
func credentialValueVersion(encrypted string) string {
	sum := sha256.Sum256([]byte(encrypted))
	return hex.EncodeToString(sum[:8])
}
