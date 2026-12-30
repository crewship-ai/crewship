package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/manifest/crewfile"
	"github.com/crewship-ai/crewship/internal/manifest/kinds"
	"github.com/crewship-ai/crewship/internal/skills"
)

// APIClient is the contract internal/manifest needs from an HTTP
// client. Defined as an interface so tests can swap in a fake
// without spinning up a real server. Each mutating/read method
// takes a ctx so manifest apply/export can be cancelled (Ctrl-C
// from the CLI, deadline from CI) without leaving in-flight
// requests dangling. Use NewClientFromCLI to adapt a *cli.Client
// into this shape.
type APIClient interface {
	Get(ctx context.Context, path string) (*http.Response, error)
	Post(ctx context.Context, path string, body any) (*http.Response, error)
	Patch(ctx context.Context, path string, body any) (*http.Response, error)
	// Put exists for endpoints that model their write as a full replacement
	// rather than a merge — the Composio settings row is the first.
	Put(ctx context.Context, path string, body any) (*http.Response, error)
	Delete(ctx context.Context, path string) (*http.Response, error)
	GetWorkspaceID() string
}

// cliAdapter wraps a *cli.Client so it satisfies APIClient with
// per-call ctx. The underlying cli.Client takes ctx via
// WithContext (binds to a copy); we call that on every operation
// so the bound ctx is exactly the caller's, never an older one
// that happened to be the construction-time default.
type cliAdapter struct{ inner *cli.Client }

func (a *cliAdapter) Get(ctx context.Context, path string) (*http.Response, error) {
	return a.inner.WithContext(ctx).Get(path)
}
func (a *cliAdapter) Post(ctx context.Context, path string, body any) (*http.Response, error) {
	return a.inner.WithContext(ctx).Post(path, body)
}
func (a *cliAdapter) Patch(ctx context.Context, path string, body any) (*http.Response, error) {
	return a.inner.WithContext(ctx).Patch(path, body)
}
func (a *cliAdapter) Put(ctx context.Context, path string, body any) (*http.Response, error) {
	return a.inner.WithContext(ctx).Put(path, body)
}
func (a *cliAdapter) Delete(ctx context.Context, path string) (*http.Response, error) {
	return a.inner.WithContext(ctx).Delete(path)
}
func (a *cliAdapter) GetWorkspaceID() string { return a.inner.GetWorkspaceID() }

