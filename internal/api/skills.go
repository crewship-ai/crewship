package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/skills"
)

// SkillHandler provides endpoints for listing, importing, and managing agent skills.
type SkillHandler struct {
	db      *sql.DB
	logger  *slog.Logger
	journal journal.Emitter
	// SkipURLValidation disables SSRF checks on import URLs (testing only).
	SkipURLValidation bool
	// TestRoundTripper, when non-nil, is installed on every importer the
	// handler builds. Tests pair this with SkipURLValidation=true to
	// drive Import against an httptest.NewServer via
	// httpsafe.RewriteRoundTripper — the production fetchURL path
	// validates URLs unconditionally so loopback URLs would otherwise
	// be refused. Production wiring never sets this field.
	TestRoundTripper http.RoundTripper
}

// NewSkillHandler creates a SkillHandler with the given database and logger.
func NewSkillHandler(db *sql.DB, logger *slog.Logger) *SkillHandler {
	return &SkillHandler{db: db, logger: logger, journal: noopEmitter{}}
}

// SetJournal wires a journal emitter so skill registry actions land in
// the workspace audit feed. Mirrors the pattern from InternalHandler;
// nil is the harmless no-op so an unwired handler still functions in
// tests and degraded modes.
func (h *SkillHandler) SetJournal(j journal.Emitter) {
	if j == nil {
		h.journal = noopEmitter{}
		return
	}
	h.journal = j
}

type skillResponse struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	Slug               string   `json:"slug"`
	DisplayName        string   `json:"display_name"`
	Description        *string  `json:"description"`
	Version            string   `json:"version"`
	Author             *string  `json:"author"`
	Category           string   `json:"category"`
	Source             string   `json:"source"`
	Icon               *string  `json:"icon"`
	Verification       string   `json:"verification"`
	Downloads          int      `json:"downloads"`
	RatingAvg          *float64 `json:"rating_avg"`
	RatingCount        int      `json:"rating_count"`
	Tags               *string  `json:"tags"`
	Featured           bool     `json:"featured"`
	PricingTier        string   `json:"pricing_tier"`
	ToolCount          *int     `json:"tool_count"`
	Vendor             *string  `json:"vendor"`
	Homepage           *string  `json:"homepage"`
	SPDXLicense        *string  `json:"spdx_license"`
	Runtime            string   `json:"runtime"`
	Maturity           string   `json:"maturity"`
	ScanStatus         string   `json:"scan_status"`
	DescriptionQuality *string  `json:"description_quality"`
	CreatedAt          string   `json:"created_at"`
	UpdatedAt          string   `json:"updated_at"`
	// LifecycleState is the curator sweep's verdict (active, stale,
	// archived, deprecated — internal/skills/lifecycle.go).
	LifecycleState string `json:"lifecycle_state"`
	// Locked is true while a curator holds the skill against autonomous
	// rewrites (#5045); LockedAt is when it was locked.
	Locked   bool    `json:"locked"`
	LockedAt *string `json:"locked_at"`
	// NeedsCredentials is credential_requirements decoded: the env-var
	// names the skill expects an agent to hold. Never null.
	NeedsCredentials []string `json:"needs_credentials"`
	// Usage counts this workspace's skill_invocations only. The skills
	// row's usage_count/error_count are global across workspaces (the
	// catalog is shared), so they are never reported here.
	Usage skillUsage `json:"usage"`
	// InstalledOn lists the agents of the CALLER'S workspace that hold
	// the skill (#3032: it used to list every workspace's agents). Each
	// entry is the agent + crew metadata the card needs for avatars.
	InstalledOn []skillInstalledAgent `json:"installed_on,omitempty"`
}

// skillUsage is a skill's invocation summary inside one workspace.
type skillUsage struct {
	Uses7d     int     `json:"uses_7d"`
	Uses30d    int     `json:"uses_30d"`
	Errors7d   int     `json:"errors_7d"`
	Errors30d  int     `json:"errors_30d"`
	UsesTotal  int     `json:"uses_total"`
	LastUsedAt *string `json:"last_used_at"`
}

// skillDetailResponse is what GET /skills/{skillId} serializes: the list row
// plus the fields only the detail query reads. Package-level so the OpenAPI
// SkillDetail component can be graded against these tags
// (openapi_response_shape_test.go).
type skillDetailResponse struct {
	skillResponse
	Content                *string `json:"content"`
	CredentialRequirements *string `json:"credential_requirements"`
	McpServerCommand       *string `json:"mcp_server_command"`
	McpServerImage         *string `json:"mcp_server_image"`
	McpTransport           *string `json:"mcp_transport"`
	Dependencies           *string `json:"dependencies"`
	License                *string `json:"license"`
	AgentCount             int     `json:"agent_count"`
	SecurityScore          *int    `json:"security_score"`
	AllowedDomains         *string `json:"allowed_domains"`
	Changelog              *string `json:"changelog"`
}

