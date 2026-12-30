// Package api — Composio managed-integration handler.
//
// Crewship is retiring self-hosted MCP connector management in favour of the
// Composio platform. This handler exposes the project's Composio state to the
// dashboard/CLI so an operator can see the connector catalog (auth configs)
// and the per-user inventory of connected accounts — the read-only foundation
// the agent-binding + MCP-URL generation (later slices) build on.
//
// Isolation model: a Composio `user_id` owns a set of connected accounts.
// Crewship binds each agent to one user_id, so an agent only ever sees that
// user's accounts. The full inventory below is an OPERATOR view (gated on
// "read") and is never handed to an agent.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/composio"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/encryption"
)

// ComposioHandler serves the /api/v1/integrations/composio/* routes. Each
// workspace works only with the API key its own managers saved
// (composio_settings, encrypted). The server's COMPOSIO_API_KEY is not used: one
// key opens one Composio project, and Composio does not say which workspace an
// account in it belongs to.
type ComposioHandler struct {
	db      *sql.DB
	logger  *slog.Logger
	baseURL string // COMPOSIO_BASE_URL; "" = Composio's own host
	// defaultConnector mirrors config.ComposioConfig.DefaultConnector
	// (COMPOSIO_DEFAULT_CONNECTOR). It only feeds the operator-facing
	// /default GET so the dashboard/CLI can show whether the behaviour is
	// armed; the runtime resolver reads its own copy on InternalHandler.
	defaultConnector bool
	// serverKey is COMPOSIO_API_KEY, kept only to refuse it.
	serverKey string
}

// NewComposioHandler wires a handler. cfg's API key is never sent anywhere.
func NewComposioHandler(db *sql.DB, logger *slog.Logger, cfg *config.ComposioConfig) *ComposioHandler {
	h := &ComposioHandler{db: db, logger: logger}
	if cfg != nil {
		h.baseURL = cfg.BaseURL
		h.serverKey = strings.TrimSpace(cfg.APIKey)
		h.defaultConnector = cfg.DefaultConnector
	}
	return h
}

// errComposioKeyUnreadable: the workspace saved a key and it cannot be read or
// decrypted.
var errComposioKeyUnreadable = errors.New("the workspace's Composio key cannot be read")

const (
	msgComposioKeyUnreadable = "This workspace's Composio key can't be read. Save the key again, or remove it, under Integrations."
	msgComposioServerKey     = "This is the server's own COMPOSIO_API_KEY. Enter a key from this workspace's own Composio project."
	msgComposioNotConfigured = "Composio is not configured. Save this workspace's own Composio API key first."
)

// The ciphertext is a revision as well as a secret. Encryption uses a fresh
// nonce on every save, even when the previous key is entered again.
type composioSettingsSnapshot struct {
	encrypted                                    string
	label, defaultUser, defaultServer, managedID sql.NullString
}

const composioSettingsChanged = "Composio settings changed while you were working. Reload and try again. Nothing was saved."

func readComposioSettings(ctx context.Context, db rowQueryer, wsID string) (composioSettingsSnapshot, error) {
	var s composioSettingsSnapshot
	err := db.QueryRowContext(ctx, `SELECT encrypted_api_key, label, default_user_id, default_mcp_server_id, managed_credential_id
		FROM composio_settings WHERE workspace_id = ?`, wsID).Scan(&s.encrypted, &s.label, &s.defaultUser, &s.defaultServer, &s.managedID)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	return s, err
}

func (s composioSettingsSnapshot) check(ctx context.Context, tx *sql.Tx, wsID string) error {
	current, err := readComposioSettings(ctx, tx, wsID)
	if err != nil {
		return err
	}
	if current != s {
		return &composioDefaultError{status: http.StatusConflict, msg: composioSettingsChanged}
	}
	return nil
}

// workspaceKey reads the key and its revision together. Older default
// connectors wrote an unlabelled key that no workspace manager saved.
func (h *ComposioHandler) workspaceKey(ctx context.Context, wsID string) (string, composioSettingsSnapshot, error) {
	s, err := readComposioSettings(ctx, h.db, wsID)
	if err != nil {
		h.logger.Error("composio: read workspace settings", "workspace_id", wsID, "error", err)
		return "", s, errComposioKeyUnreadable
	}
	if wsID == "" || !s.label.Valid || s.encrypted == "" {
		return "", s, nil
	}
	key, err := encryption.Decrypt(s.encrypted)
	if err != nil || key == "" {
		h.logger.Error("composio: decrypt workspace key", "workspace_id", wsID, "error", err)
		return "", s, errComposioKeyUnreadable
	}
	if h.serverKey != "" && key == h.serverKey {
		return "", s, nil
	}
	return key, s, nil
}

func (h *ComposioHandler) writeComposioError(w http.ResponseWriter, r *http.Request, err error) {
	var de *composioDefaultError
	if errors.As(err, &de) {
		writeProblem(w, r, de.status, de.msg)
		return
	}
	internalError(w, r, h.logger, "composio: save changes", err)
}

// clientFor builds a Composio client for the workspace's key. It answers the
// request itself and returns ok=false when the key cannot be read; client is nil
// when none is saved. The base URL is never client-supplied (SSRF): only the
// server's COMPOSIO_BASE_URL may name another host.
func (h *ComposioHandler) clientFor(w http.ResponseWriter, r *http.Request) (client *composio.Client, ok bool) {
	key, _, err := h.workspaceKey(r.Context(), WorkspaceIDFromContext(r.Context()))
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, msgComposioKeyUnreadable)
		return nil, false
	}
	if key == "" {
		return nil, true
	}
	return composio.NewClient(key, h.baseURL), true
}

// composioGatewayError logs the raw client error (full upstream snippet —
// server-log only) and writes a 502 whose detail classifies the upstream
// failure so operators can act on it, instead of the opaque "Composio API
// error" this used to emit (#1192). op names the Composio call that failed
// ("list toolkits", …); extra log attrs may follow the error.
func (h *ComposioHandler) composioGatewayError(w http.ResponseWriter, r *http.Request, op string, err error, logAttrs ...any) {
	h.logger.Error("composio: "+op, append(logAttrs, "error", err)...)
	writeProblem(w, r, http.StatusBadGateway, composioUpstreamDetail(op, err))
}

// composioUpstreamDetail renders a Composio client error as an actionable,
// sanitized problem detail: invalid key vs rate limit vs Composio outage vs
// rejected request vs unreachable host. The upstream body is never included
// verbatim — only the bounded, control-char-stripped excerpt APIError.Detail
// extracts (typically Composio's own error message).
func composioUpstreamDetail(op string, err error) string {
	var ae *composio.APIError
	if errors.As(err, &ae) {
		suffix := ""
		if d := ae.Detail(); d != "" {
			suffix = ": " + d
		}
		switch {
		case ae.StatusCode == http.StatusUnauthorized || ae.StatusCode == http.StatusForbidden:
			return fmt.Sprintf("Composio rejected the configured API key (%s failed with HTTP %d%s) — update it with `crewship integration composio key set`",
				op, ae.StatusCode, suffix)
		case ae.StatusCode == http.StatusTooManyRequests:
			return fmt.Sprintf("Composio rate-limited the request (%s failed with HTTP 429%s) — retry shortly", op, suffix)
		case ae.StatusCode >= 500:
			return fmt.Sprintf("Composio upstream error (%s failed with HTTP %d%s) — Composio may be degraded, retry shortly", op, ae.StatusCode, suffix)
		default:
			return fmt.Sprintf("Composio rejected the request (%s failed with HTTP %d%s)", op, ae.StatusCode, suffix)
		}
	}
	return fmt.Sprintf("Composio API unreachable (%s failed: %s) — check the server's network path to Composio (COMPOSIO_BASE_URL)",
		op, composio.TransportReason(err))
}

// ── Response types ───────────────────────────────────────────────────────────

type composioInventoryResponse struct {
	Enabled     bool                    `json:"enabled"`
	AuthConfigs []composio.AuthConfig   `json:"auth_configs"`
	Users       []composioUserInventory `json:"users"`
}

// composioUserInventory groups one Composio user's connected accounts — the
// isolation unit Crewship binds agents against.
type composioUserInventory struct {
	UserID            string                      `json:"user_id"`
	ConnectedAccounts []composio.ConnectedAccount `json:"connected_accounts"`
}

// ── ListInventory — GET /api/v1/integrations/composio/inventory ──────────────

// ListInventory returns the connector catalog (auth configs) plus all
// connected accounts grouped by Composio user_id. Read-gated: feature-flag
// signal / connected-account metadata isn't enumerated for non-members.
func (h *ComposioHandler) ListInventory(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "read") {
		return
	}

	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	// Provider not configured: report disabled rather than failing, so the
	// dashboard renders the "connect Composio" empty state.
	if client == nil {
		writeJSON(w, http.StatusOK, composioInventoryResponse{
			Enabled:     false,
			AuthConfigs: []composio.AuthConfig{},
			Users:       []composioUserInventory{},
		})
		return
	}

	ctx := r.Context()
	authConfigs, err := client.ListAuthConfigs(ctx)
	if err != nil {
		h.composioGatewayError(w, r, "list auth configs", err)
		return
	}
	accounts, err := client.ListConnectedAccounts(ctx)
	if err != nil {
		h.composioGatewayError(w, r, "list connected accounts", err)
		return
	}

	resp := composioInventoryResponse{
		Enabled:     true,
		AuthConfigs: authConfigs,
		Users:       groupByUser(accounts),
	}
	if resp.AuthConfigs == nil {
		resp.AuthConfigs = []composio.AuthConfig{}
	}
	writeJSON(w, http.StatusOK, resp)
}

// ── ListToolkits — GET /api/v1/integrations/composio/toolkits ────────────────

type composioToolkitsResponse struct {
	Enabled  bool                   `json:"enabled"`
	Total    int                    `json:"total"`
	Toolkits []composio.ToolkitInfo `json:"toolkits"`
}

// toolkitsPageLimit caps the catalog page we proxy from Composio (1000+ apps
// total). The UI drives narrowing via the search box rather than scrolling the
// whole catalog.
const toolkitsPageLimit = 40

