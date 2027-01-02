package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/credhostgate"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// localModelEndpoint is the resolved local-model target: the OpenAI-compatible
// base URL plus optional auth material (#961 Feature A) for an authenticated
// Ollama-behind-proxy / LiteLLM endpoint. A zero BaseURL means "no endpoint
// configured" and the orchestrator falls back to the deprecated server env.
type localModelEndpoint struct {
	SourceRevision string
	CredentialID   string
	LeaseExpiresAt string
	AgentGrants    map[string]string
	BaseURL        string
	APIKey         string
	Headers        map[string]string
	// AgentIDs carries the SOURCE credential's crew grantees (#2052) so the
	// OPENAI_COMPAT entry appendProxiedEndpointCredential derives from it is
	// scoped the same way the ENDPOINT_URL credential was. Nil for the
	// workspace default, which applies to every agent.
	//
	// This is the per-agent endpoint credential in #2052's title: precedence 1
	// below is an override held by ONE member, and the entry it produces lands
	// in a CredStore the whole crew shares under a fixed synthetic id.
	AgentIDs []string
	// Delivery metadata of the source credential (no value), handed to the
	// orchestrator with the key so its write gate decides an inlined key like
	// any other credential (security review 3, finding 6).
	Type                   string
	Provider               string
	Sensitivity            string
	AgentDeliveryException bool
}