type skillInstalledAgent struct {
	AgentID     string  `json:"agent_id"`
	AgentSlug   string  `json:"agent_slug"`
	AgentName   string  `json:"agent_name"`
	AvatarSeed  *string `json:"avatar_seed"`
	AvatarStyle *string `json:"avatar_style"`
	// AvatarURL is the agent's stored avatar render (#1297) when it has
	// one, else null meaning "generate from the seed". Kept alongside the
	// seed so a skill card shows the same face as the agent's own card.
	AvatarURL       *string `json:"avatar_url"`
	CrewID          *string `json:"crew_id"`
	CrewSlug        *string `json:"crew_slug"`
	CrewName        *string `json:"crew_name"`
	CrewColor       *string `json:"crew_color"`
	CrewIcon        *string `json:"crew_icon"`
	CrewAvatarStyle *string `json:"crew_avatar_style"`
	// MissingCredentials names the skill's credential_requirements this
	// agent is not delivered at run start (same loader the run uses, read
	// only). Empty when it has them all or the skill needs none.
	MissingCredentials []string `json:"missing_credentials"`
}

// List returns all skills, optionally filtered by category, source, or search text.
// GET /api/v1/skills
func (h *SkillHandler) List(w http.ResponseWriter, r *http.Request) {
	category := r.URL.Query().Get("category")
	source := r.URL.Query().Get("source")
	search := r.URL.Query().Get("search")

	vendor := r.URL.Query().Get("vendor")
	maturity := r.URL.Query().Get("maturity")
	runtime := r.URL.Query().Get("runtime")
	// installed_for_agent_id narrows the list to skills assigned to a
	// specific agent (per-agent installed view); installed=1 or the
	// documented installed=true alone returns any skill with at least one agent_skills row in the
	// workspace (workspace-wide installed view).
	installedForAgent := r.URL.Query().Get("installed_for_agent_id")
	installed := r.URL.Query().Get("installed")
	installedFlag := installed == "1" || installed == "true"
	workspaceID := WorkspaceIDFromContext(r.Context())

	query := `SELECT id, name, slug, display_name, description, version, author,
		category, source, icon, verification, downloads, rating_avg, rating_count,
		tags, featured, pricing_tier, tool_count, vendor, homepage, spdx_license,
		runtime, maturity, scan_status, description_quality, created_at, updated_at,
		lifecycle_state, COALESCE(credential_requirements, '[]'), locked, locked_at
		FROM skills s WHERE ` + skills.VisibleSQL
	// Bundled skills plus this workspace's own; never another workspace's.
	args := skills.VisibleArgs(workspaceID)

	// The catalog is global; assignments are not. Both installed filters
	// only count agents of the caller's workspace (#3032).
	switch {
	case installedForAgent != "":
		query += ` AND id IN (SELECT as2.skill_id FROM agent_skills as2 JOIN agents a ON a.id = as2.agent_id
			WHERE as2.agent_id = ? AND as2.enabled = 1 AND a.workspace_id = ?)`
		args = append(args, installedForAgent, workspaceID)
	case installedFlag:
		query += ` AND id IN (SELECT as2.skill_id FROM agent_skills as2 JOIN agents a ON a.id = as2.agent_id
			WHERE as2.enabled = 1 AND a.workspace_id = ?)`
		args = append(args, workspaceID)
	}

	if category != "" {
		query += " AND category = ?"
		args = append(args, category)
	}
	if source != "" {
		query += " AND source = ?"
		args = append(args, source)
	}
	if vendor != "" {
		query += " AND vendor = ?"
		args = append(args, vendor)
	}
	if maturity != "" {
		query += " AND maturity = ?"
		args = append(args, maturity)
	}
	if runtime != "" {
		query += " AND runtime = ?"
		args = append(args, runtime)
	}
	if search != "" {
		query += " AND (name LIKE ? OR display_name LIKE ? OR description LIKE ?)"
		like := "%" + search + "%"
		args = append(args, like, like, like)
	}

	// Bundled-skill maturity (OFFICIAL > CURATED > COMMUNITY > EXPERIMENTAL)
	// surfaces highest-trust skills first; ties broken alphabetically so the
	// listing remains deterministic across reboots.
	query += " ORDER BY CASE maturity WHEN 'OFFICIAL' THEN 0 WHEN 'CURATED' THEN 1 WHEN 'COMMUNITY' THEN 2 ELSE 3 END, name ASC"

	rows, err := h.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		replyInternalError(w, h.logger, "list skills", err)
		return
	}
	defer rows.Close()

	var result []skillResponse
	for rows.Next() {
		var s skillResponse
		var featured int
		var credReqs string
		var lockedFlag int
		if err := rows.Scan(&s.ID, &s.Name, &s.Slug, &s.DisplayName, &s.Description,
			&s.Version, &s.Author, &s.Category, &s.Source, &s.Icon,
			&s.Verification, &s.Downloads, &s.RatingAvg, &s.RatingCount,
			&s.Tags, &featured, &s.PricingTier, &s.ToolCount,
			&s.Vendor, &s.Homepage, &s.SPDXLicense,
			&s.Runtime, &s.Maturity, &s.ScanStatus, &s.DescriptionQuality,
			&s.CreatedAt, &s.UpdatedAt, &s.LifecycleState, &credReqs, &lockedFlag, &s.LockedAt); err != nil {
			replyInternalError(w, h.logger, "scan skill", err)
			return
		}
		s.Featured = featured == 1
		s.Locked = lockedFlag == 1
		s.NeedsCredentials = decodeCredentialRequirements(credReqs)
		// Normalize tags from JSON string
		if s.Tags != nil && strings.TrimSpace(*s.Tags) == "" {
			s.Tags = nil
		}
		result = append(result, s)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (skills)", err)
		return
	}

	if result == nil {
		result = []skillResponse{}
	}

	// Always populate installed_on so the Browse tab can also surface
	// 'already installed somewhere' badges per the user request — a
	// skill the user has on three agents reads very differently from
	// one that's pristine and the card needs to show that. The query
	// is a single IN-clause keyed on the result IDs (one round-trip
	// regardless of result-set size), so the cost is bounded and
	// acceptable on Browse too.
	if err := h.populateInstalledOn(r, result); err != nil {
		h.logger.Warn("populate installed_on", "error", err)
		// Non-fatal — the cards will render without avatars.
	}
	if err := h.populateUsage(r, result); err != nil {
		h.logger.Warn("populate skill usage", "error", err)
		// Non-fatal — the cards read "never used".
	}

	writeJSON(w, http.StatusOK, result)
}