// ListToolkits proxies the Composio app catalog (1000+ connectable apps) with
// optional search/category filters. Read-gated.
func (h *ComposioHandler) ListToolkits(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "read") {
		return
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	if client == nil {
		writeJSON(w, http.StatusOK, composioToolkitsResponse{Enabled: false, Toolkits: []composio.ToolkitInfo{}})
		return
	}

	search := r.URL.Query().Get("search")
	category := r.URL.Query().Get("category")
	limit := toolkitsPageLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 100 {
			limit = n
		}
	}

	page, err := client.ListToolkits(r.Context(), search, category, limit)
	if err != nil {
		h.composioGatewayError(w, r, "list toolkits", err)
		return
	}
	if page.Items == nil {
		page.Items = []composio.ToolkitInfo{}
	}
	writeJSON(w, http.StatusOK, composioToolkitsResponse{
		Enabled:  true,
		Total:    page.TotalItems,
		Toolkits: page.Items,
	})
}

// ── ListTools — GET /api/v1/integrations/composio/tools ──────────────────────

type composioToolsResponse struct {
	Enabled bool            `json:"enabled"`
	Total   int             `json:"total"`
	Tools   []composio.Tool `json:"tools"`
}

// toolsPageLimit caps the tools page we proxy from Composio. A single toolkit
// can expose hundreds of tools (GitHub: 846); the UI narrows via search.
const toolsPageLimit = 40

// ListTools proxies the tools a Composio toolkit exposes. `toolkit` is required
// (a 400 otherwise); `search` and `limit` (max 100, default 40) are optional.
// Read-gated; returns enabled:false when the provider is unconfigured.
func (h *ComposioHandler) ListTools(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "read") {
		return
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	if client == nil {
		writeJSON(w, http.StatusOK, composioToolsResponse{Enabled: false, Tools: []composio.Tool{}})
		return
	}

	toolkit := strings.TrimSpace(r.URL.Query().Get("toolkit"))
	if toolkit == "" {
		writeProblem(w, r, http.StatusBadRequest, "toolkit is required")
		return
	}
	search := r.URL.Query().Get("search")
	limit := toolsPageLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 100 {
			limit = n
		}
	}

	page, err := client.ListTools(r.Context(), toolkit, search, limit)
	if err != nil {
		h.composioGatewayError(w, r, "list tools", err, "toolkit", toolkit)
		return
	}
	if page.Items == nil {
		page.Items = []composio.Tool{}
	}
	writeJSON(w, http.StatusOK, composioToolsResponse{
		Enabled: true,
		Total:   page.TotalItems,
		Tools:   page.Items,
	})
}

// ── ListTriggerTypes — GET /api/v1/integrations/composio/triggers ────────────

type composioTriggerTypesResponse struct {
	Enabled  bool                   `json:"enabled"`
	Total    int                    `json:"total"`
	Triggers []composio.TriggerType `json:"triggers"`
}

// triggerTypesPageLimit caps the trigger-types page we proxy from Composio. The
// UI narrows via the toolkit filter / search box.
const triggerTypesPageLimit = 40

// ListTriggerTypes proxies the available trigger types (event subscriptions
// like GMAIL_NEW_MESSAGE). `toolkit`, `search`, and `limit` (max 100, default
// 40) are optional server-side filters. Read-gated; returns enabled:false when
// the provider is unconfigured.
func (h *ComposioHandler) ListTriggerTypes(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "read") {
		return
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	if client == nil {
		writeJSON(w, http.StatusOK, composioTriggerTypesResponse{Enabled: false, Triggers: []composio.TriggerType{}})
		return
	}

	toolkit := strings.TrimSpace(r.URL.Query().Get("toolkit"))
	search := r.URL.Query().Get("search")
	limit := triggerTypesPageLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 100 {
			limit = n
		}
	}

	page, err := client.ListTriggerTypes(r.Context(), toolkit, search, limit)
	if err != nil {
		h.composioGatewayError(w, r, "list trigger types", err)
		return
	}
	if page.Items == nil {
		page.Items = []composio.TriggerType{}
	}
	writeJSON(w, http.StatusOK, composioTriggerTypesResponse{
		Enabled:  true,
		Total:    page.TotalItems,
		Triggers: page.Items,
	})
}

// ── ListActiveTriggers — GET /api/v1/integrations/composio/triggers/active ───

type composioActiveTriggersResponse struct {
	Enabled  bool                       `json:"enabled"`
	Triggers []composio.TriggerInstance `json:"triggers"`
}

// ListActiveTriggers proxies the live trigger instances in the project (all
// users). Read-gated; returns enabled:false when the provider is unconfigured.
func (h *ComposioHandler) ListActiveTriggers(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "read") {
		return
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	if client == nil {
		writeJSON(w, http.StatusOK, composioActiveTriggersResponse{Enabled: false, Triggers: []composio.TriggerInstance{}})
		return
	}

	triggers, err := client.ListActiveTriggers(r.Context())
	if err != nil {
		h.composioGatewayError(w, r, "list active triggers", err)
		return
	}
	if triggers == nil {
		triggers = []composio.TriggerInstance{}
	}
	writeJSON(w, http.StatusOK, composioActiveTriggersResponse{Enabled: true, Triggers: triggers})
}

// ── CreateTrigger — POST /api/v1/integrations/composio/triggers ──────────────

type composioCreateTriggerRequest struct {
	Slug   string         `json:"slug"`
	UserID string         `json:"user_id"`
	Config map[string]any `json:"config"`
}

type composioCreateTriggerResponse struct {
	Enabled bool                     `json:"enabled"`
	Trigger composio.TriggerInstance `json:"trigger"`
}

