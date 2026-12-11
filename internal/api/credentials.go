package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/credprovider"
	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// CredentialHandler provides CRUD endpoints for managing encrypted credentials (API keys, tokens, OAuth).

type CredentialHandler struct {
	db     *sql.DB
	logger *slog.Logger
	// container reaches running crew containers to reconcile file-based
	// /secrets on revoke (#814). nil when Docker isn't wired (tests,
	// --no-docker) — reconciliation then no-ops. Set via SetContainer.
	container provider.ContainerProvider
	// loginRefresher runs POST /{id}/refresh (docs/prd/provider-logins.md
	// §10.3). nil when not wired (tests); the route then answers 503.
	loginRefresher *ProviderLoginRefresher
	// mcpGatewayV1 mirrors Config.Credentials.MCPGatewayV1: an HTTP MCP
	// server's credential is computed as reaching the sidecar gateway
	// (protected) only when it is on. Set via WithCredentialsConfig.
	mcpGatewayV1 bool
	// keeperEnabled reports whether Keeper is on for the instance
	// (keepercfg). With it on, a credential granted to an agent can be
	// injected by /keeper/execute into a command in that agent's container,
	// which the mode view shows. nil means off (tests).
	keeperEnabled func() bool
}

// deliveryMode computes a credential's mode with this handler's rollout
// flags and Keeper setting.
func (h *CredentialHandler) deliveryMode(f credentialModeFacts) credentialDeliveryMode {
	f.KeeperOn = h.keeperEnabled != nil && h.keeperEnabled()
	f.DeliveryV2 = processCredentialDeliveryV2.Load()
	return computeCredentialDeliveryMode(f, h.mcpGatewayV1)
}

// decryptEndpointURLForRead returns the decrypted endpoint URL for an
// ENDPOINT_URL credential so read endpoints can echo it (a base URL is a
// destination, not a secret — same reasoning as the cleartext username).
// Returns nil for every other type, for a PENDING sentinel body, or on a
// decrypt error — the value must never leak for a secret type, and a read
// path must not 500 on one bad row.
func decryptEndpointURLForRead(credType, encValue string, logger *slog.Logger) *string {
	if credType != CredTypeEndpointURL || encValue == "" {
		return nil
	}
	dec, err := decryptCredential(encValue)
	if err != nil {
		if logger != nil {
			logger.Warn("decrypt ENDPOINT_URL for read", "error", err)
		}
		return nil
	}
	if dec == "" || isPendingSentinel(dec) {
		return nil
	}
	// #961: the stored value may be a bare URL or a {baseURL,apiKey,headers}
	// object. Echo ONLY the base URL — the auth token/headers must never
	// leave the server through a read path.
	baseURL, _, _, err := parseEndpointValue(dec)
	if err != nil || baseURL == "" {
		return nil
	}
	return &baseURL
}

// NewCredentialHandler creates a CredentialHandler with the given database and logger.

func NewCredentialHandler(db *sql.DB, logger *slog.Logger) *CredentialHandler {
	return &CredentialHandler{db: db, logger: logger}
}

// SetContainer wires the container provider used to remove revoked file-based
// credentials from running containers (#814).
func (h *CredentialHandler) SetContainer(cp provider.ContainerProvider) { h.container = cp }