// decodeCredentialRequirements turns the stored JSON array into a non-nil
// slice; anything unparseable reads as "needs nothing", like the prompt
// builder treats it.
func decodeCredentialRequirements(raw string) []string {
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

// populateUsage fills each row's Usage from this workspace's
// skill_invocations in one grouped query. julianday() parses both the
// RFC3339 the observer writes and SQLite's own datetime format.
func (h *SkillHandler) populateUsage(r *http.Request, rows []skillResponse) error {
	if len(rows) == 0 {
		return nil
	}
	idx := make(map[string]int, len(rows))
	for i, sr := range rows {
		idx[sr.ID] = i
	}
	q, err := h.db.QueryContext(r.Context(), `
		SELECT skill_id,
		       COUNT(*),
		       COALESCE(SUM(CASE WHEN julianday(invoked_at) >= julianday('now', '-7 days') THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN julianday(invoked_at) >= julianday('now', '-30 days') THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN exit_code != 0 AND julianday(invoked_at) >= julianday('now', '-7 days') THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN exit_code != 0 AND julianday(invoked_at) >= julianday('now', '-30 days') THEN 1 ELSE 0 END), 0),
		       MAX(invoked_at)
		FROM skill_invocations
		WHERE workspace_id = ?
		GROUP BY skill_id`, WorkspaceIDFromContext(r.Context()))
	if err != nil {
		return err
	}
	defer q.Close()
	for q.Next() {
		var skillID string
		var u skillUsage
		if err := q.Scan(&skillID, &u.UsesTotal, &u.Uses7d, &u.Uses30d, &u.Errors7d, &u.Errors30d, &u.LastUsedAt); err != nil {
			return err
		}
		if i, ok := idx[skillID]; ok {
			rows[i].Usage = u
		}
	}
	return q.Err()
}

// deliveredEnvVars is the set of env-var names an agent receives at run
// start, read through the non-mutating loader (no login refresh).
func deliveredEnvVars(r *http.Request, db *sql.DB, agentID string) (map[string]bool, error) {
	delivered, _, err := loadDeliveredCredentials(r.Context(), db, agentID)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(delivered))
	for _, d := range delivered {
		set[d.EnvVar] = true
		for _, f := range d.Fields {
			set[f.EnvVar] = true
		}
	}
	return set, nil
}