// CreateTrigger creates (or re-enables) a trigger instance for a user. The body
// carries {slug, user_id, config?}: slug is the trigger-type slug
// (GMAIL_NEW_MESSAGE, …), user_id the Composio user that owns the connected
// account, config the trigger-type-specific configuration. OWNER/ADMIN only.
func (h *ComposioHandler) CreateTrigger(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "manage") {
		return
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	if client == nil {
		writeProblem(w, r, http.StatusBadRequest, msgComposioNotConfigured)
		return
	}
	var req composioCreateTriggerRequest
	if err := readJSON(r, &req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	req.Slug = strings.TrimSpace(req.Slug)
	req.UserID = strings.TrimSpace(req.UserID)
	if req.Slug == "" || req.UserID == "" {
		writeProblem(w, r, http.StatusBadRequest, "slug and user_id are required")
		return
	}

	inst, err := client.CreateTriggerInstance(r.Context(), req.Slug, req.UserID, req.Config)
	if err != nil {
		h.composioGatewayError(w, r, "create trigger instance", err, "slug", req.Slug)
		return
	}
	writeJSON(w, http.StatusOK, composioCreateTriggerResponse{Enabled: true, Trigger: inst})
}

// ── Connect — POST /api/v1/integrations/composio/connect ─────────────────────

type composioConnectRequest struct {
	Toolkit string `json:"toolkit"`
	UserID  string `json:"user_id"`
}

type composioConnectResponse struct {
	RedirectURL        string `json:"redirect_url"`
	ConnectedAccountID string `json:"connected_account_id"`
	UserID             string `json:"user_id"`
}

// Connect starts a hosted-auth (Connect Link) session so a user can authorise
// an app via OAuth. It ensures an auth config exists for the toolkit (creating
// a Composio-managed one if needed), then returns the redirect URL the caller
// opens in the browser. OWNER/ADMIN only.
func (h *ComposioHandler) Connect(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "manage") {
		return
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	if client == nil {
		writeProblem(w, r, http.StatusBadRequest, msgComposioNotConfigured)
		return
	}
	var req composioConnectRequest
	if err := readJSON(r, &req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	req.Toolkit = strings.TrimSpace(req.Toolkit)
	req.UserID = strings.TrimSpace(req.UserID)
	if req.Toolkit == "" || req.UserID == "" {
		writeProblem(w, r, http.StatusBadRequest, "toolkit and user_id are required")
		return
	}

	ctx := r.Context()
	authID, err := client.FindAuthConfig(ctx, req.Toolkit)
	if err != nil {
		h.composioGatewayError(w, r, "find auth config", err)
		return
	}
	if authID == "" {
		authID, err = client.CreateManagedAuthConfig(ctx, req.Toolkit, req.Toolkit+"-crewship")
		if err != nil {
			h.composioGatewayError(w, r, "create auth config", err, "toolkit", req.Toolkit)
			return
		}
	}

	link, err := client.CreateConnectLink(ctx, authID, req.UserID, "")
	if err != nil {
		h.composioGatewayError(w, r, "create connect link", err)
		return
	}
	writeJSON(w, http.StatusOK, composioConnectResponse{
		RedirectURL:        link.RedirectURL,
		ConnectedAccountID: link.ConnectedAccountID,
		UserID:             req.UserID,
	})
}

// ── Agent binding — /api/v1/integrations/composio/agents/{agentId}/bind ──────
//
// Binding assigns a Composio user (its connected accounts/tools) to a specific
// agent. The agent then gets a per-user-scoped MCP server at runtime WITHOUT
// any change to resolveAgentMCPServers: we persist the three rows the existing
// resolver already reads —
//
//  1. credentials              — holds the Composio API key (type API_KEY,
//     so the binding's cred_type 'api_key' + cred_header 'x-api-key' makes the
//     sidecar inject `x-api-key: <key>` on the streamable-http MCP request).
//  2. workspace_mcp_servers    — points at the Composio MCP URL scoped to the
//     user (`?user_id=<id>`), transport streamable-http.
//  3. agent_mcp_bindings       — joins the agent to that workspace server +
//     the credential. The polymorphic-FK trigger requires (2) to exist first.
//
// All three are upserts on their UNIQUE keys so re-binding the same user is
// idempotent.

// composioAppScope is one granted app in a bind request: a toolkit plus the
// tool scope to expose for it.
//
//	mode "full"   → every tool the app has (allowed_tools empty on the MCP server).
//	mode "read"   → only the app's read-ish tools (resolved server-side via isReadTool).
//	mode "custom" → exactly the slugs in Tools (validated against the app's real tools).
type composioAppScope struct {
	Toolkit string `json:"toolkit"`
	Mode    string `json:"mode"`
	// Tools is nil only when the field was left out, which keeps the current
	// list. See namesNoTools for one sent empty.
	Tools composioToolList `json:"tools"`
}

// composioToolList tells a list left out (nil) from [] and null (empty, not nil).
type composioToolList []string

func (l *composioToolList) UnmarshalJSON(raw []byte) error {
	list := []string{}
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	*l = append(composioToolList{}, list...)
	return nil
}

// namesNoTools reports a custom app sent with a tool list that names nothing.
// It asks for no tools, so it is neither the list the agent has nor a grant.
func (a composioAppScope) namesNoTools() bool {
	return a.Tools != nil && strings.EqualFold(strings.TrimSpace(a.Mode), "custom") &&
		!slices.ContainsFunc(a.Tools, func(t string) bool { return strings.TrimSpace(t) != "" })
}

// composioBindRequest is the POST body for binding a Composio user to an agent.
// The current shape is {user_id, apps:[{toolkit,mode,tools}]}; the legacy
// {user_id, toolkits:[...]} shape is still accepted (each toolkit ⇒ an app at
// mode "full") for backward compatibility. A list that was sent empty is the
// whole app set too, see emptySelection.
type composioBindRequest struct {
	UserID   string             `json:"user_id"`
	Apps     []composioAppScope `json:"apps"`
	Toolkits []string           `json:"toolkits"`

	// Expected is the app set the caller started from; nil = not compared. See
	// composioSameApps.
	Expected *[]composioExpectedApp `json:"expected"`

	// One app's fields at the top level. No such shape is accepted: they are
	// read only so that a request which put its app here is refused, not taken
	// for one that names no app.
	Toolkit json.RawMessage `json:"toolkit"`
	Mode    json.RawMessage `json:"mode"`
	Tools   json.RawMessage `json:"tools"`
}

// misplacedApp reports a request that describes an app outside apps[]. Beside a
// list too: the app or scope it names would be ignored without a word.
func (r composioBindRequest) misplacedApp() bool {
	return r.Toolkit != nil || r.Mode != nil || r.Tools != nil
}

// emptySelection reports a request that names its app set and names no app.
// JSON tells `[]` (non-nil, empty) from an absent or null field (nil); a request
// with neither field keeps its own meaning in normalizeComposioApps.
func (r composioBindRequest) emptySelection() bool {
	return (r.Apps != nil || r.Toolkits != nil) && len(r.Apps) == 0 && len(r.Toolkits) == 0
}

// composioReadVerbs is the token set isReadTool matches a tool slug against to
// classify it as read-only. Conservative on purpose: an unrecognised verb is
// treated as NOT read so a read-mode binding never over-grants a write tool.
var composioReadVerbs = map[string]struct{}{
	"GET": {}, "LIST": {}, "FETCH": {}, "SEARCH": {}, "READ": {}, "FIND": {},
	"DOWNLOAD": {}, "EXPORT": {}, "RETRIEVE": {}, "COUNT": {}, "CHECK": {},
	"VIEW": {}, "GETPROFILE": {},
}

// composioWriteVerbs are mutation tokens that DISQUALIFY a slug from read mode
// even when it also carries a read verb. This is the tightened guard: e.g.
// GOOGLECALENDAR_CALENDAR_LIST_INSERT / _PATCH / _UPDATE / _DELETE contain
// "LIST" but mutate, so they must never land in a read-only grant.
var composioWriteVerbs = map[string]struct{}{
	"CREATE": {}, "UPDATE": {}, "DELETE": {}, "INSERT": {}, "PATCH": {}, "PUT": {},
	"POST": {}, "SEND": {}, "ADD": {}, "REMOVE": {}, "MODIFY": {}, "SET": {},
	"MOVE": {}, "TRASH": {}, "CLEAR": {}, "IMPORT": {}, "WRITE": {}, "REPLY": {},
	"FORWARD": {}, "ENABLE": {}, "DISABLE": {}, "REVOKE": {}, "MARK": {},
	"ARCHIVE": {}, "UNARCHIVE": {}, "ASSIGN": {}, "RENAME": {}, "DUPLICATE": {},
	"COPY": {}, "UPLOAD": {}, "BATCH": {}, "DRAFT": {}, "REPLACE": {}, "MERGE": {},
	"CANCEL": {}, "DECLINE": {}, "ACCEPT": {}, "APPROVE": {}, "SUBMIT": {},
	"UNTRASH": {}, "RESTORE": {}, "STOP": {}, "START": {}, "RUN": {}, "EXECUTE": {},
	"TRIGGER": {}, "PUBLISH": {}, "UNPUBLISH": {}, "LOCK": {}, "UNLOCK": {},
}

// isReadTool reports whether a Composio tool slug looks read-only. It strips the
// leading toolkit prefix (e.g. "GMAIL_") and checks whether any remaining
// underscore-token is one of composioReadVerbs (case-insensitive). Heuristic and
// deliberately conservative — when unsure it returns false so we never expose a
// mutating tool under a "read" scope.
func isReadTool(slug string) bool {
	s := strings.ToUpper(strings.TrimSpace(slug))
	if i := strings.Index(s, "_"); i >= 0 {
		s = s[i+1:]
	}
	tokens := strings.Split(s, "_")
	// Write verbs take precedence: any mutation token disqualifies the slug even
	// if it also carries a read verb (e.g. CALENDAR_LIST_INSERT).
	for _, tok := range tokens {
		if _, ok := composioWriteVerbs[tok]; ok {
			return false
		}
	}
	for _, tok := range tokens {
		if _, ok := composioReadVerbs[tok]; ok {
			return true
		}
	}
	return false
}

// composioScopeTag derives a short, name-safe tag identifying a tool-scope set,
// so the per-(app,scope) Composio MCP server name stays stable and within
// Composio's 30-char [a-zA-Z0-9- ] limit. Empty allowedTools (full scope) → "full";
// otherwise an 8-hex FNV hash of the sorted, lowercased tool slugs (the set, not
// the order). Identical scopes reuse the same Composio server.
func composioScopeTag(allowedTools []string) string {
	if len(allowedTools) == 0 {
		return "full"
	}
	tools := make([]string, len(allowedTools))
	for i, t := range allowedTools {
		tools[i] = strings.ToLower(t)
	}
	sort.Strings(tools)
	hsh := fnv.New32a()
	_, _ = hsh.Write([]byte(strings.Join(tools, ",")))
	return fmt.Sprintf("%08x", hsh.Sum32())
}

// composioServerName builds the Composio MCP server name for one (workspace,
// toolkit, scope). Composio caps names at 30 chars of [a-zA-Z0-9- ], so we use
// the last 8 chars of the workspace id and, when the toolkit slug would push the
// name over the limit, replace the slug with an 8-hex FNV hash of it (the server
// stays unique because the hash is deterministic per slug). The "full"/scope-hash
// suffix keeps different scopes of the same app on different servers.
func composioServerName(wsID, toolkitSlug, scopeTag string) string {
	wsShort := wsID
	if len(wsShort) > 8 {
		wsShort = wsShort[len(wsShort)-8:]
	}
	slug := strings.ToLower(toolkitSlug)
	name := "crewship-" + wsShort + "-" + slug + "-" + scopeTag
	if len(name) > 30 {
		// Composio caps names at 30 chars. Collapse slug+scope into a single
		// 8-hex hash so the name is always "crewship-<ws8>-<8hex>" = 26 chars,
		// deterministic per (slug, scope) within the workspace (read/custom apps
		// and long slugs like googlecalendar land here).
		hsh := fnv.New32a()
		_, _ = hsh.Write([]byte(slug + ":" + scopeTag))
		name = "crewship-" + wsShort + "-" + fmt.Sprintf("%08x", hsh.Sum32())
	}
	return name
}

// composioModeLabel renders the human-readable scope label embedded in a
// workspace_mcp_servers display_name. ListAgentBindings parses the mode back out
// of this label (storage has no dedicated mode column).
func composioModeLabel(mode string, toolCount int) string {
	switch mode {
	case "read":
		return "Read-only"
	case "custom":
		return fmt.Sprintf("Custom %d", toolCount)
	default:
		return "Full"
	}
}

// composioModeFromDisplay is the inverse of composioModeLabel: it recovers the
// scope mode from a stored display_name ("…· Full" / "…· Read-only" / "…· Custom N").
func composioModeFromDisplay(display string) string {
	idx := strings.LastIndex(display, "·")
	if idx < 0 {
		return ""
	}
	label := strings.TrimSpace(display[idx+len("·"):])
	switch {
	case strings.HasPrefix(label, "Read"):
		return "read"
	case strings.HasPrefix(label, "Custom"):
		return "custom"
	case strings.HasPrefix(label, "Full"):
		return "full"
	}
	return ""
}

// composioBindAppResult is one provisioned app in the bind response.
type composioBindAppResult struct {
	Toolkit  string `json:"toolkit"`
	Mode     string `json:"mode"`
	Endpoint string `json:"endpoint"`
}

type composioBindResponse struct {
	AgentID string                  `json:"agent_id"`
	UserID  string                  `json:"user_id"`
	Apps    []composioBindAppResult `json:"apps"`
}

// The name detects collisions. Only the internal settings link proves ownership.
const composioManagedKeyName = "composio-managed-key"

var errComposioCopyConflict = &composioDefaultError{status: http.StatusConflict, msg: "A secret named composio-managed-key already exists and cannot safely be used by Composio. In Credentials, rename or delete the composio-managed-key secret and try again. Nothing was saved."}

// composioCopyID accepts only the workspace settings link. A second consumer must never inherit a refreshed key.
func composioCopyID(ctx context.Context, db rowQueryer, wsID string) (string, error) {
	var id string
	var owned, shared bool
	err := db.QueryRowContext(ctx, `
        SELECT c.id,
            EXISTS (SELECT 1 FROM composio_settings s WHERE s.workspace_id = c.workspace_id AND s.managed_credential_id = c.id)
                AND c.name = ?2 AND c.type = 'API_KEY' AND c.provider = 'CUSTOM' AND c.scope = 'WORKSPACE',
            EXISTS (SELECT 1 FROM agent_credentials WHERE credential_id = c.id)
            OR EXISTS (SELECT 1 FROM credential_crews WHERE credential_id = c.id)
            OR EXISTS (SELECT 1 FROM credential_bindings WHERE credential_id = c.id)
            OR EXISTS (SELECT 1 FROM keeper_governance_settings WHERE gov_model_credential_id = c.id)
            OR EXISTS (SELECT 1 FROM agent_mcp_bindings b WHERE b.credential_id = c.id AND NOT EXISTS (
                SELECT 1 FROM workspace_mcp_servers s WHERE s.id = b.mcp_server_id AND s.workspace_id = c.workspace_id
                    AND b.mcp_server_scope = 'workspace' AND s.icon = 'composio'
                    AND (s.name = 'composio-' || b.agent_id OR instr(s.name, 'composio-' || b.agent_id || '-') = 1)))
        FROM credentials c
        WHERE c.workspace_id = ?1 AND c.deleted_at IS NULL AND
            (c.name = ?2 OR c.id = (SELECT managed_credential_id FROM composio_settings WHERE workspace_id = ?1))
        ORDER BY c.name = ?2 DESC LIMIT 1`,
		wsID, composioManagedKeyName).Scan(&id, &owned, &shared)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !owned || shared {
		return "", errComposioCopyConflict
	}
	return id, nil
}

func saveComposioCopy(ctx context.Context, tx *sql.Tx, wsID, enc string, createdBy any, now string) (string, error) {
	id, err := composioCopyID(ctx, tx, wsID)
	if err != nil {
		return "", err
	}
	if id == "" {
		if err := releaseCredentialNameIn(ctx, tx, wsID, composioManagedKeyName); err != nil {
			return "", err
		}
		id = generateCUID()
		_, err = tx.ExecContext(ctx, `INSERT INTO credentials (id,workspace_id,name,encrypted_value,type,provider,scope,created_by,created_at,updated_at)
            VALUES (?,?,?,?,'API_KEY','CUSTOM','WORKSPACE',?,?,?)`, id, wsID, composioManagedKeyName, enc, createdBy, now, now)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE credentials SET encrypted_value=?,status='ACTIVE',last_error=NULL,updated_at=?
            WHERE id=? AND workspace_id=?`, enc, now, id, wsID)
	}
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `UPDATE composio_settings SET managed_credential_id=? WHERE workspace_id=?`, id, wsID)
	return id, err
}

// composioUserIDFromEndpoint extracts the `user_id` query param from a persisted
// Composio MCP endpoint, the inverse of the suffix BindAgent appends. Empty when
// the endpoint can't be parsed or carries no user_id.
func composioUserIDFromEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return u.Query().Get("user_id")
}

// normalizeComposioApps resolves the granted app set from a bind request into a
// deduped, lower-cased list with a default mode of "full". Priority: explicit
// apps[] → legacy toolkits[] (each at full) → when both empty, every connected
// app (from acBySlug) at full. The first occurrence of a toolkit wins.
func normalizeComposioApps(req composioBindRequest, acBySlug map[string]string) []composioAppScope {
	var raw []composioAppScope
	switch {
	case len(req.Apps) > 0:
		raw = req.Apps
	case len(req.Toolkits) > 0:
		for _, t := range req.Toolkits {
			raw = append(raw, composioAppScope{Toolkit: t, Mode: "full"})
		}
	default:
		slugs := make([]string, 0, len(acBySlug))
		for s := range acBySlug {
			slugs = append(slugs, s)
		}
		sort.Strings(slugs)
		for _, s := range slugs {
			raw = append(raw, composioAppScope{Toolkit: s, Mode: "full"})
		}
	}
	seen := map[string]struct{}{}
	out := make([]composioAppScope, 0, len(raw))
	for _, a := range raw {
		slug := strings.ToLower(strings.TrimSpace(a.Toolkit))
		if slug == "" {
			continue
		}
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		mode := strings.ToLower(strings.TrimSpace(a.Mode))
		if mode == "" {
			mode = "full"
		}
		out = append(out, composioAppScope{Toolkit: slug, Mode: mode, Tools: a.Tools})
	}
	return out
}

// composioResolvedApp is one granted app after its Composio MCP server has been
// provisioned, carrying everything the DB transaction needs.
type composioResolvedApp struct {
	toolkit   string
	mode      string
	serverRow string // workspace_mcp_servers.name ("composio-<agentID>-<toolkit>")
	display   string
	endpoint  string
	config    sql.NullString // see composioToolsConfig; NULL unless custom
	kept      bool           // the agent's current grant, read again in the write
}

// keep takes over the agent's current custom grant of this app as it is stored.
// False when there is none or it acts as another Composio user.
func (a *composioResolvedApp) keep(current []composioAgentBinding, userID string) bool {
	for _, b := range current {
		if b.Toolkit == a.toolkit && b.Mode == "custom" && b.UserID == userID && !b.Suspended {
			a.display, a.endpoint, a.config = b.display, b.Endpoint, b.config
			return true
		}
	}
	return false
}

// BindAgent grants an agent PER-APP, tool-scoped access to a Composio user's
// connected apps. For each granted app it provisions (find-or-create) a Composio
// MCP server scoped to THAT app's auth config with an allowed_tools set matching
// the requested mode (full → all tools, read → the app's read-ish tools, custom →
// the picked tools), then persists the workspace_mcp_servers + agent_mcp_bindings
// rows the runtime resolver reads. Apps the agent previously had but that aren't
// in this request are removed (de-selection). OWNER/ADMIN only.
func (h *ComposioHandler) BindAgent(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "manage") {
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	if wsID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace context required")
		return
	}
	agentID := r.PathValue("agentId")
	if agentID == "" {
		writeProblem(w, r, http.StatusBadRequest, "agent id required")
		return
	}

	var req composioBindRequest
	if err := readJSON(r, &req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	req.UserID = strings.TrimSpace(req.UserID)
	if req.UserID == "" {
		writeProblem(w, r, http.StatusBadRequest, "user_id is required")
		return
	}
	if req.misplacedApp() {
		writeProblem(w, r, http.StatusBadRequest, "toolkit, mode and tools belong inside apps[] (update the Crewship CLI if it sent this)")
		return
	}

	for _, app := range req.Apps {
		if app.namesNoTools() {
			writeProblem(w, r, http.StatusBadRequest, fmt.Sprintf("the tool list of %s is empty: set the app to Off or leave it out of apps to take it away, or pick at least one tool", strings.TrimSpace(app.Toolkit)))
			return
		}
	}

	ctx := r.Context()

	// Validate the agent belongs to this workspace before any external call /
	// write — a foreign agent id must 404, not provision a Composio server.
	var exists string
	if err := h.db.QueryRowContext(ctx,
		`SELECT id FROM agents WHERE id = ? AND workspace_id = ?`, agentID, wsID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, r, http.StatusNotFound, "agent not found")
			return
		}
		internalError(w, r, h.logger, "composio: lookup agent", err)
		return
	}

	if req.emptySelection() {
		changed, err := h.removeAgentApps(ctx, wsID, agentID, "", req.Expected)
		if err != nil {
			internalError(w, r, h.logger, "composio: remove agent apps", err)
			return
		}
		if changed != nil {
			writeJSON(w, http.StatusConflict, composioChangedElsewhere(changed))
			return
		}
		writeJSON(w, http.StatusOK, composioBindResponse{AgentID: agentID, UserID: req.UserID, Apps: []composioBindAppResult{}})
		return
	}

	// Granting an app reaches Composio; taking apps away, above, does not.
	key, initial, err := h.workspaceKey(ctx, wsID)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, msgComposioKeyUnreadable)
		return
	}
	if key == "" {
		writeProblem(w, r, http.StatusBadRequest, msgComposioNotConfigured)
		return
	}
	if _, err := composioCopyID(ctx, h.db, wsID); err != nil {
		h.writeComposioError(w, r, err)
		return
	}
	client := composio.NewClient(key, h.baseURL)

	// Known already to be out of date: refused before anything is created at
	// Composio. What decides is the same comparison inside the write below.
	current, err := composioAgentBindings(ctx, h.db, wsID, agentID)
	if err != nil {
		internalError(w, r, h.logger, "composio: read current apps", err)
		return
	}
	if req.Expected != nil && !composioSameApps(*req.Expected, current) {
		writeJSON(w, http.StatusConflict, composioChangedElsewhere(current))
		return
	}

	// Auth-config catalog, indexed by toolkit slug. Used to resolve each app's
	// auth_config_id (creating a managed config on the fly when missing) and, for
	// the implicit "all apps" case, to enumerate the connected apps.
	authConfigs, err := client.ListAuthConfigs(ctx)
	if err != nil {
		h.composioGatewayError(w, r, "list auth configs", err)
		return
	}
	acBySlug := map[string]string{}
	for _, ac := range authConfigs {
		slug := strings.ToLower(ac.Toolkit.Slug)
		if slug != "" {
			if _, dup := acBySlug[slug]; !dup {
				acBySlug[slug] = ac.ID
			}
		}
	}

	apps := normalizeComposioApps(req, acBySlug)
	if len(apps) == 0 {
		writeProblem(w, r, http.StatusBadRequest, "no apps to bind (connect an app first)")
		return
	}

	// Per-app: resolve auth config + allowed_tools, then find-or-create a
	// scoped Composio MCP server. All external calls happen BEFORE the DB tx so a
	// Composio error never leaves a half-written binding.
	resolved := make([]composioResolvedApp, 0, len(apps))
	for _, app := range apps {
		// "custom" with tools left out keeps the list this agent already has. The
		// list is stored only at Composio, so a client carrying an app over cannot
		// repeat it; for an app the agent does not hold so it stays an error below.
		if app.Mode == "custom" && app.Tools == nil {
			kept := composioResolvedApp{toolkit: app.Toolkit, mode: "custom", serverRow: "composio-" + agentID + "-" + app.Toolkit, kept: true}
			if kept.keep(current, req.UserID) {
				resolved = append(resolved, kept)
				continue
			}
		}
		authID := acBySlug[app.Toolkit]
		if authID == "" {
			id, cerr := client.CreateManagedAuthConfig(ctx, app.Toolkit, app.Toolkit+"-crewship")
			if cerr != nil {
				h.composioGatewayError(w, r, "create auth config", cerr, "toolkit", app.Toolkit)
				return
			}
			authID = id
			acBySlug[app.Toolkit] = id
		}

		var allowedTools []string
		switch app.Mode {
		case "full":
			allowedTools = nil // empty ⇒ Composio exposes every tool
		case "read":
			tools, terr := client.ListAllTools(ctx, app.Toolkit)
			if terr != nil {
				h.composioGatewayError(w, r, "list all tools", terr, "toolkit", app.Toolkit)
				return
			}
			for _, t := range tools {
				if isReadTool(t.Slug) {
					allowedTools = append(allowedTools, t.Slug)
				}
			}
			if len(allowedTools) == 0 {
				writeProblem(w, r, http.StatusBadRequest, "no tools selected for "+app.Toolkit)
				return
			}
		case "custom":
			tools, terr := client.ListAllTools(ctx, app.Toolkit)
			if terr != nil {
				h.composioGatewayError(w, r, "list all tools", terr, "toolkit", app.Toolkit)
				return
			}
			real := make(map[string]string, len(tools))
			for _, t := range tools {
				real[strings.ToUpper(t.Slug)] = t.Slug
			}
			seen := map[string]struct{}{}
			for _, want := range app.Tools {
				canon, valid := real[strings.ToUpper(strings.TrimSpace(want))]
				if !valid {
					continue // reject bogus slugs rather than over-granting
				}
				if _, dup := seen[canon]; dup {
					continue
				}
				seen[canon] = struct{}{}
				allowedTools = append(allowedTools, canon)
			}
			if len(allowedTools) == 0 {
				writeProblem(w, r, http.StatusBadRequest, "no tools selected for "+app.Toolkit)
				return
			}
		default:
			writeProblem(w, r, http.StatusBadRequest, "invalid mode for "+app.Toolkit+" (use full|read|custom)")
			return
		}

		// One Composio MCP server per (workspace, app, scope), name-shaped to
		// Composio's 30-char limit. Find-or-create by name (a list error is
		// non-fatal — fall through to create).
		scopeTag := composioScopeTag(allowedTools)
		mcpName := composioServerName(wsID, app.Toolkit, scopeTag)
		var composioServerID string
		if servers, lerr := client.ListMCPServers(ctx, mcpName); lerr != nil {
			h.logger.Warn("composio: list mcp servers", "error", lerr)
		} else {
			for _, s := range servers {
				if s.Name == mcpName && s.ID != "" {
					composioServerID = s.ID
					break
				}
			}
		}
		if composioServerID == "" {
			id, _, cerr := client.CreateMCPServer(ctx, mcpName, []string{authID}, allowedTools)
			if cerr != nil {
				h.composioGatewayError(w, r, "create mcp server", cerr)
				return
			}
			composioServerID = id
		}
		if composioServerID == "" {
			h.logger.Error("composio: mcp server returned empty id")
			writeProblem(w, r, http.StatusBadGateway, "Composio returned an MCP server without an id — retry, and check the server log if it persists")
			return
		}

		// Per-user transport URL — NOT the canonical mcp_url (it 307-redirects
		// to a path the sidecar's MCP client won't follow).
		endpoint := client.MCPUserURL(composioServerID, req.UserID)
		var config sql.NullString
		if app.Mode == "custom" {
			config = composioToolsConfig(endpoint, allowedTools)
		}
		resolved = append(resolved, composioResolvedApp{
			toolkit:   app.Toolkit,
			mode:      app.Mode,
			serverRow: "composio-" + agentID + "-" + app.Toolkit,
			display:   "Composio: " + app.Toolkit + " · " + composioModeLabel(app.Mode, len(allowedTools)),
			endpoint:  endpoint,
			config:    config,
		})
	}

	enc, err := encryption.Encrypt(key)
	if err != nil {
		internalError(w, r, h.logger, "composio: encrypt managed key", err)
		return
	}
	var createdBy any
	if u := UserFromContext(ctx); u != nil {
		createdBy = u.ID
	}
	now := time.Now().UTC().Format(time.RFC3339)

	// One transaction across all apps: the managed credential (once) + a
	// workspace_mcp_servers row and agent_mcp_bindings row per app, then a sweep
	// that removes the agent's other (de-selected) composio rows.
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		internalError(w, r, h.logger, "composio: begin bind tx", err)
		return
	}
	defer tx.Rollback()

	if err := initial.check(ctx, tx, wsID); err != nil {
		h.writeComposioError(w, r, err)
		return
	}

	// (0) What the agent holds now, read under the write lock: the set the caller
	// started from is compared with it, and a kept grant is taken from it.
	if current, err = composioAgentBindings(ctx, tx, wsID, agentID); err != nil {
		internalError(w, r, h.logger, "composio: read current apps", err)
		return
	}
	stale := req.Expected != nil && !composioSameApps(*req.Expected, current)
	for i := range resolved {
		if resolved[i].kept && !resolved[i].keep(current, req.UserID) {
			stale = true
		}
	}
	if stale {
		tx.Rollback()
		writeJSON(w, http.StatusConflict, composioChangedElsewhere(current))
		return
	}

	credID, err := saveComposioCopy(ctx, tx, wsID, enc, createdBy, now)
	if err != nil {
		h.writeComposioError(w, r, err)
		return
	}

	// (2)+(3) Per app: workspace_mcp_servers row (upsert) then its agent binding.
	//
	// These rows are workspace-scoped only because that is where the table
	// lives; each one is named "composio-<agentID>-<toolkit>" and carries ONE
	// agent's connected account. default_access is pinned to 'bound-only' so
	// that stays true: before #2072 the privacy was a side effect of the row
	// having a binding at all, which meant any change to how bindings were
	// counted could hand one agent's Gmail to every other agent in the
	// workspace.
	grantedNames := make([]string, 0, len(resolved))
	for _, ra := range resolved {
		serverID := generateCUID()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint, config_json, icon, enabled, default_access, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'streamable-http', ?, ?, 'composio', 1, 'bound-only', ?, ?)
			ON CONFLICT(workspace_id, name) DO UPDATE SET
				display_name   = excluded.display_name,
				transport      = excluded.transport,
				endpoint       = excluded.endpoint,
				config_json    = excluded.config_json,
				icon           = excluded.icon,
				enabled        = 1,
				default_access = 'bound-only',
				deleted_at     = NULL,
				updated_at     = excluded.updated_at`,
			serverID, wsID, ra.serverRow, ra.display, ra.endpoint, ra.config, now, now); err != nil {
			internalError(w, r, h.logger, "composio: upsert mcp server row", err)
			return
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT id FROM workspace_mcp_servers WHERE workspace_id = ? AND name = ?`, wsID, ra.serverRow).Scan(&serverID); err != nil {
			internalError(w, r, h.logger, "composio: read mcp server id", err)
			return
		}
		bindingID := generateCUID()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, cred_type, cred_header, enabled, created_at, credential_approved_by)
			VALUES (?, ?, ?, 'workspace', ?, 'api_key', 'x-api-key', 1, ?, ?)
			ON CONFLICT(agent_id, mcp_server_id, mcp_server_scope) DO UPDATE SET
				credential_id = excluded.credential_id,
				cred_type     = excluded.cred_type,
				cred_header   = excluded.cred_header,
				enabled       = 1,
				credential_approved_by = excluded.credential_approved_by`,
			// The route is roleManage: the binding is an OWNER/ADMIN's
			// approval of the managed key for this server (mcp_binding_authz.go).
			bindingID, agentID, serverID, credID, now, createdBy); err != nil {
			internalError(w, r, h.logger, "composio: upsert agent binding", err)
			return
		}
		grantedNames = append(grantedNames, ra.serverRow)
	}

	// (4) De-selection sweep: remove the agent's OTHER composio rows + bindings
	// (per-app names "composio-<agentID>-<…>" plus the legacy single-row name
	// "composio-<agentID>"), excluding the granted set. Delete bindings before
	// server rows so the polymorphic-FK trigger stays satisfied. A switched-off
	// app gives no access and stays listed until it is connected again or taken
	// away; an empty selection takes everything away.
	staleArgs := []any{wsID, "composio-" + agentID, "composio-" + agentID + "-%"}
	notIn := ""
	if len(grantedNames) > 0 {
		ph := make([]string, len(grantedNames))
		for i, n := range grantedNames {
			ph[i] = "?"
			staleArgs = append(staleArgs, n)
		}
		notIn = " AND name NOT IN (" + strings.Join(ph, ",") + ")" +
			` AND NOT (name LIKE 'composio-' || ? || '-%' AND EXISTS (SELECT 1 FROM agent_mcp_bindings b
				WHERE b.mcp_server_id = workspace_mcp_servers.id AND b.agent_id = ? AND COALESCE(b.credential_id, '') = ''))`
		staleArgs = append(staleArgs, agentID, agentID)
	}
	staleIDs, err := composioServerIDs(ctx, tx,
		`SELECT id FROM workspace_mcp_servers WHERE workspace_id = ? AND icon = 'composio' AND (name = ? OR name LIKE ?)`+notIn, staleArgs...)
	if err != nil {
		internalError(w, r, h.logger, "composio: read stale servers", err)
		return
	}
	for _, id := range staleIDs {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM agent_mcp_bindings WHERE agent_id = ? AND mcp_server_id = ?`, agentID, id); err != nil {
			internalError(w, r, h.logger, "composio: delete stale binding", err)
			return
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM workspace_mcp_servers WHERE id = ? AND workspace_id = ?`, id, wsID); err != nil {
			internalError(w, r, h.logger, "composio: delete stale server", err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		internalError(w, r, h.logger, "composio: commit bind", err)
		return
	}

	respApps := make([]composioBindAppResult, 0, len(resolved))
	for _, ra := range resolved {
		respApps = append(respApps, composioBindAppResult{Toolkit: ra.toolkit, Mode: ra.mode, Endpoint: ra.endpoint})
	}
	writeJSON(w, http.StatusOK, composioBindResponse{
		AgentID: agentID,
		UserID:  req.UserID,
		Apps:    respApps,
	})
}

// UnbindAgent removes an agent's Composio access. With ?toolkit=<slug> it removes
// just that one app's row + binding; without it, it removes ALL of the agent's
// composio rows + bindings. Hard-deletes (bindings first, then server rows, to
// respect the polymorphic-FK trigger). OWNER/ADMIN only.
//
// DELETE /api/v1/integrations/composio/agents/{agentId}/bind[?toolkit=...]
func (h *ComposioHandler) UnbindAgent(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "manage") {
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	if wsID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace context required")
		return
	}
	agentID := r.PathValue("agentId")
	if agentID == "" {
		writeProblem(w, r, http.StatusBadRequest, "agent id required")
		return
	}
	toolkit := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("toolkit")))
	if _, err := h.removeAgentApps(r.Context(), wsID, agentID, toolkit, nil); err != nil {
		internalError(w, r, h.logger, "composio: remove agent apps", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// removeAgentApps deletes the agent's Composio rows and bindings: one app's when
// toolkit is set, else all. With expected it first compares what the agent holds.
// If that differs it removes nothing and returns what the agent holds, never nil.
func (h *ComposioHandler) removeAgentApps(ctx context.Context, wsID, agentID, toolkit string, expected *[]composioExpectedApp) (changed []composioAgentBinding, err error) {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin unbind tx: %w", err)
	}
	defer tx.Rollback()

	if expected != nil {
		current, err := composioAgentBindings(ctx, tx, wsID, agentID)
		if err != nil {
			return nil, fmt.Errorf("read current apps: %w", err)
		}
		if !composioSameApps(*expected, current) {
			return current, nil
		}
	}

	// Resolve the agent's composio server rows (scoped to this workspace so we
	// never touch another workspace's rows). With a toolkit filter, match only
	// that app's row; otherwise every composio row for the agent (per-app names
	// plus the legacy single-row name).
	query := `SELECT id FROM workspace_mcp_servers WHERE workspace_id = ? AND icon = 'composio' AND (name = ? OR name LIKE ?)`
	args := []any{wsID, "composio-" + agentID, "composio-" + agentID + "-%"}
	if toolkit != "" {
		query = `SELECT id FROM workspace_mcp_servers WHERE workspace_id = ? AND icon = 'composio' AND name = ?`
		args = []any{wsID, "composio-" + agentID + "-" + toolkit}
	}
	serverIDs, err := composioServerIDs(ctx, tx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read unbind servers: %w", err)
	}

	for _, id := range serverIDs {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM agent_mcp_bindings WHERE agent_id = ? AND mcp_server_id = ? AND mcp_server_scope = 'workspace'`,
			agentID, id); err != nil {
			return nil, fmt.Errorf("delete agent binding: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM workspace_mcp_servers WHERE id = ? AND workspace_id = ?`, id, wsID); err != nil {
			return nil, fmt.Errorf("delete mcp server: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit unbind: %w", err)
	}
	return nil, nil
}

// composioServerIDs reads the server rows a removal is about to delete, in the
// transaction that deletes them. It answers with all of them or an error: a
// list cut short would leave access behind and still look like success.
func composioServerIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) (ids []string, err error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); err == nil && cerr != nil {
			ids, err = nil, cerr
		}
	}()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// composioAgentBinding is one Composio app binding on an agent.