type credentialResponse struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Description  *string  `json:"description"`
	Type         string   `json:"type"`
	Provider     string   `json:"provider"`
	Status       string   `json:"status"`
	Scope        string   `json:"scope"`
	CrewID       *string  `json:"crew_id"`
	CrewIDs      []string `json:"crew_ids"`
	AccountLabel *string  `json:"account_label"`
	AccountEmail *string  `json:"account_email"`
	// Username is the cleartext identifier half of USERPASS credentials,
	// nil for every other type. Safe to expose because usernames are
	// not secrets — the password lives encrypted in encrypted_value
	// and is never returned by any read endpoint.
	Username *string `json:"username"`
	// EndpointURL is the decrypted value of an ENDPOINT_URL credential
	// (#955) — an OpenAI-compatible base URL, not a secret, so it is
	// echoed back on read the way Username is. nil for every other type;
	// no read endpoint ever returns the value of a secret credential.
	EndpointURL *string `json:"endpoint_url,omitempty"`
	// Testable reports whether Crewship maintains a real upstream probe for
	// this credential's (provider, type) — i.e. whether POST /{id}/test can
	// answer "does this still work" rather than "we didn't look". Server-side
	// so the client needs no second list; the detail sheet renders its Test
	// action from this. See probeSupportedProviders.
	Testable bool `json:"testable"`
	// Sensitivity is the reveal classification (STANDARD / RESTRICTED /
	// SEALED, see credentials_reveal.go). Read paths carry it because it
	// decides whether a reveal is possible AT ALL — SEALED is refused for
	// every role including OWNER — and a client that cannot see it can only
	// discover the refusal by letting the user click and take a 403. That is
	// the affordance-then-403 shape this surface has been removing.
	Sensitivity string `json:"sensitivity"`
	// SecurityLevel is the Keeper tier (1–4, internal/keeper/tier.go). Read paths
	// carry it for the same reason Sensitivity is here: it decides what happens
	// when an agent asks for this credential — at L4 every read becomes a human
	// approval — and a client that cannot see the tier can neither show it nor let
	// an operator change it. The console had no tier control at all until it did,
	// which is why every credential created through the UI was L1.
	SecurityLevel int `json:"security_level"`
	// SecurityLevelLabel is the same tier as the operator-facing name ("L4 ·
	// critical"), served rather than mapped client-side so the console, the CLI
	// and the judge prompt cannot drift into three different vocabularies.
	SecurityLevelLabel string  `json:"security_level_label"`
	TokenExpiresAt     *string `json:"token_expires_at"`
	LastCheckedAt      *string `json:"last_checked_at"`
	LastError          *string `json:"last_error"`
	// LastUsedAt is the latest USE event recorded by RecordCredentialEvent.
	// Distinct from LastCheckedAt — that's a health-check timestamp.
	// Drives the Stale status (last_used_at < now-90d) in the 5-state
	// taxonomy from CONNECTIONS.md §3.4.
	LastUsedAt *string `json:"last_used_at"`
	// LastUsedIPs is the parsed JSON array (max 5, ringbuffer) so the
	// FE doesn't have to second-parse an embedded JSON string.
	LastUsedIPs []string `json:"last_used_ips"`
	// Tags is the parsed JSON array of free-form labels. Always
	// non-nil so the FE can iterate without a null check.
	Tags       []string `json:"tags"`
	CreatedAt  string   `json:"created_at"`
	UpdatedAt  string   `json:"updated_at"`
	AgentCount int      `json:"_count_agent_credentials"`
	AgentNames []string `json:"agent_names"`
	// AgentIDs are the same agents as AgentNames, in the same order.
	//
	// The names alone could say WHICH agents hold a credential but never
	// point at one: an avatar, a link and a filter facet are all keyed by
	// id, and a console that only had names had to either omit the agent's
	// face or derive one from the name — which would render a different
	// avatar for the same agent than every other page shows. Always
	// non-nil, and index-aligned with AgentNames by construction (one
	// query, one ORDER BY).
	AgentIDs []string `json:"agent_ids"`
	MCPUsed  bool     `json:"mcp_used"`
	// Attribution (v98). CreatedByActorType is one of 'user' /
	// 'agent' / 'system'; nil only on pre-v98 rows that the
	// migration hasn't backfilled to 'user' (no such case in
	// SQLite since the default kicks in, kept *string for forward-
	// compat with future schema changes).
	CreatedByActorType    *string `json:"created_by_actor_type"`
	CreatedByActorID      *string `json:"created_by_actor_id"`
	ProvisionedForService *string `json:"provisioned_for_service"`
	// Login is the provider-login view (docs/prd/provider-logins.md §10.1):
	// present on a PROVIDER_LOGIN row and, derived, on an AI_CLI_TOKEN or
	// API_KEY row of a model provider; absent on every other credential.
	Login *loginView `json:"login,omitempty"`
	// FolderID is the Vault folder the credential is filed in (nil = unfiled).
	FolderID *string `json:"folder_id"`
	// ReplaceDue is true when the folder's replace-reminder has elapsed since
	// the value was created or last rotated. ReplaceAfter is the RFC3339 moment
	// it elapses (nil when the folder sets no reminder). Nothing rotates on its
	// own; this only feeds the "needs attention" view.
	ReplaceDue   bool    `json:"replace_due"`
	ReplaceAfter *string `json:"replace_after"`
	// DeliveryMode is how this credential would reach an agent (credentials
	// PRD 1.0 §1): PROTECTED, EXCEPTION or REFUSED, computed by
	// creddelivery.Decide for every consumer the credential would actually
	// be handed to (credentials_mode.go). DeliveryReason is Decide's stable
	// reason for the worst of them. Empty when the mode could not be loaded.
	DeliveryMode      string   `json:"delivery_mode"`
	DeliveryReason    string   `json:"delivery_reason"`
	DeliveryConsumers []string `json:"delivery_consumers"`
	// DeliveryPeerQuery is the agent-to-agent query line (credentials_mode.go),
	// absent when a peer query would not move the credential.
	DeliveryPeerQuery *credentialConsumerLine `json:"delivery_peer_query,omitempty"`
	// DeliveryCrewService is the crew service line (credentials_mode.go),
	// absent when no crew service's env_refs reference the credential.
	DeliveryCrewService *credentialConsumerLine `json:"delivery_crew_service,omitempty"`
	// AgentDeliveryException is the admin-approved plaintext exception
	// (credentials.agent_delivery), nil when none is approved.
	AgentDeliveryException *credentialModeExceptionView `json:"agent_delivery_exception"`
}