// missingFrom returns the names in needs that have is not true.
func missingFrom(needs []string, has map[string]bool) []string {
	out := []string{}
	for _, n := range needs {
		if !has[n] {
			out = append(out, n)
		}
	}
	return out
}

// populateInstalledOn fans out the agent_skills join into each row's
// InstalledOn array. Single query keyed on the result IDs so the cost
// is one round-trip regardless of result-set size. Order within each
// skill follows agent.name for stable rendering — without an explicit
// sort, the per-row order would shift between requests.
func (h *SkillHandler) populateInstalledOn(r *http.Request, rows []skillResponse) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, 0, len(rows))
	idx := make(map[string]int, len(rows))
	for i, sr := range rows {
		ids = append(ids, sr.ID)
		idx[sr.ID] = i
	}
	placeholders := sqlPlaceholders(len(ids))
	args := toAnySlice(ids)
	q := `
		SELECT as2.skill_id, a.id, a.slug, a.name, a.avatar_seed, a.avatar_style,
		       COALESCE(a.avatar_svg_hash, ''),
		       c.id, c.slug, c.name, c.color, c.icon, c.avatar_style
		FROM agent_skills as2
		JOIN agents a ON a.id = as2.agent_id
		LEFT JOIN crews c ON c.id = a.crew_id
		WHERE as2.enabled = 1 AND a.workspace_id = ? AND as2.skill_id IN (` + placeholders + `)
		ORDER BY a.name`
	args = append([]any{WorkspaceIDFromContext(r.Context())}, args...)
	queryRows, err := h.db.QueryContext(r.Context(), q, args...)
	if err != nil {
		return err
	}
	defer queryRows.Close()
	for queryRows.Next() {
		var skillID string
		var ag skillInstalledAgent
		var avatarSVGHash string
		if err := queryRows.Scan(
			&skillID, &ag.AgentID, &ag.AgentSlug, &ag.AgentName,
			&ag.AvatarSeed, &ag.AvatarStyle,
			&avatarSVGHash,
			&ag.CrewID, &ag.CrewSlug, &ag.CrewName, &ag.CrewColor, &ag.CrewIcon, &ag.CrewAvatarStyle,
		); err != nil {
			return err
		}
		ag.AvatarURL = agentAvatarURL(ag.AgentID, avatarSVGHash, WorkspaceIDFromContext(r.Context()))
		i, ok := idx[skillID]
		if !ok {
			continue
		}
		ag.MissingCredentials = []string{}
		rows[i].InstalledOn = append(rows[i].InstalledOn, ag)
	}
	if err := queryRows.Err(); err != nil {
		return err
	}
	// Give the connection back before the credential lookups below take one:
	// holding both lets a pool's worth of these requests wait on each other.
	queryRows.Close()

	// One credential load per agent, and only for skills that need any.
	envByAgent := map[string]map[string]bool{}
	for i := range rows {
		needs := rows[i].NeedsCredentials
		if len(needs) == 0 {
			continue
		}
		for j := range rows[i].InstalledOn {
			ag := &rows[i].InstalledOn[j]
			has, seen := envByAgent[ag.AgentID]
			if !seen {
				var lerr error
				if has, lerr = deliveredEnvVars(r, h.db, ag.AgentID); lerr != nil {
					h.logger.Warn("skill credential readiness", "agent_id", ag.AgentID, "error", lerr)
				}
				envByAgent[ag.AgentID] = has
			}
			// has == nil means the load failed: report nothing missing
			// rather than a false alarm.
			if has != nil {
				ag.MissingCredentials = missingFrom(needs, has)
			}
		}
	}
	return nil
}

// unownedSkillDetail answers a change to a skill this workspace can see but
// does not own: one an upgrade could not attribute to a single workspace.
const unownedSkillDetail = "this skill is shared by more than one workspace and has no owning workspace, so no workspace can change it"