type composioAgentBinding struct {
	Toolkit  string `json:"toolkit"`
	Mode     string `json:"mode"`
	UserID   string `json:"user_id"`
	Endpoint string `json:"endpoint"`
	// ToolsHash identifies the tool list of a custom grant (composio.ToolsHash);
	// the list itself is stored only at Composio. Absent when it is not known: a
	// grant from before the hash was kept, or one edited past this API.
	ToolsHash string `json:"tools_hash,omitempty"`
	// Suspended: the agent cannot use the app until a manager connects it again
	// with the workspace's own key.
	Suspended bool `json:"suspended,omitempty"`

	display string
	config  sql.NullString
}

// composioExpectedApp is one app of the set a bind request started from.
type composioExpectedApp struct {
	Toolkit string `json:"toolkit"`
	Mode    string `json:"mode"`
	UserID  string `json:"user_id"`
	// ToolsHash as the bindings listing gave it; nil = the tool list of a custom
	// grant is not compared.
	ToolsHash *string `json:"tools_hash"`
	Suspended *bool   `json:"suspended"`
}

// composioSameApps reports whether the agent holds exactly the expected apps.
func composioSameApps(expected []composioExpectedApp, current []composioAgentBinding) bool {
	if len(expected) != len(current) {
		return false
	}
	held := make(map[string]composioAgentBinding, len(current))
	for _, b := range current {
		held[b.Toolkit] = b
	}
	for _, e := range expected {
		toolkit := strings.ToLower(strings.TrimSpace(e.Toolkit))
		b, ok := held[toolkit]
		if !ok || b.Mode != e.Mode || b.UserID != e.UserID ||
			(e.Suspended != nil && *e.Suspended != b.Suspended) || (e.ToolsHash != nil && *e.ToolsHash != b.ToolsHash) {
			return false
		}
		delete(held, toolkit)
	}
	return true
}