// Batch loaders and junction-table helpers live in credentials_loaders.go
// to keep this file focused on HTTP handler methods.

// List returns all credentials in the workspace (without secret values).
// GET /api/v1/credentials

func (h *CredentialHandler) List(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	q := r.URL.Query()

	// Crew-scoped visibility: roles below MANAGER (= MEMBER, VIEWER)
	// see workspace-scoped credentials plus credentials assigned to
	// crews they belong to. MANAGER+ see everything in the workspace
	// — they're the ones who own the credential lifecycle. The split
	// happens at the SQL level so we never serialise rows the caller
	// can't see.
	visFilter, visArgs := credentialVisibilityFilter(role, user)

	// Shared WHERE: workspace + visibility + optional server-side search/tag
	// filters (#1033). Filters apply in BOTH the legacy and paginated modes.
	where := "c.workspace_id = ? AND c.deleted_at IS NULL " + visFilter
	whereArgs := append([]any{workspaceID}, visArgs...)
	// `q` is the shared name every paged list uses for its search (#2303);
	// `search` stays as the older spelling of the same thing.
	search := strings.TrimSpace(q.Get("q"))
	if search == "" {
		search = strings.TrimSpace(q.Get("search"))
	}
	if search != "" {
		where += ` AND (c.name LIKE ? ESCAPE '\' OR IFNULL(c.description,'') LIKE ? ESCAPE '\')`
		like := "%" + escapeLikeWildcards(search) + "%"
		whereArgs = append(whereArgs, like, like)
	}
	// ?folder_id=<id> lists one Vault folder's credentials directly;
	// ?folder_id=none the unfiled ones. A folder of another workspace simply
	// matches nothing.
	if folder := strings.TrimSpace(q.Get("folder_id")); folder == "none" {
		where += " AND c.folder_id IS NULL"
	} else if folder != "" {
		where += " AND c.folder_id = ?"
		whereArgs = append(whereArgs, folder)
	}
	if tag := strings.TrimSpace(q.Get("tag")); tag != "" {
		// tags is a JSON array TEXT column (migration v72), not a junction
		// table — json_each expands it; json_each(NULL) yields no rows.
		where += " AND EXISTS (SELECT 1 FROM json_each(c.tags) WHERE value = ?)"
		whereArgs = append(whereArgs, tag)
	}
	// ?kind=provider_login (docs/prd/provider-logins.md §10.1): only the rows
	// that carry a login object — the Providers tab's list. Any other value
	// is a 400 rather than a silent full list.
	if kind := strings.TrimSpace(q.Get("kind")); kind != "" {
		if kind != "provider_login" {
			replyError(w, http.StatusBadRequest, "kind must be provider_login")
			return
		}
		sqlFrag, args := loginRowsSQL()
		where += sqlFrag
		whereArgs = append(whereArgs, args...)
	}

	// #1033: opt-in cursor pagination. When the caller passes paginate=true
	// the response is the {credentials, next_cursor, limit} envelope; without
	// it the endpoint keeps returning a bare array (offset-paginated) exactly
	// as before, so every existing consumer is untouched.
	// Total before any window, same predicate as both paths.
	total, err := countListRows(r.Context(), h.db, "SELECT COUNT(*) FROM credentials c WHERE "+where, whereArgs...)
	if err != nil {
		replyInternalError(w, h.logger, "count credentials", err)
		return
	}

	if q.Get("paginate") == "true" {
		h.listCredentialsPaginated(w, r, where, whereArgs, q, total)
		return
	}

	limit, offset := parsePagination(r, 100, 500)
	args := append(append([]any{}, whereArgs...), limit, offset)
	query := credentialSelectPrefix + where + `
		-- c.id ASC is the pagination tiebreaker: (type, created_at) alone can
		-- tie on bulk-imported credentials sharing a second, and ties that
		-- straddle a page boundary would drop or duplicate rows.
		ORDER BY c.type ASC, c.created_at DESC, c.id ASC
		LIMIT ? OFFSET ?`
	result, err := h.scanCredentialRows(r.Context(), query, args)
	if err != nil {
		replyInternalError(w, h.logger, "list credentials", err)
		return
	}
	h.enrichCredentials(r.Context(), result)
	redactCredentialEndpointURLs(role, result)
	writeListMeta(w, total, limit, offset)
	writeJSON(w, http.StatusOK, result)
}