// resolveLocalModelEndpoint returns the OpenAI-compatible endpoint a coding
// agent should point a local ("ollama/…") model at, configured the same way
// as an API key (#955): as an ENDPOINT_URL credential in the vault rather than
// a server-global env var. The credential may carry an auth token + headers
// (#961), which travel with the base URL through the run request.
//
// Precedence (first hit wins):
//  1. a per-agent ENDPOINT_URL credential — already present in `assigned`
//     (the agent's resolved credential list) because it was assigned to this
//     agent, giving a per-agent override;
//  2. the workspace's ENDPOINT_URL credential (any ACTIVE ENDPOINT_URL row in
//     the workspace, not bound to a specific agent) — the workspace default.
//
// Returns a zero endpoint when neither exists; the orchestrator then applies
// the deprecated server-env fallback (CREWSHIP_LOCAL_MODEL_BASE_URL). The
// stored value is re-validated through the same gate as create so a value that
// was somehow stored malformed can't reach OpenCode's config.
type endpointQuerier interface {
	sqlQuerier
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// consumer is where the caller hands the key: the sidecar proxy for a run (the
// key is proxied, appendProxiedEndpointCredential; when the orchestrator cannot
// proxy it, its write gate decides the inlined key for the agent env), the
// server for a server-side use. The workspace default is decided with gate
// BEFORE it is decrypted (branch 2); the per-agent credential was decided by
// the run's resolve.
func resolveLocalModelEndpoint(ctx context.Context, db endpointQuerier, logger *slog.Logger, agentID, workspaceID string, assigned []mcpCredEntry, gate *credDeliveryGate, consumer creddelivery.Consumer) localModelEndpoint {
	// 1. Per-agent override: an assigned ENDPOINT_URL credential. `assigned`
	//    is already ACTIVE-filtered and sentinel-filtered by
	//    resolveAgentCredentials, and ordered by priority ASC — take the
	//    first valid one.
	for _, c := range assigned {
		if c.Type != CredTypeEndpointURL {
			continue
		}
		if validateEndpointURL(c.Value) != "" {
			continue
		}
		if ep, ok := endpointFromValue(c.Value); ok {
			// The derived OPENAI_COMPAT entry inherits this credential's crew
			// scope (#2052): an endpoint granted to one member must not answer
			// another member's model call out of the shared CredStore.
			ep.AgentIDs = c.AgentIDs
			ep.CredentialID = c.ID
			ep.LeaseExpiresAt = c.LeaseExpiresAt
			ep.AgentGrants = c.AgentGrants
			ep.SourceRevision = c.SourceRevision
			ep.Type, ep.Provider = c.Type, c.Provider
			ep.Sensitivity, ep.AgentDeliveryException = c.Sensitivity, c.AgentDeliveryException
			return ep
		}
	}

	// 2. Workspace default: the newest ACTIVE ENDPOINT_URL credential in the
	//    workspace that is not claimed by a particular AGENT. Unassigned rows
	//    never appear in `assigned`, so this direct query is what makes a single
	//    workspace-wide endpoint apply to every agent.
	//
	//    The two NOT EXISTS clauses are #2052 arriving through DELIVERY rather
	//    than through Select, and the comment that used to sit here described
	//    them without the query implementing anything: it claimed the row was
	//    one "that isn't scoped to a crew", and the predicate was `workspace_id
	//    = ? AND type = ?`. So an agent with no endpoint credential of its own
	//    picked up the newest ENDPOINT_URL in the WORKSPACE even when that row
	//    was granted to exactly one peer — and appendProxiedEndpointCredential
	//    then delivered it as a synthetic OPENAI_COMPAT credential with NO agent
	//    ids, i.e. crew-wide. Scoping Select is no use against a credential that
	//    arrives labelled as everybody's.
	//
	//    A row claimed by a specific agent is therefore not a workspace default,
	//    and this branch skips it. If it was granted to THIS agent it has
	//    already been returned by branch 1 above, where it keeps its scope.
	//
	//    Crew authority is resolved through the acting agent (#5542): a
	//    CREW-scoped row must be linked to this agent's crew (an orphan CREW
	//    row is not a workspace default), and a row linked or bound to crews
	//    serves only agents of one of those crews. The same query runs inside
	//    proxy admission, so a stale sidecar cannot keep a foreign endpoint.
	var encValue string
	meta, err := scanCredDeliveryMeta(db.QueryRowContext(ctx, `
		SELECT `+credDeliveryMetaColumns+`, c.encrypted_value FROM credentials c
		WHERE `+workspaceDefaultEndpointWhere+`
		ORDER BY c.created_at DESC, c.id ASC
		LIMIT 1
	`, workspaceDefaultEndpointArgs(workspaceID, agentID)...), &encValue)
	credID := meta.ID
	if err != nil {
		if err != sql.ErrNoRows && logger != nil {
			logger.Warn("resolve workspace local-model endpoint", "error", err)
		}
		return localModelEndpoint{}
	}
	// #5045: this branch reads the vault directly, bypassing the gated
	// credential list, so the approved-hosts precondition is asked here. A
	// withheld endpoint reaches the run neither as base URL nor as key.
	if ok, why := credhostgate.Deliverable(ctx, db, agentID, credID); !ok {
		if logger != nil {
			logger.Warn("host-bound workspace endpoint withheld", "credential_id", credID, "reason", why)
		}
		return localModelEndpoint{}
	}
	// Credentials v2 (security review 3, finding 6): decided before the value
	// is opened, like every other delivered credential. A refusal withholds
	// the endpoint entirely.
	consumer, use := gate.endpointConsumer(consumer)
	if !use {
		return localModelEndpoint{}
	}
	if !gate.allowDelivery(ctx, meta, creddelivery.PartValue, consumer) {
		return localModelEndpoint{}
	}
	dec, err := decryptCredential(encValue)
	if err != nil {
		if logger != nil {
			logger.Warn("decrypt workspace local-model endpoint", "error", err)
		}
		return localModelEndpoint{}
	}
	if isPendingSentinel(dec) || validateEndpointURL(dec) != "" {
		return localModelEndpoint{}
	}
	ep, _ := endpointFromValue(dec)
	// Rechecked by the shape of the key once open, like every delivered row
	// (security review 4, finding 6): the key, not the endpoint object, is
	// what the orchestrator may inline. Not recorded as the row's marker,
	// which classifies the stored value as a whole.
	if !gate.allowOpenedMeta(ctx, meta, "", consumer, ep.APIKey) {
		return localModelEndpoint{}
	}
	ep.CredentialID = credID
	ep.SourceRevision = endpointSourceRevision(encValue)
	ep.Type, ep.Provider, ep.Sensitivity = meta.Type, meta.Provider, meta.Sensitivity
	ep.AgentDeliveryException = meta.AgentDelivery == credAgentDeliveryException
	return ep
}

// Hash ciphertext, never low-entropy plaintext. The revision binds an endpoint
// projection to the exact Vault value and changes on rotation without exposing
// auth material. Authority and host restrictions are rechecked separately.
func endpointSourceRevision(encrypted string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(encrypted)))
}

// endpointGraceRevision reports whether revision is the previous value of
// credID inside an open rotation grace window (#1882). Rotation keeps the old
// ciphertext verbatim in credential_rotations.old_value, so a sidecar booted
// before the rotation presents sha256 of exactly that ciphertext. The window
// gate matches attachDeliveredCredentialGrace: ACTIVE, not expired, value
// still present. Ending grace early or expiry refuses the old revision.
func endpointGraceRevision(ctx context.Context, db endpointQuerier, credID, revision string) bool {
	if credID == "" || revision == "" {
		return false
	}
	// Only the most recent open rotation, the same row grace delivery uses: a
	// value from two rotations ago is not the one any current sidecar holds.
	rows, err := db.QueryContext(ctx, `SELECT old_value FROM credential_rotations
		WHERE credential_id = ? AND status = 'ACTIVE' AND expires_at > ? AND old_value != ''
		ORDER BY rotated_at DESC, id DESC LIMIT 1`,
		credID, leaseComparisonNow())
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var old string
		if rows.Scan(&old) == nil && endpointSourceRevision(old) == revision {
			return true
		}
	}
	return false
}