// composioChangedElsewhere is the body of the 409 for a set that differs.
func composioChangedElsewhere(current []composioAgentBinding) map[string]any {
	return map[string]any{
		"error":   "This agent's apps were changed elsewhere. Nothing was saved.",
		"code":    "changed_elsewhere",
		"current": map[string]any{"apps": current},
	}
}

// composioToolsRecord is what config_json of a custom grant's row holds. The
// runtime does not read it. The endpoint it was written with makes it void once
// the row is pointed at another server.
type composioToolsRecord struct {
	Endpoint  string `json:"endpoint"`
	ToolsHash string `json:"tools_hash"`
}

func composioToolsConfig(endpoint string, tools []string) sql.NullString {
	raw, err := json.Marshal(composioToolsRecord{Endpoint: endpoint, ToolsHash: composio.ToolsHash(tools)})
	return sql.NullString{String: string(raw), Valid: err == nil}
}

func composioToolsHashFromConfig(config, endpoint string) string {
	var rec composioToolsRecord
	if json.Unmarshal([]byte(config), &rec) != nil || rec.Endpoint != endpoint {
		return ""
	}
	return rec.ToolsHash
}

// composioAgentBindings reads the agent's Composio apps: all of them or an error.
//
// Composio-managed servers carry icon 'composio' and per-app names
// 'composio-<agentID>-<toolkit>' (legacy: 'composio-<agentID>').
func composioAgentBindings(ctx context.Context, q sqlQuerier, wsID, agentID string) ([]composioAgentBinding, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT ws.endpoint, ws.name, ws.display_name, ws.config_json,
		       COALESCE(b.credential_id, '') = '' OR COALESCE(b.enabled, 1) = 0 OR COALESCE(ws.enabled, 1) = 0
		FROM agent_mcp_bindings b
		JOIN workspace_mcp_servers ws ON ws.id = b.mcp_server_id
		WHERE b.agent_id = ? AND b.mcp_server_scope = 'workspace'
		  AND ws.workspace_id = ? AND ws.deleted_at IS NULL AND ws.icon = 'composio'
		ORDER BY ws.name`, agentID, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	bindings := []composioAgentBinding{}
	for rows.Next() {
		var endpoint, display sql.NullString
		var name string
		var b composioAgentBinding
		if err := rows.Scan(&endpoint, &name, &display, &b.config, &b.Suspended); err != nil {
			return nil, err
		}
		if toolkit, ok := strings.CutPrefix(name, "composio-"+agentID+"-"); ok {
			b.Toolkit = toolkit
		}
		b.display = display.String
		b.Mode = composioModeFromDisplay(b.display)
		b.Endpoint = endpoint.String
		b.UserID = composioUserIDFromEndpoint(b.Endpoint)
		if b.Mode == "custom" {
			b.ToolsHash = composioToolsHashFromConfig(b.config.String, b.Endpoint)
		}
		bindings = append(bindings, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return bindings, nil
}

type composioListBindingsResponse struct {
	AgentID  string                 `json:"agent_id"`
	Bindings []composioAgentBinding `json:"bindings"`
}

// ListAgentBindings returns the agent's per-app Composio bindings: the toolkit
// (parsed from the server-row name), the scope mode (parsed from the display
// name), the user_id (from the endpoint), and the endpoint. Read-gated.
//
// GET /api/v1/integrations/composio/agents/{agentId}/bind
func (h *ComposioHandler) ListAgentBindings(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "read") {
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	agentID := r.PathValue("agentId")
	if wsID == "" || agentID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace context and agent id required")
		return
	}

	bindings, err := composioAgentBindings(r.Context(), h.db, wsID, agentID)
	if err != nil {
		internalError(w, r, h.logger, "composio: list agent bindings", err)
		return
	}
	writeJSON(w, http.StatusOK, composioListBindingsResponse{AgentID: agentID, Bindings: bindings})
}

// ── Connected-account management — /accounts/{accountId}/{revoke,refresh} ────
//
// Lifecycle operations on an existing Composio connected account. Unlike the
// inventory (read) view, these mutate provider-side state, so they're all
// manage-gated. The account id is the Composio nanoid surfaced by the inventory
// endpoint; each handler proxies one Composio call and returns 204 on success.

// RevokeAccount de-authorizes a connected account at the provider (its
// credentials are invalidated upstream; the account must be re-connected to be
// usable again). OWNER/ADMIN only.
//
// POST /api/v1/integrations/composio/accounts/{accountId}/revoke
func (h *ComposioHandler) RevokeAccount(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "manage") {
		return
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	if client == nil {
		writeProblem(w, r, http.StatusBadRequest, msgComposioNotConfigured)
		return
	}
	accountID := strings.TrimSpace(r.PathValue("accountId"))
	if accountID == "" {
		writeProblem(w, r, http.StatusBadRequest, "account id required")
		return
	}
	if err := client.RevokeConnectedAccount(r.Context(), accountID); err != nil {
		h.composioGatewayError(w, r, "revoke connected account", err, "account", accountID)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RefreshAccount refreshes a connected account's credentials (e.g. exchanging a
// refresh token for a new access token). OWNER/ADMIN only.
//
// POST /api/v1/integrations/composio/accounts/{accountId}/refresh
func (h *ComposioHandler) RefreshAccount(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "manage") {
		return
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	if client == nil {
		writeProblem(w, r, http.StatusBadRequest, msgComposioNotConfigured)
		return
	}
	accountID := strings.TrimSpace(r.PathValue("accountId"))
	if accountID == "" {
		writeProblem(w, r, http.StatusBadRequest, "account id required")
		return
	}
	if err := client.RefreshConnectedAccount(r.Context(), accountID); err != nil {
		h.composioGatewayError(w, r, "refresh connected account", err, "account", accountID)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DeleteAccount permanently removes a connected account at the provider.
// OWNER/ADMIN only.
//
// DELETE /api/v1/integrations/composio/accounts/{accountId}
func (h *ComposioHandler) DeleteAccount(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "manage") {
		return
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	if client == nil {
		writeProblem(w, r, http.StatusBadRequest, msgComposioNotConfigured)
		return
	}
	accountID := strings.TrimSpace(r.PathValue("accountId"))
	if accountID == "" {
		writeProblem(w, r, http.StatusBadRequest, "account id required")
		return
	}
	if err := client.DeleteConnectedAccount(r.Context(), accountID); err != nil {
		h.composioGatewayError(w, r, "delete connected account", err, "account", accountID)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Settings (API key) — /api/v1/integrations/composio/settings ──────────────

type composioSettingsResponse struct {
	Configured bool   `json:"configured"`
	Source     string `json:"source"` // "workspace" | "none"
	Label      string `json:"label,omitempty"`
	// Reconnect: apps connected before are switched off. They work again once a
	// manager saves the workspace's own key and connects them again.
	Reconnect bool `json:"reconnect,omitempty"`
	// ReconnectApps names them, for OWNER/ADMIN.
	ReconnectApps []composioReconnectApp `json:"reconnect_apps,omitempty"`
	// SuspendedKey: a key is stored that is not known to be the workspace's own.
	// It is not used; saving a key replaces it and removing the key deletes it.
	SuspendedKey bool `json:"suspended_key,omitempty"`
}

type composioReconnectApp struct {
	AgentID   string `json:"agent_id"`
	AgentName string `json:"agent_name"`
	AgentSlug string `json:"agent_slug"`
	// Toolkit is empty for an old connection to every app at once.
	Toolkit string `json:"toolkit"`
	Mode    string `json:"mode"`
}

// composioReconnectApps lists the workspace's switched-off apps.
func composioReconnectApps(ctx context.Context, q sqlQuerier, wsID string) ([]composioReconnectApp, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT a.id, a.name, a.slug, s.name, COALESCE(s.display_name, '')
		  FROM agent_mcp_bindings b
		  JOIN agents a ON a.id = b.agent_id AND a.deleted_at IS NULL
		  JOIN workspace_mcp_servers s ON s.id = b.mcp_server_id
		 WHERE a.workspace_id = ?1 AND s.workspace_id = ?1 AND s.icon = 'composio' AND s.deleted_at IS NULL
		   AND b.mcp_server_scope = 'workspace' AND s.name LIKE 'composio-%' AND COALESCE(b.credential_id, '') = ''
		 ORDER BY a.name, s.name`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var apps []composioReconnectApp
	for rows.Next() {
		var app composioReconnectApp
		var server, display string
		if err := rows.Scan(&app.AgentID, &app.AgentName, &app.AgentSlug, &server, &display); err != nil {
			return nil, err
		}
		app.Toolkit, _ = strings.CutPrefix(server, "composio-"+app.AgentID+"-")
		if app.Toolkit == server {
			app.Toolkit = ""
		}
		app.Mode = composioModeFromDisplay(display)
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

// settingsState reports the saved key without ever returning it. A key that
// cannot be read still counts as saved: every use of it says what to do.
func (h *ComposioHandler) settingsState(r *http.Request) (composioSettingsResponse, error) {
	resp := composioSettingsResponse{Source: "none"}
	wsID := WorkspaceIDFromContext(r.Context())
	if wsID == "" {
		return resp, nil
	}
	// A saved key that cannot be read is still configured: every other route
	// says what is wrong with it.
	if key, _, err := h.workspaceKey(r.Context(), wsID); key != "" || err != nil {
		resp.Configured, resp.Source = true, "workspace"
		if err := h.db.QueryRowContext(r.Context(), `SELECT label FROM composio_settings WHERE workspace_id = ?`, wsID).Scan(&resp.Label); err != nil {
			return resp, err
		}
	}
	if !resp.Configured {
		if err := h.db.QueryRowContext(r.Context(),
			`SELECT EXISTS (SELECT 1 FROM composio_settings WHERE workspace_id = ? AND encrypted_api_key <> '')`, wsID).Scan(&resp.SuspendedKey); err != nil {
			return resp, err
		}
	}
	apps, err := composioReconnectApps(r.Context(), h.db, wsID)
	if err != nil {
		return resp, err
	}
	resp.Reconnect = len(apps) > 0 || resp.SuspendedKey
	if canRole(RoleFromContext(r.Context()), "manage") {
		resp.ReconnectApps = apps
	}
	return resp, nil
}

// GetSettings reports whether/how Composio is configured for the workspace.
func (h *ComposioHandler) GetSettings(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "read") {
		return
	}
	h.writeSettingsState(w, r)
}

func (h *ComposioHandler) writeSettingsState(w http.ResponseWriter, r *http.Request) {
	state, err := h.settingsState(r)
	if err != nil {
		internalError(w, r, h.logger, "composio: read settings", err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

// UpsertSettings validates an API key against Composio, then stores it
// encrypted for the workspace. OWNER/ADMIN only.
func (h *ComposioHandler) UpsertSettings(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "manage") {
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	if wsID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace context required")
		return
	}
	// base_url is intentionally NOT accepted from the API: letting a client pin
	// the Composio host would point the key-bearing client at an arbitrary/
	// internal target (SSRF). Only the server env COMPOSIO_BASE_URL may override
	// the default host; the stored base_url column is always written empty.
	var req struct {
		APIKey string `json:"api_key"`
		Label  string `json:"label"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	req.APIKey = strings.TrimSpace(req.APIKey)
	if req.APIKey == "" {
		writeProblem(w, r, http.StatusBadRequest, "api_key is required")
		return
	}

	if h.serverKey != "" && req.APIKey == h.serverKey {
		writeProblem(w, r, http.StatusBadRequest, msgComposioServerKey)
		return
	}

	previous, initial, err := h.workspaceKey(r.Context(), wsID)
	// An unreadable key may still be replaced if the row was read successfully.
	if err != nil && initial.encrypted == "" {
		h.writeComposioError(w, r, err)
		return
	}

	if _, err := composioCopyID(r.Context(), h.db, wsID); err != nil {
		h.writeComposioError(w, r, err)
		return
	}
	// Validate against Composio before persisting — a cheap authed call that
	// fails fast on a bad key/project (the UI surfaces this inline). The probe
	// uses the server-controlled base URL only (never a client-supplied one).
	probe := composio.NewClient(req.APIKey, h.baseURL)
	if _, err := probe.ListToolkits(r.Context(), "", "", 1); err != nil {
		h.logger.Warn("composio: api key validation failed", "error", err)
		// Only an actual auth rejection from Composio means the KEY is bad
		// (400). Anything else — Composio outage, network failure — must not
		// masquerade as a key problem: surface it as a classified 502.
		var ae *composio.APIError
		if errors.As(err, &ae) && (ae.StatusCode == http.StatusUnauthorized || ae.StatusCode == http.StatusForbidden) {
			writeProblem(w, r, http.StatusBadRequest, "Composio rejected this API key (check the key and project)")
			return
		}
		writeProblem(w, r, http.StatusBadGateway, composioUpstreamDetail("validate api key", err))
		return
	}

	enc, err := encryption.Encrypt(req.APIKey)
	if err != nil {
		internalError(w, r, h.logger, "composio: encrypt api key", err)
		return
	}

	var createdBy any
	if u := UserFromContext(r.Context()); u != nil {
		createdBy = u.ID
	}
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		h.writeComposioError(w, r, err)
		return
	}
	defer tx.Rollback()
	if err := initial.check(r.Context(), tx, wsID); err != nil {
		h.writeComposioError(w, r, err)
		return
	}
	if _, err := composioCopyID(r.Context(), tx, wsID); err != nil {
		h.writeComposioError(w, r, err)
		return
	}
	if previous != req.APIKey {
		if err := disconnectComposio(r.Context(), tx, wsID, now); err != nil {
			h.writeComposioError(w, r, err)
			return
		}
	}
	_, err = tx.ExecContext(r.Context(), `
		INSERT INTO composio_settings (workspace_id, encrypted_api_key, base_url, label, created_by, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(workspace_id) DO UPDATE SET
			encrypted_api_key = excluded.encrypted_api_key,
			base_url          = excluded.base_url,
			label             = excluded.label,
			updated_at        = excluded.updated_at`,
		wsID, enc, "", req.Label, createdBy, now, now)
	if err != nil {
		internalError(w, r, h.logger, "composio: upsert settings", err)
		return
	}

	if err := tx.Commit(); err != nil {
		h.writeComposioError(w, r, err)
		return
	}
	h.writeSettingsState(w, r)
}

// Disconnect in the settings transaction so a new key never inherits the
// previous project's app grants. Keep suspended apps visible for reconnection.
func disconnectComposio(ctx context.Context, tx *sql.Tx, wsID, now string) error {
	const servers = "SELECT id FROM workspace_mcp_servers WHERE workspace_id=? AND icon='composio' AND name LIKE 'composio-%'"
	for _, query := range []string{
		`UPDATE agent_mcp_bindings SET enabled=0, credential_id=NULL, credential_approved_by=NULL
		 WHERE mcp_server_scope='workspace' AND mcp_server_id IN (` + servers + `)`,
		`UPDATE workspace_mcp_servers SET enabled=0 WHERE id IN (` + servers + `)`,
	} {
		if _, err := tx.ExecContext(ctx, query, wsID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE credentials SET status='REVOKED', deleted_at=?1, updated_at=?1
		 WHERE workspace_id=?2 AND deleted_at IS NULL AND id=(
			 SELECT managed_credential_id FROM composio_settings WHERE workspace_id=?2)`, now, wsID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE composio_settings SET managed_credential_id=NULL,
		 default_user_id=NULL, default_mcp_server_id=NULL WHERE workspace_id=?`, wsID)
	return err
}

// DeleteSettings removes the workspace's saved key. OWNER/ADMIN only.
func (h *ComposioHandler) DeleteSettings(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "manage") {
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	if wsID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace context required")
		return
	}
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		h.writeComposioError(w, r, err)
		return
	}
	defer tx.Rollback()
	if err := disconnectComposio(r.Context(), tx, wsID, time.Now().UTC().Format(time.RFC3339)); err != nil {
		h.writeComposioError(w, r, err)
		return
	}
	if _, err := tx.ExecContext(r.Context(),
		`DELETE FROM composio_settings WHERE workspace_id = ?`, wsID); err != nil {
		internalError(w, r, h.logger, "composio: delete settings", err)
		return
	}
	if err := tx.Commit(); err != nil {
		h.writeComposioError(w, r, err)
		return
	}
	h.writeSettingsState(w, r)
}

// ── Default connector — /api/v1/integrations/composio/default ────────────────
//
// When COMPOSIO_DEFAULT_CONNECTOR is ON, every agent without an explicit
// per-agent Composio binding gets a workspace-wide DEFAULT Composio MCP server
// granting full access to all connected apps (the runtime injection lives in
// resolveAgentMCPServers). These two endpoints are the operator surface that
// provisions / inspects that default; the provisioning itself is
// ensureDefaultComposioServer below.

// composioDefaultError carries an HTTP status alongside the message so the PUT
// handler can map operator-actionable failures (no/multiple users) to 400 and
// genuine upstream/DB failures to 502/500 without string-matching.
type composioDefaultError struct {
	status int
	msg    string
}

func (e *composioDefaultError) Error() string { return e.msg }

// composioDefaultServerName builds the workspace-wide default Composio MCP
// server name: `crewship-<ws8>-default` (≤30 chars — 9 + 8 + 8 = 25).
func composioDefaultServerName(wsID string) string {
	wsShort := wsID
	if len(wsShort) > 8 {
		wsShort = wsShort[len(wsShort)-8:]
	}
	return "crewship-" + wsShort + "-default"
}

// ensureDefaultComposioServer provisions (find-or-create) the workspace's
// default Composio MCP server — full access to EVERY connected app — and
// persists default_user_id + default_mcp_server_id on composio_settings, plus
// the shared composio-managed-key credential the resolver attaches at runtime.
//
// requestedUser, when non-empty, sets/overrides the default user_id; empty
// reuses the stored default, else derives it from the connected accounts
// (exactly one user → use it; zero/multiple → an operator-actionable error).
//
// Idempotent: re-running refreshes the server's auth-config set so apps the
// workspace has connected since show up in the default without leaking a new
// Composio server. All Composio API calls happen here (NOT in the hot-path
// resolver).
func (h *ComposioHandler) ensureDefaultComposioServer(r *http.Request, wsID, requestedUser string) (userID, serverID string, err error) {
	key, initial, err := h.workspaceKey(r.Context(), wsID)
	if err != nil {
		return "", "", &composioDefaultError{status: http.StatusInternalServerError, msg: msgComposioKeyUnreadable}
	}
	if key == "" {
		return "", "", &composioDefaultError{status: http.StatusBadRequest, msg: msgComposioNotConfigured}
	}
	ctx := r.Context()
	if _, err := composioCopyID(ctx, h.db, wsID); err != nil {
		return "", "", err
	}
	client := composio.NewClient(key, h.baseURL)

	// (1) Resolve the default user_id: explicit override → stored default →
	// auto-derive from the single connected user.
	userID = strings.TrimSpace(requestedUser)
	if userID == "" {
		userID = strings.TrimSpace(initial.defaultUser.String)
	}
	if userID == "" {
		accounts, lerr := client.ListConnectedAccounts(ctx)
		if lerr != nil {
			h.logger.Error("composio: list connected accounts", "error", lerr)
			return "", "", &composioDefaultError{status: http.StatusBadGateway, msg: composioUpstreamDetail("list connected accounts", lerr)}
		}
		users := groupByUser(accounts)
		switch len(users) {
		case 0:
			return "", "", &composioDefaultError{status: http.StatusBadRequest, msg: "no Composio accounts connected; connect an account first"}
		case 1:
			userID = users[0].UserID
		default:
			return "", "", &composioDefaultError{status: http.StatusBadRequest, msg: "multiple Composio users connected; set one with `crewship integration composio default set <user_id>`"}
		}
	}

	// (2) Collect ALL the workspace's auth config ids → full app coverage.
	authConfigs, lerr := client.ListAuthConfigs(ctx)
	if lerr != nil {
		h.logger.Error("composio: list auth configs", "error", lerr)
		return "", "", &composioDefaultError{status: http.StatusBadGateway, msg: composioUpstreamDetail("list auth configs", lerr)}
	}
	authIDs := make([]string, 0, len(authConfigs))
	seen := map[string]struct{}{}
	for _, ac := range authConfigs {
		if ac.ID == "" {
			continue
		}
		if _, dup := seen[ac.ID]; dup {
			continue
		}
		seen[ac.ID] = struct{}{}
		authIDs = append(authIDs, ac.ID)
	}
	if len(authIDs) == 0 {
		return "", "", &composioDefaultError{status: http.StatusBadRequest, msg: "no connected apps; connect an app first"}
	}

	// (3) Find-or-create the default Composio MCP server with EMPTY
	// allowed_tools (= all tools of all auth configs). On a found server,
	// refresh its auth set so newly connected apps appear (best-effort).
	name := composioDefaultServerName(wsID)
	if servers, sErr := client.ListMCPServers(ctx, name); sErr != nil {
		h.logger.Warn("composio: list mcp servers", "error", sErr)
	} else {
		for _, s := range servers {
			if s.Name == name && s.ID != "" {
				serverID = s.ID
				break
			}
		}
	}
	if serverID == "" {
		id, _, cErr := client.CreateMCPServer(ctx, name, authIDs, nil)
		if cErr != nil {
			h.logger.Error("composio: create default mcp server", "error", cErr)
			return "", "", &composioDefaultError{status: http.StatusBadGateway, msg: composioUpstreamDetail("create default mcp server", cErr)}
		}
		serverID = id
	} else if uErr := client.UpdateMCPServer(ctx, serverID, authIDs, nil); uErr != nil {
		// Non-fatal: the server still works with its prior auth set; a new
		// app just won't appear until the next successful reconcile.
		h.logger.Warn("composio: refresh default mcp server auth set", "error", uErr)
	}
	if serverID == "" {
		h.logger.Error("composio: default mcp server returned empty id")
		return "", "", &composioDefaultError{status: http.StatusBadGateway, msg: "Composio returned an MCP server without an id — retry, and check the server log if it persists"}
	}

	// (4)+(5) Persist the managed key credential + the default columns in one
	// transaction so the resolver always sees a consistent (key, server) pair.
	enc, eErr := encryption.Encrypt(key)
	if eErr != nil {
		h.logger.Error("composio: encrypt managed key", "error", eErr)
		return "", "", &composioDefaultError{status: http.StatusInternalServerError, msg: "Internal server error"}
	}
	var createdBy any
	if u := UserFromContext(ctx); u != nil {
		createdBy = u.ID
	}
	now := time.Now().UTC().Format(time.RFC3339)

	tx, txErr := h.db.BeginTx(ctx, nil)
	if txErr != nil {
		h.logger.Error("composio: begin default tx", "error", txErr)
		return "", "", &composioDefaultError{status: http.StatusInternalServerError, msg: "Internal server error"}
	}
	defer tx.Rollback()

	if err := initial.check(ctx, tx, wsID); err != nil {
		return "", "", err
	}
	if _, err := saveComposioCopy(ctx, tx, wsID, enc, createdBy, now); err != nil {
		return "", "", err
	}

	res, exErr := tx.ExecContext(ctx, `
		UPDATE composio_settings SET default_user_id = ?, default_mcp_server_id = ?, updated_at = ?
		 WHERE workspace_id = ? AND label IS NOT NULL AND encrypted_api_key <> ''`, userID, serverID, now, wsID)
	if exErr != nil {
		h.logger.Error("composio: save default settings", "error", exErr)
		return "", "", &composioDefaultError{status: http.StatusInternalServerError, msg: "Internal server error"}
	}
	if n, nErr := res.RowsAffected(); nErr != nil || n == 0 {
		return "", "", &composioDefaultError{status: http.StatusConflict, msg: "This workspace's Composio key was removed meanwhile. Nothing was saved."}
	}

	if cErr := tx.Commit(); cErr != nil {
		h.logger.Error("composio: commit default", "error", cErr)
		return "", "", &composioDefaultError{status: http.StatusInternalServerError, msg: "Internal server error"}
	}
	return userID, serverID, nil
}

type composioDefaultResponse struct {
	EnabledFlag        bool   `json:"enabled_flag"`
	DefaultUserID      string `json:"default_user_id"`
	DefaultMCPServerID string `json:"default_mcp_server_id"`
	ConnectedUserCount int    `json:"connected_user_count"`
}

// GetDefault reports the default-connector state: whether the
// COMPOSIO_DEFAULT_CONNECTOR flag is armed, the configured default user/server,
// and how many Composio users have connected accounts. Read-gated.
//
// GET /api/v1/integrations/composio/default
func (h *ComposioHandler) GetDefault(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "read") {
		return
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	resp := composioDefaultResponse{EnabledFlag: h.defaultConnector}

	if wsID != "" {
		var u, s sql.NullString
		err := h.db.QueryRowContext(r.Context(),
			`SELECT default_user_id, default_mcp_server_id FROM composio_settings WHERE workspace_id = ?`, wsID).Scan(&u, &s)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			h.logger.Warn("composio: read default settings", "error", err)
		}
		resp.DefaultUserID = u.String
		resp.DefaultMCPServerID = s.String
	}

	// connected_user_count is a live count from Composio; absent a configured
	// provider it's simply 0 (the dashboard renders the connect empty-state).
	if client != nil {
		if accounts, err := client.ListConnectedAccounts(r.Context()); err != nil {
			h.logger.Warn("composio: list connected accounts", "error", err)
		} else {
			resp.ConnectedUserCount = len(groupByUser(accounts))
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// SetDefault provisions (or re-points) the workspace default Composio
// connector. Body {user_id?}: when given it sets/overrides the default user;
// when omitted the user is auto-derived from the single connected user.
// OWNER/ADMIN only.
//
// PUT /api/v1/integrations/composio/default
func (h *ComposioHandler) SetDefault(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "manage") {
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	if wsID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace context required")
		return
	}
	// Body is optional (PUT with no body = auto-derive). Tolerate an empty body.
	var req struct {
		UserID string `json:"user_id"`
	}
	if r.Body != nil {
		_ = readJSON(r, &req)
	}

	userID, serverID, err := h.ensureDefaultComposioServer(r, wsID, strings.TrimSpace(req.UserID))
	if err != nil {
		var de *composioDefaultError
		if errors.As(err, &de) {
			writeProblem(w, r, de.status, de.msg)
			return
		}
		internalError(w, r, h.logger, "composio: ensure default server", err)
		return
	}

	resp := composioDefaultResponse{
		EnabledFlag:        h.defaultConnector,
		DefaultUserID:      userID,
		DefaultMCPServerID: serverID,
	}
	client, ok := h.clientFor(w, r)
	if !ok {
		return
	}
	if client != nil {
		if accounts, lerr := client.ListConnectedAccounts(r.Context()); lerr == nil {
			resp.ConnectedUserCount = len(groupByUser(accounts))
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// groupByUser folds connected accounts into per-user buckets, sorted by
// user_id for deterministic output (stable UI ordering + testable).
func groupByUser(accounts []composio.ConnectedAccount) []composioUserInventory {
	byUser := make(map[string][]composio.ConnectedAccount)
	for _, a := range accounts {
		byUser[a.UserID] = append(byUser[a.UserID], a)
	}
	users := make([]composioUserInventory, 0, len(byUser))
	for uid, accts := range byUser {
		users = append(users, composioUserInventory{UserID: uid, ConnectedAccounts: accts})
	}
	sort.Slice(users, func(i, j int) bool { return users[i].UserID < users[j].UserID })
	return users
}