// credentialListPage is the envelope returned by the opt-in paginated List
// path (#1033). NextCursor is null on the last page.
type credentialListPage struct {
	Credentials []credentialResponse `json:"credentials"`
	NextCursor  *string              `json:"next_cursor"`
	Limit       int                  `json:"limit"`
}

// listCredentialsPaginated serves the paginate=true path: keyset cursor
// pagination ordered by (created_at DESC, id DESC), returning the envelope.
func (h *CredentialHandler) listCredentialsPaginated(w http.ResponseWriter, r *http.Request, where string, whereArgs []any, q url.Values, total int) {
	limit := 50
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			replyError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		if n > 500 {
			n = 500
		}
		limit = n
	}

	args := append([]any{}, whereArgs...)
	if cur := strings.TrimSpace(q.Get("cursor")); cur != "" {
		cAt, cID, err := decodeCredentialCursor(cur)
		if err != nil {
			replyError(w, http.StatusBadRequest, "invalid cursor: "+err.Error())
			return
		}
		// Keyset: strictly "after" the cursor row in (created_at DESC, id DESC).
		where += " AND (c.created_at < ? OR (c.created_at = ? AND c.id < ?))"
		args = append(args, cAt, cAt, cID)
	}
	args = append(args, limit+1) // +1 look-ahead probe to detect a next page

	query := credentialSelectPrefix + where + `
		ORDER BY c.created_at DESC, c.id DESC
		LIMIT ?`
	result, err := h.scanCredentialRows(r.Context(), query, args)
	if err != nil {
		replyInternalError(w, h.logger, "list credentials (paginated)", err)
		return
	}

	var nextCursor *string
	if len(result) > limit {
		last := result[limit-1]
		result = result[:limit]
		c := encodeCredentialCursor(last.CreatedAt, last.ID)
		nextCursor = &c
	}
	h.enrichCredentials(r.Context(), result)
	redactCredentialEndpointURLs(RoleFromContext(r.Context()), result)
	// A cursor page has no offset; the total and the page size still describe
	// the window, so the same two headers as the offset path carry them.
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	w.Header().Set("X-Limit", strconv.Itoa(limit))
	writeJSON(w, http.StatusOK, credentialListPage{Credentials: result, NextCursor: nextCursor, Limit: limit})
}

// credentialSelectPrefix is the shared column list + FROM/WHERE opener for the
// List paths. Callers append their own predicates + ORDER/LIMIT.
const credentialSelectPrefix = `
	SELECT c.id, c.name, c.description, c.type, c.provider, c.status,
		c.scope, c.crew_id, c.account_label, c.account_email, c.username,
		c.token_expires_at, c.last_checked_at, c.last_error,
		c.last_used_at, c.last_used_ips, c.tags,
		c.created_at, c.updated_at,
		c.created_by_actor_type, c.created_by_actor_id, c.provisioned_for_service,
		c.encrypted_value, COALESCE(c.sensitivity, 'STANDARD'), COALESCE(c.security_level, 1),
		(SELECT COUNT(*) FROM agent_credentials WHERE credential_id = c.id) AS agent_count,
		COALESCE(c.created_by, '')
	FROM credentials c
	WHERE `