// Get handles GET /api/v1/skills/{skillId}
func (h *SkillHandler) Get(w http.ResponseWriter, r *http.Request) {
	skillID := r.PathValue("skillId")

	var s skillDetailResponse
	var featured, lockedFlag int
	err := h.db.QueryRowContext(r.Context(), `
		SELECT s.id, s.name, s.slug, s.display_name, s.description, s.version, s.author,
		       s.category, s.source, s.icon, s.verification, s.downloads, s.rating_avg, s.rating_count,
		       s.tags, s.featured, s.pricing_tier, s.tool_count,
		       s.vendor, s.homepage, s.spdx_license,
		       s.runtime, s.maturity, s.scan_status, s.description_quality,
		       s.created_at, s.updated_at, s.lifecycle_state, s.locked, s.locked_at,
		       s.content, s.credential_requirements, s.mcp_server_command, s.mcp_server_image,
		       s.mcp_transport, s.dependencies, s.license,
		       (SELECT COUNT(*) FROM agent_skills as2 JOIN agents a ON a.id = as2.agent_id
		         WHERE as2.skill_id = s.id AND as2.enabled = 1 AND a.workspace_id = ?) as agent_count,
		       s.security_score, s.allowed_domains, s.changelog
		FROM skills s WHERE s.id = ? AND `+skills.VisibleSQL,
		append([]any{WorkspaceIDFromContext(r.Context()), skillID}, skills.VisibleArgs(WorkspaceIDFromContext(r.Context()))...)...).Scan(
		&s.ID, &s.Name, &s.Slug, &s.DisplayName, &s.Description, &s.Version, &s.Author,
		&s.Category, &s.Source, &s.Icon, &s.Verification, &s.Downloads, &s.RatingAvg, &s.RatingCount,
		&s.Tags, &featured, &s.PricingTier, &s.ToolCount,
		&s.Vendor, &s.Homepage, &s.SPDXLicense,
		&s.Runtime, &s.Maturity, &s.ScanStatus, &s.DescriptionQuality,
		&s.CreatedAt, &s.UpdatedAt, &s.LifecycleState, &lockedFlag, &s.LockedAt,
		&s.Content, &s.CredentialRequirements, &s.McpServerCommand, &s.McpServerImage,
		&s.McpTransport, &s.Dependencies, &s.License, &s.AgentCount,
		&s.SecurityScore, &s.AllowedDomains, &s.Changelog,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{
				"type":   "about:blank",
				"title":  "Not Found",
				"status": 404,
				"detail": "Skill not found",
			})
			return
		}
		replyInternalError(w, h.logger, "get skill", err)
		return
	}
	s.Featured = featured == 1
	s.Locked = lockedFlag == 1
	creds := "[]"
	if s.CredentialRequirements != nil {
		creds = *s.CredentialRequirements
	}
	s.NeedsCredentials = decodeCredentialRequirements(creds)

	one := []skillResponse{s.skillResponse}
	if err := h.populateInstalledOn(r, one); err != nil {
		h.logger.Warn("populate installed_on (detail)", "error", err)
	}
	if err := h.populateUsage(r, one); err != nil {
		h.logger.Warn("populate skill usage (detail)", "error", err)
	}
	s.skillResponse = one[0]

	writeJSON(w, http.StatusOK, s)
}