// PutBytes issues a raw-body PUT (application/octet-stream) — the standard
// Do path JSON-encodes bodies, which is wrong for file uploads. Built via
// NewRequest so workspace injection AND the issue #571 token-host guard run
// here too (mirrors cmd/crewship putBytes).
func (a *cliAdapter) PutBytes(ctx context.Context, path string, body []byte) (*http.Response, error) {
	req, err := a.inner.NewRequest(ctx, http.MethodPut, path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	return a.inner.HTTPClient.Do(req)
}

// rawPutter is the optional capability an APIClient can implement to
// support raw-body uploads (crew file delivery). Kept out of APIClient so
// existing fakes/tests stay source-compatible; Client.SaveCrewFile fails
// loudly when the capability is missing rather than silently no-op'ing.
type rawPutter interface {
	PutBytes(ctx context.Context, path string, body []byte) (*http.Response, error)
}

// NewClientFromCLI is the production constructor: wraps a
// *cli.Client (which the CLI builds via newAPIClient) in a ctx-
// aware adapter and returns a manifest.Client ready to use.
func NewClientFromCLI(c *cli.Client) *Client {
	return NewClient(&cliAdapter{inner: c})
}

// Client wraps APIClient with manifest-specific operations. Each
// method maps to a single REST call against the existing Crewship
// API — no bulk endpoints, no manifest-aware server logic. The
// design choice mirrors `kubectl apply`: the server stays dumb and
// every action is a regular resource mutation, so RBAC, audit, and
// WebSocket fanout work the same as for an interactive user.
//
// The Client also memoises list endpoints between calls because the
// plan and apply phases each look up "does X exist?" for every
// resource — without a cache, a workspace bundle with 10 crews and
// 30 credentials issues 50+ identical list-credentials requests.
// Cache entries are flushed by the *Reset family of methods that
// mutating operations call after they alter the underlying state.
type Client struct {
	api APIClient

	crewsCache   []CrewResponse
	crewsLoaded  bool
	credsCache   []CredentialResponse
	credsLoaded  bool
	skillsCache  []SkillResponse
	skillsLoaded bool
	agentsByCrew map[string][]AgentResponse
	mcpsByCrew   map[string][]MCPServerResponse
}

// NewClient returns a Client bound to api. If api is a *cli.Client
// the workspace_id query-param injection runs automatically; tests
// can pass a stub APIClient that returns whatever they like.
func NewClient(api APIClient) *Client {
	return &Client{
		api:          api,
		agentsByCrew: map[string][]AgentResponse{},
		mcpsByCrew:   map[string][]MCPServerResponse{},
	}
}

// invalidateCrews drops the cached crew list — called after every
// crew create/update/delete so the next lookup re-fetches.
func (c *Client) invalidateCrews()               { c.crewsLoaded = false; c.crewsCache = nil }
func (c *Client) invalidateCreds()               { c.credsLoaded = false; c.credsCache = nil }
func (c *Client) invalidateSkills()              { c.skillsLoaded = false; c.skillsCache = nil }
func (c *Client) invalidateAgents(crewID string) { delete(c.agentsByCrew, crewID) }
func (c *Client) invalidateMCPs(crewID string)   { delete(c.mcpsByCrew, crewID) }

// ---------- crews ----------

type CrewResponse struct {
	// Missing acknowledgements must be distinguishable from explicit false.
	AllowCodexOuterSandbox *bool `json:"allow_codex_outer_sandbox"`

	ID                    string                 `json:"id"`
	WorkspaceID           string                 `json:"workspace_id"`
	Name                  string                 `json:"name"`
	Slug                  string                 `json:"slug"`
	Description           *string                `json:"description"`
	Color                 *string                `json:"color"`
	Icon                  *string                `json:"icon"`
	ContainerMemoryMB     *int                   `json:"container_memory_mb"`
	ContainerCPUs         *float64               `json:"container_cpus"`
	ContainerTTLHours     *int                   `json:"container_ttl_hours"`
	NetworkMode           *string                `json:"network_mode"`
	AllowedDomains        []string               `json:"allowed_domains"`
	AllowPrivateEndpoints *bool                  `json:"allow_private_endpoints"`
	RuntimeImage          *string                `json:"runtime_image"`
	DevcontainerConfig    *string                `json:"devcontainer_config"`
	MiseConfig            *string                `json:"mise_config"`
	Environment           *kinds.CrewEnvironment `json:"environment"`
	ServicesJSON          *string                `json:"services_json"`
	MCPConfigJSON         *string                `json:"mcp_config_json"`
}

// ListCrews returns every crew in the workspace, caching the result
// between calls. The cache is invalidated by any mutation method on
// this Client.
func (c *Client) ListCrews(ctx context.Context) ([]CrewResponse, error) {
	if c.crewsLoaded {
		return c.crewsCache, nil
	}
	body, err := c.fetchBody(ctx, "/api/v1/crews")
	if err != nil {
		return nil, fmt.Errorf("list crews: %w", err)
	}
	var crews []CrewResponse
	if len(body) > 0 {
		if err := json.Unmarshal(body, &crews); err != nil {
			return nil, fmt.Errorf("decode crews: %w", err)
		}
	}
	c.crewsCache = crews
	c.crewsLoaded = true
	return crews, nil
}

// FindCrewBySlug returns the crew with the given slug, or nil if it
// doesn't exist. Errors are returned for network/server failures
// only — a 404 from the API maps to (nil, nil).
func (c *Client) FindCrewBySlug(ctx context.Context, slug string) (*CrewResponse, error) {
	crews, err := c.ListCrews(ctx)
	if err != nil {
		return nil, err
	}
	for i := range crews {
		if crews[i].Slug == slug {
			return &crews[i], nil
		}
	}
	return nil, nil
}

func (c *Client) CreateCrew(ctx context.Context, body map[string]any) (*CrewResponse, error) {
	resp, err := c.api.Post(ctx, "/api/v1/crews", body)
	if err != nil {
		return nil, fmt.Errorf("create crew: %w", err)
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var crew CrewResponse
	if err := decodeJSON(resp.Body, &crew); err != nil {
		return nil, fmt.Errorf("decode crew: %w", err)
	}
	c.invalidateCrews()
	return &crew, nil
}

func (c *Client) UpdateCrew(ctx context.Context, crewID string, body map[string]any) (*CrewResponse, error) {
	resp, err := c.api.Patch(ctx, "/api/v1/crews/"+crewID, body)
	if err != nil {
		return nil, fmt.Errorf("update crew: %w", err)
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var crew CrewResponse
	if err := decodeJSON(resp.Body, &crew); err != nil {
		return nil, fmt.Errorf("decode crew: %w", err)
	}
	c.invalidateCrews()
	if want, ok := body["allow_codex_outer_sandbox"].(bool); ok && (crew.AllowCodexOuterSandbox == nil || *crew.AllowCodexOuterSandbox != want) {
		return nil, fmt.Errorf("server did not acknowledge Codex outer-isolation consent for crew %s", crewID)
	}
	return &crew, nil
}

func (c *Client) DeleteCrew(ctx context.Context, crewID string) error {
	resp, err := c.api.Delete(ctx, "/api/v1/crews/"+crewID)
	if err != nil {
		return fmt.Errorf("delete crew: %w", err)
	}
	resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return err
	}
	c.invalidateCrews()
	c.invalidateAgents(crewID)
	c.invalidateMCPs(crewID)
	return nil
}

// ---------- agents ----------

type AgentResponse struct {
	ID          string  `json:"id"`
	WorkspaceID string  `json:"workspace_id"`
	CrewID      *string `json:"crew_id"`
	Name        string  `json:"name"`
	Slug        string  `json:"slug"`
	AgentRole   string  `json:"agent_role"`
	CLIAdapter  string  `json:"cli_adapter"`
	// Deprecated: PR-Z Z.3 — manifest agents.prompt → DB system_prompt is
	// being superseded by PERSONA.md (PR-E). Manifest schemas will gain
	// a `persona:` field then; legacy `prompt:` keeps working until the
	// post-PR-E drop migration.
	SystemPrompt   *string `json:"system_prompt"`
	LLMProvider    *string `json:"llm_provider"`
	LLMModel       *string `json:"llm_model"`
	ToolProfile    string  `json:"tool_profile"`
	TimeoutSeconds int     `json:"timeout_seconds"`
	MemoryEnabled  bool    `json:"memory_enabled"`
	RoleTitle      *string `json:"role_title"`
	Description    *string `json:"description"`
	LeadMode       *string `json:"lead_mode"`
	// SuggestedPrompts is agents.suggested_prompts — newline-separated,
	// already normalised by the server on write. NULL (nil here) and ""
	// both mean "not configured"; deref collapses the two.
	SuggestedPrompts *string `json:"suggested_prompts"`
	// AskForms is the canonical JSON questionnaire document stored on the
	// agent. nil and empty both mean not configured.
	AskForms      *string `json:"ask_forms"`
	MCPConfigJSON *string `json:"mcp_config_json"`
}

// FindLeadAgentByCrew returns the LEAD-role agent of a crew, or
// (nil, nil) when the crew has agents but none with agent_role=LEAD.
// Returns an error only on transport failure. Used by the
// AUTO_MANAGED credential dispatch to pin attribution to whichever
// agent owns the crew's sidecar provisioning.
//
// Convention assumption: a crew that declares any agents has at most
// one LEAD; manifest validation enforces uniqueness. Multiple LEAD
// rows would surface here as "first match wins" (sort order from the
// API), and the validator catches the conflict upstream so this
// helper doesn't have to.
func (c *Client) FindLeadAgentByCrew(ctx context.Context, crewID string) (*AgentResponse, error) {
	agents, err := c.ListAgentsByCrew(ctx, crewID)
	if err != nil {
		return nil, err
	}
	for i := range agents {
		if agents[i].AgentRole == "LEAD" {
			return &agents[i], nil
		}
	}
	return nil, nil
}

func (c *Client) ListAgentsByCrew(ctx context.Context, crewID string) ([]AgentResponse, error) {
	if cached, ok := c.agentsByCrew[crewID]; ok {
		return cached, nil
	}
	body, err := c.fetchBody(ctx, "/api/v1/agents?crew_id="+crewID)
	if err != nil {
		return nil, err
	}
	var agents []AgentResponse
	if len(body) > 0 {
		if err := json.Unmarshal(body, &agents); err != nil {
			return nil, fmt.Errorf("decode agents: %w", err)
		}
	}
	c.agentsByCrew[crewID] = agents
	return agents, nil
}

func (c *Client) CreateAgent(ctx context.Context, body map[string]any) (*AgentResponse, error) {
	resp, err := c.api.Post(ctx, "/api/v1/agents", body)
	if err != nil {
		return nil, fmt.Errorf("create agent: %w", err)
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var agent AgentResponse
	if err := decodeJSON(resp.Body, &agent); err != nil {
		return nil, err
	}
	if agent.CrewID != nil {
		c.invalidateAgents(*agent.CrewID)
	}
	return &agent, nil
}

func (c *Client) UpdateAgent(ctx context.Context, agentID string, body map[string]any) (*AgentResponse, error) {
	resp, err := c.api.Patch(ctx, "/api/v1/agents/"+agentID, body)
	if err != nil {
		return nil, fmt.Errorf("update agent: %w", err)
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var agent AgentResponse
	if err := decodeJSON(resp.Body, &agent); err != nil {
		return nil, err
	}
	if agent.CrewID != nil {
		c.invalidateAgents(*agent.CrewID)
	}
	return &agent, nil
}

// DeleteAgent removes an agent from the workspace. Used by sync mode
// to drop agents that the manifest no longer declares.
func (c *Client) DeleteAgent(ctx context.Context, agentID, crewID string) error {
	resp, err := c.api.Delete(ctx, "/api/v1/agents/"+agentID)
	if err != nil {
		return fmt.Errorf("delete agent: %w", err)
	}
	resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return err
	}
	c.invalidateAgents(crewID)
	return nil
}

// ---------- skills ----------

type SkillResponse struct {
	ID          string  `json:"id"`
	Slug        string  `json:"slug"`
	Name        string  `json:"name"`
	DisplayName string  `json:"display_name"`
	Description *string `json:"description"`
	Version     *string `json:"version"`
	Created     bool    `json:"created"`
	SkillID     string  `json:"skill_id"` // mirrors import response shape
}

// ImportSkill upserts a skill by slug. Inline content is sent in
// `content`, URL refs in `url`; the server's /skills/import handler
// already supports both shapes. The response indicates whether the
// row was newly created or updated (the API uses different field
// names depending on path — we normalise here).
func (c *Client) ImportSkill(ctx context.Context, body map[string]any) (*SkillResponse, error) {
	wsID := c.api.GetWorkspaceID()
	if wsID == "" {
		return nil, errors.New("workspace_id is required for skill import")
	}
	resp, err := c.api.Post(ctx, "/api/v1/workspaces/"+wsID+"/skills/import", body)
	if err != nil {
		return nil, fmt.Errorf("import skill: %w", err)
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var sr SkillResponse
	if err := decodeJSON(resp.Body, &sr); err != nil {
		return nil, err
	}
	// The import endpoint returns either {id, ...} or
	// {skill_id, ...} depending on caller. Normalise.
	if sr.ID == "" && sr.SkillID != "" {
		sr.ID = sr.SkillID
	}
	c.invalidateSkills()
	return &sr, nil
}

func (c *Client) ListSkills(ctx context.Context) ([]SkillResponse, error) {
	wsID := c.api.GetWorkspaceID()
	body, err := c.fetchBody(ctx, "/api/v1/workspaces/"+wsID+"/skills")
	if err != nil {
		// The workspace-scoped path is what the router registers;
		// /api/v1/skills doesn't exist as of v94 but earlier
		// branches did register both. Fall back so existing
		// downstreams keep working without an API version bump.
		alt, altErr := c.fetchBody(ctx, "/api/v1/skills")
		if altErr != nil {
			return nil, err
		}
		body = alt
	}
	return decodeSkillsList(body)
}

// decodeSkillsList accepts either a flat array or a wrapped
// {skills: [...]} object, the two shapes the API has shipped at
// different points. Bytes are decoded twice (try flat, fall back to
// wrapped) — that's only safe when we hold the raw bytes, hence the
// fetchBody helper instead of streaming the response.
func decodeSkillsList(body []byte) ([]SkillResponse, error) {
	if len(body) == 0 {
		return nil, nil
	}
	var flat []SkillResponse
	if err := json.Unmarshal(body, &flat); err == nil {
		return flat, nil
	}
	var wrapped struct {
		Skills []SkillResponse `json:"skills"`
	}
	if err := json.Unmarshal(body, &wrapped); err == nil {
		return wrapped.Skills, nil
	}
	return nil, fmt.Errorf("decode skills list: unknown shape (first bytes: %q)", firstBytes(body, 80))
}

// StoredSkill finds a skill by slug and reads its row through GET
// /skills/{id}. found is false when no skill has the slug or the list cannot
// be read; stored is nil when the skill exists but its row cannot be read or
// decoded. Callers treat a nil row as "differs", never as "unchanged".
func (c *Client) StoredSkill(ctx context.Context, slug string) (stored *skills.StoredSkill, found bool) {
	all, err := c.ListSkills(ctx)
	if err != nil {
		return nil, false
	}
	id := ""
	for _, s := range all {
		if s.Slug == slug {
			id = s.ID
			break
		}
	}
	if id == "" {
		return nil, false
	}
	body, err := c.fetchBody(ctx, "/api/v1/skills/"+url.PathEscape(id))
	if err != nil {
		return nil, true
	}
	var row skills.StoredSkill
	if err := json.Unmarshal(body, &row); err != nil {
		return nil, true
	}
	return &row, true
}

// AddSkillToAgent attaches a skill to an agent. Idempotent on the
// server: a duplicate POST returns 409, which we swallow because the
// desired state ("skill linked") is achieved either way.
func (c *Client) AddSkillToAgent(ctx context.Context, agentID, skillID string) error {
	resp, err := c.api.Post(ctx, "/api/v1/agents/"+agentID+"/skills", map[string]any{
		"skill_id": skillID,
	})
	if err != nil {
		return fmt.Errorf("add skill to agent: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return nil // already linked
	}
	return cli.CheckError(resp)
}

// RemoveSkillFromAgent unlinks a skill from an agent. Used by sync
// mode to drop agent_skills rows the manifest no longer declares.
func (c *Client) RemoveSkillFromAgent(ctx context.Context, agentID, skillID string) error {
	resp, err := c.api.Delete(ctx, "/api/v1/agents/"+agentID+"/skills/"+skillID)
	if err != nil {
		return fmt.Errorf("remove skill from agent: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil // already gone
	}
	return cli.CheckError(resp)
}

// AgentSkillBinding mirrors what GET /api/v1/agents/{id}/skills
// returns: the agent_skills join row plus the underlying skill
// snapshot. Sync mode reads these to compute the delete-set.
type AgentSkillBinding struct {
	ID      string `json:"id"`
	AgentID string `json:"agent_id"`
	SkillID string `json:"skill_id"`
	Skill   struct {
		Slug string `json:"slug"`
	} `json:"skill"`
}

func (c *Client) ListAgentSkills(ctx context.Context, agentID string) ([]AgentSkillBinding, error) {
	body, err := c.fetchBody(ctx, "/api/v1/agents/"+agentID+"/skills")
	if err != nil {
		return nil, err
	}
	var bindings []AgentSkillBinding
	if len(body) > 0 {
		if err := json.Unmarshal(body, &bindings); err != nil {
			return nil, fmt.Errorf("decode agent skills: %w", err)
		}
	}
	return bindings, nil
}

// AgentCredentialBinding mirrors what GET /api/v1/agents/{id}/credentials
// returns.
type AgentCredentialBinding struct {
	ID           string `json:"id"`
	AgentID      string `json:"agent_id"`
	CredentialID string `json:"credential_id"`
	CredName     string `json:"credential_name"`
	EnvVarName   string `json:"env_var_name"`
	// GrantSource is "explicit" for an agent_credentials row the manifest
	// can create and delete, or "crew" for a credential the agent inherits
	// through its crew's link. Servers that predate the field send nothing;
	// such a row is explicit only if it carries an assignment id.
	GrantSource string `json:"grant_source,omitempty"`
}

// Explicit reports whether this row is an assignment the manifest owns —
// one with an id that DELETE /agents/{id}/credentials/{assignmentId} can
// remove. Inherited rows (crew link, binding) are delivery facts, not
// declarations: planning a delete for one is a no-op that reads as a change,
// and exporting one turns a crew link into a per-agent grant on re-apply.
func (b AgentCredentialBinding) Explicit() bool {
	if b.ID == "" {
		return false
	}
	return b.GrantSource == "" || b.GrantSource == "explicit"
}

func (c *Client) ListAgentCredentials(ctx context.Context, agentID string) ([]AgentCredentialBinding, error) {
	body, err := c.fetchBody(ctx, "/api/v1/agents/"+agentID+"/credentials")
	if err != nil {
		return nil, err
	}
	var bindings []AgentCredentialBinding
	if len(body) > 0 {
		if err := json.Unmarshal(body, &bindings); err != nil {
			return nil, fmt.Errorf("decode agent credentials: %w", err)
		}
	}
	return bindings, nil
}

// RemoveCredentialFromAgent unlinks a credential binding (by the
// agent_credentials row id) from an agent.
func (c *Client) RemoveCredentialFromAgent(ctx context.Context, agentID, assignmentID string) error {
	if assignmentID == "" {
		// An empty id addresses the collection, not a row; the server 404s
		// and the old code reported that as a successful delete.
		return fmt.Errorf("remove credential from agent %s: no assignment id (inherited credentials are removed by unlinking them from the crew or binding)", agentID)
	}
	resp, err := c.api.Delete(ctx, "/api/v1/agents/"+agentID+"/credentials/"+assignmentID)
	if err != nil {
		return fmt.Errorf("remove credential from agent: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return cli.CheckError(resp)
}

// ---------- credentials ----------

type CredentialResponse struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Provider string `json:"provider"`
	Status   string `json:"status"`
	Scope    string `json:"scope"`

	Description  *string `json:"description"`
	AccountLabel *string `json:"account_label"`
	// Attribution (v98) — see internal/api/credentials.go. The
	// manifest dispatch uses ProvisionedForService for cross-crew
	// collision detection: same name + same tag = re-apply, same
	// name + different tag = real conflict.
	CreatedByActorType    *string `json:"created_by_actor_type"`
	CreatedByActorID      *string `json:"created_by_actor_id"`
	ProvisionedForService *string `json:"provisioned_for_service"`
}

// ListCredentials returns every credential in the workspace,
// cached between calls. Handles both flat-array and {credentials:
// [...]} response shapes the API has used at different points.
func (c *Client) ListCredentials(ctx context.Context) ([]CredentialResponse, error) {
	if c.credsLoaded {
		return c.credsCache, nil
	}
	body, err := c.fetchBody(ctx, "/api/v1/credentials")
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		c.credsCache = nil
		c.credsLoaded = true
		return nil, nil
	}
	var flat []CredentialResponse
	if err := json.Unmarshal(body, &flat); err == nil {
		c.credsCache = flat
		c.credsLoaded = true
		return flat, nil
	}
	var wrapped struct {
		Credentials []CredentialResponse `json:"credentials"`
	}
	if err := json.Unmarshal(body, &wrapped); err == nil {
		c.credsCache = wrapped.Credentials
		c.credsLoaded = true
		return wrapped.Credentials, nil
	}
	return nil, fmt.Errorf("decode credentials: unknown shape (first bytes: %q)", firstBytes(body, 80))
}

func (c *Client) FindCredentialByName(ctx context.Context, name string) (*CredentialResponse, error) {
	creds, err := c.ListCredentials(ctx)
	if err != nil {
		return nil, err
	}
	for i := range creds {
		if creds[i].Name == name {
			return &creds[i], nil
		}
	}
	return nil, nil
}

// CreateCredential creates a credential. body must include either
// a real value or "pending": true for a slot. The handler enforces
// the value/pending invariant.
func (c *Client) CreateCredential(ctx context.Context, body map[string]any) (*CredentialResponse, error) {
	resp, err := c.api.Post(ctx, "/api/v1/credentials", body)
	if err != nil {
		return nil, fmt.Errorf("create credential: %w", err)
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var cred CredentialResponse
	if err := decodeJSON(resp.Body, &cred); err != nil {
		return nil, err
	}
	c.invalidateCreds()
	return &cred, nil
}

// LinkCredentialToAgent associates an existing credential with an
// agent under a specific env var name. Idempotent (409 = noop).
func (c *Client) LinkCredentialToAgent(ctx context.Context, agentID, credentialID, envVarName string) error {
	resp, err := c.api.Post(ctx, "/api/v1/agents/"+agentID+"/credentials", map[string]any{
		"credential_id": credentialID,
		"env_var_name":  envVarName,
	})
	if err != nil {
		return fmt.Errorf("link credential to agent: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return nil
	}
	return cli.CheckError(resp)
}

// ---------- MCP servers (crew integrations) ----------

type MCPServerResponse struct {
	ID          string  `json:"id"`
	CrewID      string  `json:"crew_id"`
	Name        string  `json:"name"`
	DisplayName string  `json:"display_name"`
	Transport   string  `json:"transport"`
	Endpoint    *string `json:"endpoint"`
	Command     *string `json:"command"`
	ArgsJSON    *string `json:"args_json"`
	EnvJSON     *string `json:"env_json"`
	Icon        *string `json:"icon"`
	Enabled     bool    `json:"enabled"`
}

func (c *Client) ListCrewIntegrations(ctx context.Context, crewID string) ([]MCPServerResponse, error) {
	body, err := c.fetchBody(ctx, "/api/v1/crews/"+crewID+"/integrations")
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return nil, nil
	}
	var flat []MCPServerResponse
	if err := json.Unmarshal(body, &flat); err == nil {
		return flat, nil
	}
	var wrapped struct {
		Integrations []MCPServerResponse `json:"integrations"`
	}
	if err := json.Unmarshal(body, &wrapped); err == nil {
		return wrapped.Integrations, nil
	}
	return nil, fmt.Errorf("decode crew integrations: unknown shape (first bytes: %q)", firstBytes(body, 80))
}

// fetchBody issues a GET, buffers the body so it can be decoded into
// multiple candidate shapes, and returns the bytes. Centralises the
// 2xx check and body-close discipline. ctx flows through to the
// underlying HTTP request so a cancelled apply/export aborts
// in-flight instead of dangling for the 30 s client timeout.
func (c *Client) fetchBody(ctx context.Context, path string) ([]byte, error) {
	resp, err := c.api.Get(ctx, path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(resp.Body, 10<<20))
}

// fetchSkillContent returns the raw SKILL.md body for a skill by ID.
// Returns "" if the skill doesn't exist or has no content (the row
// can be a metadata-only stub for skills that live in OCI images).
func (c *Client) fetchSkillContent(ctx context.Context, id string) string {
	body, err := c.fetchBody(ctx, "/api/v1/skills/"+id)
	if err != nil || len(body) == 0 {
		return ""
	}
	var detail struct {
		Content *string `json:"content"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return ""
	}
	if detail.Content == nil {
		return ""
	}
	return *detail.Content
}

func firstBytes(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}

func (c *Client) CreateCrewIntegration(ctx context.Context, crewID string, body map[string]any) error {
	resp, err := c.api.Post(ctx, "/api/v1/crews/"+crewID+"/integrations", body)
	if err != nil {
		return fmt.Errorf("create crew integration: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		// Server enforces UNIQUE(crew_id, name); a duplicate name is
		// an authorial mistake (already exists with same shape), not
		// an apply-time failure. Surface as an error so the caller
		// sees the conflict and can decide.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("mcp server already exists on crew: %s", strings.TrimSpace(string(body)))
	}
	if err := cli.CheckError(resp); err != nil {
		return err
	}
	c.invalidateMCPs(crewID)
	return nil
}

// UpdateCrewIntegration patches one MCP server of a crew.
func (c *Client) UpdateCrewIntegration(ctx context.Context, crewID, integrationID string, body map[string]any) error {
	resp, err := c.api.Patch(ctx, "/api/v1/crews/"+crewID+"/integrations/"+integrationID, body)
	if err != nil {
		return fmt.Errorf("update crew integration: %w", err)
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return err
	}
	c.invalidateMCPs(crewID)
	return nil
}

// DeleteCrewIntegration removes an MCP server from a crew. Used by
// sync mode to drop integrations the manifest no longer declares.
func (c *Client) DeleteCrewIntegration(ctx context.Context, crewID, integrationID string) error {
	resp, err := c.api.Delete(ctx, "/api/v1/crews/"+crewID+"/integrations/"+integrationID)
	if err != nil {
		return fmt.Errorf("delete crew integration: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if err := cli.CheckError(resp); err != nil {
		return err
	}
	c.invalidateMCPs(crewID)
	return nil
}

// ---------- internal helpers ----------

func decodeJSON(r io.Reader, v any) error {
	data, err := io.ReadAll(io.LimitReader(r, 10<<20))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, v)
}

// CrewFileContent returns the current bytes of a file in the crew's shared
// tree through GET /crews/{id}/files/download, the endpoint `crewship crew
// files get` uses. ok is false whenever the server does not hand over the
// file (missing, stopped crew, older server, transport error) or it is larger
// than a manifest file may be; callers treat that as "unknown", never as
// "unchanged".
func (c *Client) CrewFileContent(ctx context.Context, crewID, path string) (data []byte, ok bool) {
	resp, err := c.api.Get(ctx, "/api/v1/crews/"+url.PathEscape(crewID)+"/files/download?path="+url.QueryEscape(path))
	if err != nil || resp == nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, crewfile.MaxBytes+1))
	if err != nil || len(data) > crewfile.MaxBytes {
		return nil, false
	}
	return data, true
}

// SaveCrewFile uploads bytes into the crew's shared volume via the same
// PUT /crews/{id}/files/save endpoint `crewship crew files save` uses.
// destPath is the already-normalized "shared/..." path.
func (c *Client) SaveCrewFile(ctx context.Context, crewID, destPath string, data []byte) error {
	rp, ok := c.api.(rawPutter)
	if !ok {
		return fmt.Errorf("crew file upload not supported by this API client (missing raw PUT capability)")
	}
	return crewfile.SaveWithRecycleWait(ctx, func() (int, error) {
		resp, err := rp.PutBytes(ctx,
			"/api/v1/crews/"+url.PathEscape(crewID)+"/files/save?path="+url.QueryEscape(destPath), data)
		if err != nil {
			return 0, err
		}
		status := resp.StatusCode
		msg := serverErrorText(resp.Body)
		resp.Body.Close()
		if status >= 200 && status < 300 {
			return status, nil
		}
		if msg != "" {
			return status, fmt.Errorf("crew file save %s: HTTP %d: %s", destPath, status, msg)
		}
		return status, fmt.Errorf("crew file save %s: HTTP %d", destPath, status)
	})
}

// serverErrorText returns the server's {"error": "..."} message, or the
// first bytes of a plain-text body, so the operator sees why it refused.
func serverErrorText(body io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(body, 4096))
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(raw))
}

// CrewContainerStatus reports whether a crew's runtime container is
// currently running.
//
// Used only to warn at plan time. Deliberately forgiving: any failure —
// no IPC socket, an unreachable crewshipd, a crew that does not exist
// yet — answers (false, false) meaning "could not tell", and the caller
// says nothing rather than warning on a guess. A plan that grew a scary
// line because a status probe timed out would train people to ignore
// the warnings block.
func (c *Client) CrewContainerStatus(ctx context.Context, crewID string) (running bool, known bool) {
	body, err := c.fetchBody(ctx, "/api/v1/crews/"+crewID+"/container-status")
	if err != nil || len(body) == 0 {
		return false, false
	}
	var out struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return false, false
	}
	switch out.Status {
	case "running":
		return true, true
	case "stopped":
		return false, true
	default:
		// creating / error / unknown / not_configured are all "do not
		// claim anything" — the first will be running by apply time, the
		// rest mean this process cannot see a container runtime at all.
		return false, false
	}
}

// workspaceRole returns the caller's role in the workspace, or "" when it
// cannot be read.
func (c *Client) workspaceRole(ctx context.Context) string {
	body, err := c.fetchBody(ctx, "/api/v1/workspaces/"+c.api.GetWorkspaceID())
	if err != nil {
		return ""
	}
	var ws struct {
		Role string `json:"currentUserRole"`
	}
	_ = json.Unmarshal(body, &ws)
	return ws.Role
}