// scanCredentialRows runs a List query and scans the rows into
// credentialResponse values (crew/agent/mcp enrichment is applied separately
// by enrichCredentials). Never returns a nil slice.
func (h *CredentialHandler) scanCredentialRows(ctx context.Context, query string, args []any) ([]credentialResponse, error) {
	rows, err := h.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := []credentialResponse{}
	sources := map[string]loginSource{}
	for rows.Next() {
		var c credentialResponse
		var lastUsedIPsRaw, tagsRaw sql.NullString
		var encValue, createdBy string
		if err := rows.Scan(&c.ID, &c.Name, &c.Description, &c.Type, &c.Provider,
			&c.Status, &c.Scope, &c.CrewID, &c.AccountLabel, &c.AccountEmail, &c.Username,
			&c.TokenExpiresAt, &c.LastCheckedAt, &c.LastError,
			&c.LastUsedAt, &lastUsedIPsRaw, &tagsRaw,
			&c.CreatedAt, &c.UpdatedAt,
			&c.CreatedByActorType, &c.CreatedByActorID, &c.ProvisionedForService,
			&encValue, &c.Sensitivity, &c.SecurityLevel,
			&c.AgentCount, &createdBy); err != nil {
			return nil, err
		}
		c.LastUsedIPs = parseLastUsedIPs(lastUsedIPsRaw)
		c.Tags = parseTags(tagsRaw)
		c.EndpointURL = decryptEndpointURLForRead(c.Type, encValue, h.logger)
		c.Testable = probeSupported(c.Provider, c.Type)
		c.SecurityLevelLabel = keeper.SecurityLevel(c.SecurityLevel).Label()
		if isLoginRow(c.Type, c.Provider) {
			src := loginSource{CreatedBy: createdBy, EncryptedValue: encValue}
			if c.TokenExpiresAt != nil {
				src.TokenExpiresAt = *c.TokenExpiresAt
			}
			sources[c.ID] = src
		}
		result = append(result, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// rows is closed before the login loader runs its own queries: SQLite
	// serialises against an open cursor (see loadDeliveredCredentials).
	rows.Close()
	attachLoginViews(ctx, h.db, h.logger, result, sources)
	for i := range result {
		result[i].Testable = credentialTestable(result[i])
	}
	return result, nil
}

func credentialTestable(c credentialResponse) bool {
	if c.Type == string(CredTypeProviderLogin) && c.Login != nil {
		switch {
		case c.Login.Mode == providerlogin.ModeAPIKey:
			return probeSupported(c.Provider, string(CredTypeAPIKey))
		case c.Provider == "ANTHROPIC" && c.Login.Mode == providerlogin.ModeSubscription:
			return probeSupported(c.Provider, string(CredTypeAICLIToken))
		}
	}
	return probeSupported(c.Provider, c.Type)
}

// enrichCredentials batch-loads the crew_ids / agent names / mcp-used columns
// for a page of credentials, in place.
func (h *CredentialHandler) enrichCredentials(ctx context.Context, result []credentialResponse) {
	credIDs := make([]string, len(result))
	for i, c := range result {
		credIDs[i] = c.ID
	}
	crewIDsMap := h.loadCrewIDsBatch(ctx, credIDs)
	agentRefsMap := h.loadAgentRefsBatch(ctx, credIDs)
	mcpUsedSet := h.loadMCPUsedBatch(ctx, credIDs)
	folders := h.loadFolderInfoBatch(ctx, credIDs)
	now := time.Now().UTC()
	for i := range result {
		applyFolderInfo(&result[i], folders[result[i].ID], now)
		if ids, ok := crewIDsMap[result[i].ID]; ok {
			result[i].CrewIDs = ids
		} else {
			result[i].CrewIDs = []string{}
		}
		result[i].AgentNames, result[i].AgentIDs = splitAgentRefs(agentRefsMap[result[i].ID])
		result[i].MCPUsed = mcpUsedSet[result[i].ID]
	}
	h.attachDeliveryModes(ctx, result)
}

// splitAgentRefs fans one ordered list of agents out into the two parallel
// arrays the wire format carries. Both are always non-nil so the console can
// iterate without a null check, and both are built from the same slice in the
// same pass — the index alignment the field doc promises cannot drift.
func splitAgentRefs(refs []agentRef) (names []string, ids []string) {
	names = make([]string, 0, len(refs))
	ids = make([]string, 0, len(refs))
	for _, r := range refs {
		names = append(names, r.Name)
		ids = append(ids, r.ID)
	}
	return names, ids
}

// credentialCursorPrefix versions the opaque list cursor so a future format
// change is detectable rather than silently mis-parsed.
const credentialCursorPrefix = "v1:"

// encodeCredentialCursor packs a keyset position (created_at, id) into an
// opaque base64url token. created_at is compared as a string — the stored
// datetime('now') format is lexicographically ordered, matching the ORDER BY.
func encodeCredentialCursor(createdAt, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(credentialCursorPrefix + createdAt + "|" + id))
}

func decodeCredentialCursor(s string) (string, string, error) {
	dec, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return "", "", fmt.Errorf("not valid base64url")
	}
	str := string(dec)
	if !strings.HasPrefix(str, credentialCursorPrefix) {
		return "", "", fmt.Errorf("missing version prefix")
	}
	parts := strings.SplitN(strings.TrimPrefix(str, credentialCursorPrefix), "|", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("malformed cursor")
	}
	return parts[0], parts[1], nil
}