// Import handles POST /api/v1/workspaces/{workspaceId}/skills/import.
// Accepts either a URL or raw SKILL.md content. Requires MANAGER role or above.
func (h *SkillHandler) Import(w http.ResponseWriter, r *http.Request) {
	// RFC 7807 Problem Details error helper
	writeProblem := func(status int, detail string) {
		writeJSON(w, status, map[string]interface{}{
			"type":     "about:blank",
			"title":    http.StatusText(status),
			"status":   status,
			"detail":   detail,
			"instance": r.URL.Path,
		})
	}

	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	wsID := WorkspaceIDFromContext(r.Context())
	if user == nil {
		writeProblem(http.StatusUnauthorized, "Unauthorized")
		return
	}
	allowed, err := roleOrCapability(r.Context(), h.db, wsID, user.ID, role, CapabilitySkillCreate, "create")
	if err != nil {
		h.logger.Error("skill import capability lookup failed", "user_id", user.ID, "workspace_id", wsID, "error", err)
		writeProblem(http.StatusInternalServerError, "Internal server error")
		return
	}
	if !allowed {
		h.logger.Warn("rbac: denied", "user_id", user.ID, "role", role, "action", "skill.create", "resource", "workspace:"+wsID)
		writeProblem(http.StatusForbidden, "Forbidden")
		return
	}

	var req struct {
		URL                string `json:"url"`
		Content            string `json:"content"`
		AllowUnsafeLicense bool   `json:"allow_unsafe_license"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProblem(http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if req.URL == "" && req.Content == "" {
		writeProblem(http.StatusBadRequest, "url or content is required")
		return
	}
	if req.URL != "" && req.Content != "" {
		writeProblem(http.StatusBadRequest, "provide either url or content, not both")
		return
	}

	// SSRF protection: validate URL before fetching
	if req.URL != "" && !h.SkipURLValidation {
		if err := skills.ValidateImportURL(r.Context(), req.URL); err != nil {
			writeProblem(http.StatusBadRequest, err.Error())
			return
		}
	}

	imp := skills.NewImporter(h.db, h.logger)
	imp.MayRewrite = mayRewriteSkill(user.ID, role)
	if h.SkipURLValidation {
		// Flips the entry-level validator AND the dial-time guard.
		// fetchURL still validates the URL string unconditionally
		// (CodeQL go/request-forgery requirement) — so test fixtures
		// also need TestRoundTripper to rewrite loopback URLs to
		// validation-passing synthetic hosts.
		imp.SetSkipURLValidation(true)
	}
	if h.TestRoundTripper != nil {
		imp.SetHTTPClientForTesting(&http.Client{Transport: h.TestRoundTripper})
	}
	result, err := imp.Import(r.Context(), wsID, user.ID, skills.ImportRequest{
		URL:                req.URL,
		Content:            req.Content,
		AllowUnsafeLicense: req.AllowUnsafeLicense,
	})
	if err != nil {
		if refuseLockedSkill(w, r, h.journal, wsID, "", journal.ActorUser, user.ID, "import", err) {
			return
		}
		if errors.Is(err, skills.ErrSkillOwnedElsewhere) {
			writeProblem(http.StatusConflict, err.Error())
			return
		}
		if errors.Is(err, errSkillInUse) {
			writeProblem(http.StatusForbidden, err.Error())
			return
		}
		// Full error captured for ops; sanitised reason returned to the
		// caller so the response can't double as an internal-network
		// mapper. Anything net/http reports — resolved IPs, TLS cert SAN
		// lists, distinguishable connection-refused-vs-timeout — would
		// turn this endpoint into a precise port scanner against the
		// dev-VM's reachable surface.
		h.logger.Info("skill import failed", "error", err, "url", req.URL)
		writeProblem(http.StatusBadRequest, sanitiseSkillImportError(err))
		return
	}

	// Audit trail. allow_unsafe_license is captured as a top-level
	// payload flag so a compliance dashboard can list every override
	// with a single SQL filter on payload->'unsafe_license' rather
	// than parsing nested metadata.
	if _, jerr := h.journal.Emit(r.Context(), journal.Entry{
		WorkspaceID: wsID,
		Type:        journal.EntrySkillImported,
		Severity:    severityForUnsafe(req.AllowUnsafeLicense),
		ActorType:   journal.ActorUser,
		ActorID:     user.ID,
		Summary:     "skill imported: " + result.Slug,
		Payload: map[string]any{
			"skill_id":       result.SkillID,
			"slug":           result.Slug,
			"created":        result.Created,
			"source":         srcOfImport(req),
			"unsafe_license": req.AllowUnsafeLicense,
		},
	}); jerr != nil {
		h.logger.Warn("skill imported journal emit failed", "error", jerr)
	}

	writeJSON(w, http.StatusCreated, result)
}

// sanitiseSkillImportError turns the verbose error returned by the
// importer into a short message that's safe to return in the API
// response. The full error is still useful for ops — call sites should
// log it under slog before using the sanitised form.
//
// The transformation closes F-002: previously the handler echoed the
// raw net/http error verbatim, which leaked the resolved internal IP,
// TLS cert SAN list, and distinguishable connection-refused-vs-timeout
// signals. Combined with the F-001 dial-time guard upstream, the only
// information a caller can extract from a denied import is the
// classification, not the network topology.
func sanitiseSkillImportError(err error) string {
	if err == nil {
		return ""
	}
	// SSRF guard fired — be explicit (helpful for legit callers using
	// e.g. a misconfigured proxy hostname) without leaking the resolved IP.
	if errors.Is(err, skills.ErrSSRFBlocked) {
		return "import blocked: target resolves to a private, loopback, or otherwise restricted address"
	}
	// License-rejection messages are user-actionable (they name the SPDX
	// id detected vs allowed) and don't leak network state. Pass through.
	var licErr *skills.LicenseError
	if errors.As(err, &licErr) {
		return licErr.Error()
	}
	// Generic classification — never echoes the raw upstream error.
	cat := skills.ClassifyFetchError(err)
	if cat == "" {
		return "could not import skill"
	}
	msg := err.Error()
	// Validate-step errors from ValidateImportURL ("only HTTPS URLs are allowed",
	// "localhost URLs are not allowed", "private/internal IP addresses are not
	// allowed", "invalid URL: ...") are crafted by us, not by net/http, and are
	// safe + helpful to pass through.
	if strings.HasPrefix(msg, "only HTTPS URLs") ||
		strings.Contains(msg, "localhost URLs are not allowed") ||
		strings.Contains(msg, "private/internal IP addresses are not allowed") ||
		strings.HasPrefix(msg, "invalid URL:") ||
		strings.HasPrefix(msg, "url is required") {
		return msg
	}
	// Parser errors are user-actionable but not network-revealing — pass through.
	if strings.HasPrefix(msg, "parse skill:") || strings.HasPrefix(msg, "normalize skill URL:") {
		return msg
	}
	return "could not fetch import URL (" + cat + ")"
}

// severityForUnsafe escalates the journal severity when the operator
// bypassed the SPDX gate so the audit feed shows it prominently
// instead of folding into normal info-level imports.
func severityForUnsafe(unsafe bool) journal.Severity {
	if unsafe {
		return journal.SeverityWarn
	}
	return journal.SeverityInfo
}

// srcOfImport names the user-facing path so the journal payload
// disambiguates URL-fetch from pasted-content imports without the
// reader having to decide from the absence of a field.
func srcOfImport(req struct {
	URL                string `json:"url"`
	Content            string `json:"content"`
	AllowUnsafeLicense bool   `json:"allow_unsafe_license"`
}) string {
	if req.URL != "" {
		return "url"
	}
	return "content"
}

// Delete handles DELETE /api/v1/workspaces/{workspaceId}/skills/{skillId}.
// Removes a skill from the workspace registry. Cascades to agent_skills
// via the schema's FK.
//
// BUNDLED skills are protected: the binary re-seeds them on every
// startup, so deleting them is a churn no-op AND lets a malicious
// operator briefly create a window where the official skill row
// vanishes. Refuse the operation and tell the caller why.
//
// Authorisation: OWNER/ADMIN (canRole "manage"), and only for a skill this
// workspace owns. Another workspace's skill is not found; a bundled or
// unowned one is refused. Mirrors `credentials.Delete` for the role level.
func (h *SkillHandler) Delete(w http.ResponseWriter, r *http.Request) {
	writeProblem := func(status int, detail string) {
		writeJSON(w, status, map[string]interface{}{
			"type": "about:blank", "title": http.StatusText(status),
			"status": status, "detail": detail, "instance": r.URL.Path,
		})
	}

	role := RoleFromContext(r.Context())
	if !canRole(role, "manage") {
		writeProblem(http.StatusForbidden, "Forbidden")
		return
	}

	skillID := r.PathValue("skillId")
	if skillID == "" {
		writeProblem(http.StatusBadRequest, "skill_id is required")
		return
	}

	wsID := WorkspaceIDFromContext(r.Context())
	var source, slug string
	var locked int
	var owner sql.NullString
	err := h.db.QueryRowContext(r.Context(),
		"SELECT s.source, s.slug, s.locked, s.workspace_id FROM skills s WHERE s.id = ? AND "+skills.VisibleSQL,
		append([]any{skillID}, skills.VisibleArgs(wsID)...)...).Scan(&source, &slug, &locked, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		writeProblem(http.StatusNotFound, "skill not found")
		return
	}
	if err != nil {
		h.logger.Error("delete skill: lookup", "error", err)
		writeProblem(http.StatusInternalServerError, "Internal server error")
		return
	}
	if source == "BUNDLED" {
		writeProblem(http.StatusForbidden,
			"BUNDLED skills are re-seeded on every server start; refusing to delete. "+
				"If you need to suppress one for a workspace, unassign it from every agent instead.")
		return
	}
	if owner.String != wsID {
		writeProblem(http.StatusForbidden, unownedSkillDetail)
		return
	}

	// A content lock also covers removal: delete followed by a re-import
	// would otherwise rewrite a locked skill.
	if locked == 1 {
		actor, actorID := skillWriteActor(r)
		emitSkillWriteBlocked(r.Context(), h.journal, wsID, "", actor, actorID, slug, "delete")
		writeProblem(http.StatusLocked, (&skills.LockedError{Slug: slug}).Error())
		return
	}

	res, err := h.db.ExecContext(r.Context(), "DELETE FROM skills WHERE id = ? AND workspace_id = ? AND locked = 0", skillID, wsID)
	if err != nil {
		h.logger.Error("delete skill", "error", err, "skill_id", skillID)
		writeProblem(http.StatusInternalServerError, "Internal server error")
		return
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		writeProblem(http.StatusNotFound, "skill not found")
		return
	}

	user := UserFromContext(r.Context())
	var actorID string
	if user != nil {
		actorID = user.ID
	}
	if _, jerr := h.journal.Emit(r.Context(), journal.Entry{
		WorkspaceID: wsID,
		Type:        journal.EntrySkillDeleted,
		Severity:    journal.SeverityNotice,
		ActorType:   journal.ActorUser,
		ActorID:     actorID,
		Summary:     "skill deleted: " + skillID,
		Payload: map[string]any{
			"skill_id": skillID,
		},
	}); jerr != nil {
		h.logger.Warn("skill deleted journal emit failed", "error", jerr)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"deleted":  true,
		"skill_id": skillID,
	})
}

// Archive handles POST /api/v1/workspaces/{workspaceId}/skills/{skillId}/archive:
// the manual side of the keeper's lifecycle sweep. Archived skills are hidden
// from the library and from agent pickers; agents that already hold one keep it.
func (h *SkillHandler) Archive(w http.ResponseWriter, r *http.Request) {
	h.setLifecycle(w, r, skills.LifecycleArchived)
}

// Restore handles POST /api/v1/workspaces/{workspaceId}/skills/{skillId}/restore:
// an archived skill goes back to active. The keeper sweep still judges it by
// use and assignment, so a restored skill nobody holds or calls is stale again
// after 30 days and archived after 90.
func (h *SkillHandler) Restore(w http.ResponseWriter, r *http.Request) {
	h.setLifecycle(w, r, skills.LifecycleActive)
}

func (h *SkillHandler) setLifecycle(w http.ResponseWriter, r *http.Request, next skills.LifecycleState) {
	problem := func(status int, detail string) {
		writeJSON(w, status, map[string]interface{}{
			"type": "about:blank", "title": http.StatusText(status),
			"status": status, "detail": detail, "instance": r.URL.Path,
		})
	}
	if !canRole(RoleFromContext(r.Context()), "manage") {
		problem(http.StatusForbidden, "Forbidden")
		return
	}
	skillID := r.PathValue("skillId")
	wsID := WorkspaceIDFromContext(r.Context())
	var current, source string
	var owner sql.NullString
	err := h.db.QueryRowContext(r.Context(),
		"SELECT s.lifecycle_state, s.source, s.workspace_id FROM skills s WHERE s.id = ? AND "+skills.VisibleSQL,
		append([]any{skillID}, skills.VisibleArgs(wsID)...)...).Scan(&current, &source, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		problem(http.StatusNotFound, "skill not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "skill lifecycle lookup", err)
		return
	}
	if skills.LifecycleState(current) == skills.LifecycleDeprecated {
		problem(http.StatusConflict, "a deprecated skill cannot be archived or restored")
		return
	}
	// The keeper re-seeds BUNDLED skills and every workspace sees them: one
	// workspace may not hide them for the rest.
	if next == skills.LifecycleArchived && source == "BUNDLED" {
		problem(http.StatusForbidden, "BUNDLED skills are shared by every workspace; refusing to archive. Unassign it from the agents instead.")
		return
	}
	if source != "BUNDLED" && owner.String != wsID {
		problem(http.StatusForbidden, unownedSkillDetail)
		return
	}
	// Restore only moves an archived skill; archiving leaves an archived one
	// alone. Anything else is already where the caller wants it.
	moves := (next == skills.LifecycleArchived && skills.LifecycleState(current) != skills.LifecycleArchived) ||
		(next == skills.LifecycleActive && skills.LifecycleState(current) == skills.LifecycleArchived)
	if moves {
		if _, err := h.db.ExecContext(r.Context(),
			`UPDATE skills SET lifecycle_state = ?, updated_at = ? WHERE id = ? AND workspace_id IS ?`,
			string(next), time.Now().UTC().Format(time.RFC3339), skillID, owner); err != nil {
			replyInternalError(w, h.logger, "skill lifecycle update", err)
			return
		}
		entryType, verb := journal.EntrySkillArchived, "archived"
		if next == skills.LifecycleActive {
			entryType, verb = journal.EntrySkillRestored, "restored"
		}
		var actorID string
		if user := UserFromContext(r.Context()); user != nil {
			actorID = user.ID
		}
		if _, jerr := h.journal.Emit(r.Context(), journal.Entry{
			WorkspaceID: wsID,
			Type:        entryType,
			Severity:    journal.SeverityNotice,
			ActorType:   journal.ActorUser,
			ActorID:     actorID,
			Summary:     "skill " + verb + ": " + skillID,
			Payload:     map[string]any{"skill_id": skillID, "from": current, "to": string(next)},
		}); jerr != nil {
			h.logger.Warn("skill lifecycle journal emit failed", "error", jerr)
		}
		current = string(next)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"skill_id":        skillID,
		"lifecycle_state": current,
	})
}