// endpointFromValue parses a validated stored ENDPOINT_URL value into a
// localModelEndpoint. Returns ok=false only when the base URL is empty after
// parsing (callers have already run validateEndpointURL).
func endpointFromValue(value string) (localModelEndpoint, bool) {
	baseURL, apiKey, headers, err := parseEndpointValue(value)
	if err != nil || baseURL == "" {
		return localModelEndpoint{}, false
	}
	return localModelEndpoint{BaseURL: baseURL, APIKey: apiKey, Headers: headers}, true
}

// localModelCredentialMeta is the local_model_credential object of the run
// resolve: the value-less metadata of the credential the local-model key came
// from.
type localModelCredentialMeta struct {
	ID                     string `json:"id,omitempty"`
	Type                   string `json:"type,omitempty"`
	Provider               string `json:"provider,omitempty"`
	Sensitivity            string `json:"sensitivity,omitempty"`
	AgentDeliveryException bool   `json:"agent_delivery_exception,omitempty"`
}

// workspaceDefaultEndpointWhere selects, for credentials aliased as c, the
// ENDPOINT_URL rows that are a workspace default for one agent (branch 2 of
// resolveLocalModelEndpoint); its arguments are workspaceDefaultEndpointArgs.
// The mode view asks the same question, so it lists exactly the endpoint a
// run would get.
const workspaceDefaultEndpointWhere = `c.workspace_id = ? AND c.type = ? AND c.status = 'ACTIVE' AND c.deleted_at IS NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM agent_credentials ac WHERE ac.credential_id = c.id
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM credential_bindings b
		      WHERE b.credential_id = c.id AND b.scope = 'AGENT'
		  )
		  AND (c.scope = 'WORKSPACE'
		       OR EXISTS (SELECT 1 FROM credential_crews cc JOIN agents a ON a.crew_id=cc.crew_id WHERE cc.credential_id=c.id AND a.id=? AND a.workspace_id=c.workspace_id AND a.deleted_at IS NULL))
		  AND (NOT EXISTS (SELECT 1 FROM credential_crews cc WHERE cc.credential_id=c.id)
		       OR EXISTS (SELECT 1 FROM credential_crews cc JOIN agents a ON a.crew_id=cc.crew_id WHERE cc.credential_id=c.id AND a.id=? AND a.workspace_id=c.workspace_id AND a.deleted_at IS NULL))
		  AND (NOT EXISTS (SELECT 1 FROM credential_bindings cb WHERE cb.credential_id=c.id AND cb.scope='CREW')
		       OR EXISTS (SELECT 1 FROM credential_bindings cb JOIN agents a ON a.crew_id=cb.crew_id WHERE cb.credential_id=c.id AND cb.scope='CREW' AND cb.workspace_id=c.workspace_id AND a.id=? AND a.workspace_id=c.workspace_id AND a.deleted_at IS NULL))
		  AND COALESCE(c.handle_only,0)=0`

func workspaceDefaultEndpointArgs(workspaceID, agentID string) []any {
	return []any{workspaceID, CredTypeEndpointURL, agentID, agentID, agentID}
}

// endpointConsumer is where the workspace-default endpoint's key goes under
// this gate, and whether the run uses the endpoint at all. A run hands it to
// consumer (the sidecar proxy). An agent-to-agent query has no sidecar path:
// the orchestrator inlines the key into OPENCODE_CONFIG_CONTENT, an agent env
// variable, so it is decided by the same peer-query rule as every other row
// (peerQueryConsumer), before it is opened (security review 6, finding 1).
// Such a query uses the endpoint only when the queried agent runs a local
// model; otherwise the key is neither decided nor opened.
func (g *credDeliveryGate) endpointConsumer(consumer creddelivery.Consumer) (creddelivery.Consumer, bool) {
	if g == nil || !g.peerQuery {
		return consumer, true
	}
	if !orchestrator.UsesLocalEndpointModel(g.run.CLIAdapter, g.run.LLMModel) {
		return consumer, false
	}
	return peerQueryConsumer(consumer, CredTypeEndpointURL, "", g.run), true
}