func (h *CredentialHandler) Get(w http.ResponseWriter, r *http.Request) {
	credID := r.PathValue("credentialId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())

	visFilter, visArgs := credentialVisibilityFilter(role, user)
	args := append([]any{credID, workspaceID}, visArgs...)

	var c credentialResponse
	var lastUsedIPsRaw, tagsRaw sql.NullString
	var encValue, createdBy string
	err := h.db.QueryRowContext(r.Context(), `
		SELECT c.id, c.name, c.description, c.type, c.provider, c.status,
			c.scope, c.crew_id, c.account_label, c.account_email, c.username,
			c.token_expires_at, c.last_checked_at, c.last_error,
			c.last_used_at, c.last_used_ips, c.tags,
			c.created_at, c.updated_at,
			c.created_by_actor_type, c.created_by_actor_id, c.provisioned_for_service,
			c.encrypted_value, COALESCE(c.sensitivity, 'STANDARD'), COALESCE(c.security_level, 1),
			(SELECT COUNT(*) FROM agent_credentials WHERE credential_id = c.id) AS agent_count,
			COALESCE(c.created_by, '')
		FROM credentials c
		WHERE c.id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL `+visFilter+`
	`, args...).Scan(&c.ID, &c.Name, &c.Description, &c.Type, &c.Provider,
		&c.Status, &c.Scope, &c.CrewID, &c.AccountLabel, &c.AccountEmail, &c.Username,
		&c.TokenExpiresAt, &c.LastCheckedAt, &c.LastError,
		&c.LastUsedAt, &lastUsedIPsRaw, &tagsRaw,
		&c.CreatedAt, &c.UpdatedAt,
		&c.CreatedByActorType, &c.CreatedByActorID, &c.ProvisionedForService,
		&encValue, &c.Sensitivity, &c.SecurityLevel,
		&c.AgentCount, &createdBy)
	c.LastUsedIPs = parseLastUsedIPs(lastUsedIPsRaw)
	c.Tags = parseTags(tagsRaw)
	c.EndpointURL = decryptEndpointURLForRead(c.Type, encValue, h.logger)
	c.Testable = probeSupported(c.Provider, c.Type)
	c.SecurityLevelLabel = keeper.SecurityLevel(c.SecurityLevel).Label()
	if err != nil {
		if err == sql.ErrNoRows {
			replyError(w, http.StatusNotFound, "Credential not found")
			return
		}
		replyInternalError(w, h.logger, "get credential", err)
		return
	}
	if isLoginRow(c.Type, c.Provider) {
		src := loginSource{CreatedBy: createdBy, EncryptedValue: encValue}
		if c.TokenExpiresAt != nil {
			src.TokenExpiresAt = *c.TokenExpiresAt
		}
		one := []credentialResponse{c}
		attachLoginViews(r.Context(), h.db, h.logger, one, map[string]loginSource{c.ID: src})
		c.Login = one[0].Login
	}
	c.Testable = credentialTestable(c)

	c.CrewIDs = h.loadCrewIDs(r.Context(), c.ID)
	c.AgentNames, c.AgentIDs = splitAgentRefs(h.loadAgentRefsBatch(r.Context(), []string{c.ID})[c.ID])
	c.MCPUsed = h.loadMCPUsedBatch(r.Context(), []string{c.ID})[c.ID]
	applyFolderInfo(&c, h.loadFolderInfoBatch(r.Context(), []string{c.ID})[c.ID], time.Now().UTC())
	one := []credentialResponse{c}
	h.attachDeliveryModes(r.Context(), one)
	c = one[0]
	redactCredentialEndpointURLs(role, one)
	c.EndpointURL = one[0].EndpointURL
	writeJSON(w, http.StatusOK, c)
}

// Update modifies credential metadata and optionally rotates the encrypted secret value.
// PATCH /api/v1/credentials/{credentialId}

func (h *CredentialHandler) Delete(w http.ResponseWriter, r *http.Request) {
	credID := r.PathValue("credentialId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	callerUserID := ""
	if user != nil {
		callerUserID = user.ID
	}

	// Patch M4: structured 403 — audit-friendly WARN with
	// subject/action/resource so an operator chasing "why did Alice
	// get a 403?" doesn't have to grep a wall of generic Forbidden
	// lines. Behaviour identical (canRole "manage" = OWNER/ADMIN).
	if !requireRoleOrForbid(w, h.logger, callerUserID, role,
		"credential.delete", "credential:"+credID, "manage") {
		return
	}

	// One transaction: a credential that is gone but still holds its links
	// keeps its slot occupied, and a second DELETE answers 404.
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "delete credential: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	// Which running containers hold its files, read before the links and fields
	// that say so are erased below.
	var files credentialFiles
	if h.container != nil {
		if files, err = listCredentialFiles(r.Context(), tx, credID, workspaceID); err != nil {
			replyInternalError(w, h.logger, "delete credential: list files", err)
			return
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	res, err := tx.ExecContext(r.Context(),
		"UPDATE credentials SET deleted_at = ? WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL",
		now, credID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "delete credential", err)
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		replyInternalError(w, h.logger, "delete credential: rows affected", err)
		return
	}
	if affected == 0 {
		// Already deleted. If removing it from running containers did not
		// finish then, the list of what to remove was kept: a repeated DELETE
		// runs the removal again and only then reports success.
		var raw string
		err := tx.QueryRowContext(r.Context(), `
			SELECT f.files FROM credential_file_cleanups f
			JOIN credentials c ON c.id = f.credential_id AND c.deleted_at IS NOT NULL
			WHERE f.credential_id = ? AND f.workspace_id = ?`, credID, workspaceID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "Credential not found")
			return
		}
		if err != nil {
			replyInternalError(w, h.logger, "delete credential: read unfinished removal", err)
			return
		}
		pending, err := unmarshalCredentialFiles(credID, raw)
		if err != nil {
			replyInternalError(w, h.logger, "delete credential: read unfinished removal", err)
			return
		}
		_ = tx.Rollback()
		h.finishCredentialFileRemoval(w, r, credID, pending)
		return
	}

	// Clear credential references from agent bindings so integrations
	// show a "credential missing" warning in the UI.
	if _, err := tx.ExecContext(r.Context(),
		"UPDATE agent_mcp_bindings SET credential_id = NULL, credential_approved_by = NULL WHERE credential_id = ?", credID); err != nil {
		replyInternalError(w, h.logger, "delete credential: clear MCP bindings", err)
		return
	}

	// Remove the agent_credentials assignments (#1050). Delete is a SOFT delete
	// (deleted_at), so the `ON DELETE CASCADE` FK never fires — the assignment
	// join rows would otherwise linger, keeping the credential listed as
	// "assigned" and inflating the per-agent credential counts (agents_query.go)
	// long after it's gone. agent_credentials has no independent value once the
	// credential is deleted, so a hard delete is correct here.
	if _, err := tx.ExecContext(r.Context(),
		"DELETE FROM agent_credentials WHERE credential_id = ?", credID); err != nil {
		replyInternalError(w, h.logger, "delete credential: remove assignments", err)
		return
	}

	// Same reasoning for credential_bindings, and one consequence more (§2.5b).
	// A binding IS the claim on a slot: leave it behind and "crew acme's
	// GH_TOKEN" stays occupied by a credential that no longer exists, so the
	// replacement account cannot be bound — the write is refused with a 409
	// naming a credential the vault no longer lists. Deleting the account has
	// to free the slot it filled.
	if _, err := tx.ExecContext(r.Context(),
		"DELETE FROM credential_bindings WHERE credential_id = ?", credID); err != nil {
		replyInternalError(w, h.logger, "delete credential: remove bindings", err)
		return
	}
	// Kept until the removal below is shown to be complete, so a failed or
	// timed-out removal can be retried after the links above are gone.
	if h.container != nil && len(files.targets) > 0 {
		raw, err := files.marshal()
		if err != nil {
			replyInternalError(w, h.logger, "delete credential: record removal", err)
			return
		}
		if _, err := tx.ExecContext(r.Context(), `
			INSERT INTO credential_file_cleanups (credential_id, workspace_id, files, created_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(credential_id) DO UPDATE SET workspace_id = excluded.workspace_id, files = excluded.files, created_at = excluded.created_at`,
			credID, workspaceID, raw, now); err != nil {
			replyInternalError(w, h.logger, "delete credential: record removal", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "delete credential: commit", err)
		return
	}

	// Stamp the timeline so the audit tab still answers "who deleted
	// this and when" after the row is soft-deleted. credential_audit
	// rows survive soft-delete (no FK cascade), so the historical
	// record is preserved.
	deletedBy := callerUserID
	recordCredentialEventBestEffort(r.Context(), h.db, h.logger, credID, AuditEventRevoke, "", clientIP(r),
		map[string]any{"deleted_by": deletedBy, "soft_delete": true})

	auditFromRequest(r, h.db, "credential.delete", "CREDENTIAL", credID, nil)

	h.finishCredentialFileRemoval(w, r, credID, files)
}

// codeCredentialCleanupUnfinished marks a DELETE whose credential is deleted but
// whose removal from running containers is not shown to be complete.
const codeCredentialCleanupUnfinished = "credential_cleanup_unfinished"

// finishCredentialFileRemoval removes a deleted credential's materialized files
// from every running crew container (#814) and answers the DELETE. Success is
// reported only when the removal is shown to be complete; the kept list of
// what to remove is then dropped. Otherwise the answer is 503 with
// deleted=true: the credential is deleted and no run will be given it, but a
// copy may still be readable in a running container until the same DELETE is
// sent again and succeeds. It waits for runs that are writing this credential
// right now, under one hard deadline, so their copies are removed too.
func (h *CredentialHandler) finishCredentialFileRemoval(w http.ResponseWriter, r *http.Request, credID string, files credentialFiles) {
	if h.container != nil && len(files.targets) > 0 {
		err := afterInFlightDeliveries(r.Context(), credID, func(rctx context.Context) error {
			return removeCredentialFiles(rctx, h.logger, h.container, files, nil)
		})
		if err != nil {
			h.logger.Warn("delete credential: removal from running containers unfinished", "credential_id", credID, "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": "The credential is deleted, but removing it from running agents did not finish. " +
					"Delete it again to retry.",
				"code":          codeCredentialCleanupUnfinished,
				"deleted":       true,
				"files_removed": false,
			})
			return
		}
	}
	// A failure here leaves a list whose removal already succeeded; a later
	// DELETE would only run it again.
	if _, err := h.db.ExecContext(context.WithoutCancel(r.Context()),
		`DELETE FROM credential_file_cleanups WHERE credential_id = ?`, credID); err != nil {
		h.logger.Warn("delete credential: drop finished removal", "credential_id", credID, "error", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "deleted": true, "files_removed": true})
}

// Test validates a credential value against the provider's API without storing it.
// POST /api/v1/credentials/test

func (h *CredentialHandler) DefaultEnvVar(w http.ResponseWriter, r *http.Request) {
	prov := r.URL.Query().Get("provider")
	ctype := r.URL.Query().Get("type")
	if ctype == "" {
		// Historical provider-only metadata requests describe a scalar API key,
		// like the legacy body shape of the Test endpoint. Explicit types still
		// use the fail-closed type policy.
		ctype = string(CredTypeAPIKey)
	}
	// #1083: the provider→env-var map is single-sourced in internal/credprovider
	// so this handler and the CLI's --provider help can't drift.
	envVar := credprovider.DefaultEnvVar(prov)
	// testable rides along on the call the Add Credential wizard already makes,
	// so the client never needs its own opinion about which providers can be
	// probed. See probeSupportedProviders for why that second opinion was a bug.
	writeJSON(w, http.StatusOK, map[string]any{
		"env_var":  envVar,
		"testable": probeSupported(prov, ctype),
	})
}

// isAnthropicOAuthToken detects if a value is an Anthropic OAuth/setup token
// rather than a plain API key. OAuth tokens use "sk-ant-oat" prefix.

func isAnthropicOAuthToken(value string) bool {
	return strings.HasPrefix(value, "sk-ant-oat")
}
