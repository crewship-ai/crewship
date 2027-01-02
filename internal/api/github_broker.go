package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Settings that would need the real GitHub token are refused when they are
// made, not only when they run (credentials.github_broker).

const errGitHubBrokerMCP = "This server keeps GitHub tokens out of agents (credentials.github_broker), so an MCP server cannot be given one. Agents can use gh and git instead."

// githubBrokerNames lists the variables under which agents of the workspace
// get a GitHub token the broker serves.
func githubBrokerNames(ctx context.Context, db mcpConfigQuerier, workspaceID string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT c.type, COALESCE(c.provider, ''), c.name FROM credentials c
		WHERE c.workspace_id = ?1 AND c.deleted_at IS NULL AND c.type = 'CLI_TOKEN'
		UNION
		SELECT c.type, COALESCE(c.provider, ''), ac.env_var_name FROM credentials c
		JOIN agent_credentials ac ON ac.credential_id = c.id
		WHERE c.workspace_id = ?1 AND c.deleted_at IS NULL AND c.type = 'CLI_TOKEN'`, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("read GitHub credentials: %w", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var typ, provider, name string
		if err := rows.Scan(&typ, &provider, &name); err != nil {
			return nil, fmt.Errorf("read GitHub credentials: %w", err)
		}
		if name != "" && orchestrator.GitHubBrokerServes(typ, provider, name) {
			names = append(names, name)
		}
	}
	return names, rows.Err()
}

// mcpUsesGitHubToken reports whether an MCP setting names such a variable.
func mcpUsesGitHubToken(ctx context.Context, db mcpConfigQuerier, workspaceID string, texts ...string) (bool, error) {
	if !pipeline.GitHubBroker() || !strings.Contains(strings.Join(texts, ""), "$") {
		return false, nil
	}
	names, err := githubBrokerNames(ctx, db, workspaceID)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		for _, text := range texts {
			if orchestrator.ReferencesEnv(text, name) {
				return true, nil
			}
		}
	}
	return false, nil
}

// rejectGitHubTokenIntegration answers a write of an integration that names a
// GitHub token, and reports whether it did.
func (h *IntegrationHandler) rejectGitHubTokenIntegration(w http.ResponseWriter, r *http.Request, workspaceID string, fields ...*string) bool {
	var texts []string
	for _, f := range fields {
		if f != nil {
			texts = append(texts, *f)
		}
	}
	uses, err := mcpUsesGitHubToken(r.Context(), h.db, workspaceID, texts...)
	if err != nil {
		replyInternalError(w, h.logger, "check integration for GitHub tokens", err)
		return true
	}
	if uses {
		replyError(w, http.StatusUnprocessableEntity, errGitHubBrokerMCP)
	}
	return uses
}

// githubBrokerRefusesBinding: behind the MCP gateway the token stays outside
// the agent, so only that kind of server may have it.
func githubBrokerRefusesBinding(ctx context.Context, db *sql.DB, gateway bool, typ, provider, credID, serverID, scope string) (bool, error) {
	if !pipeline.GitHubBroker() {
		return false, nil
	}
	var name, transport string
	if err := db.QueryRowContext(ctx, `SELECT name FROM credentials WHERE id = ?`, credID).Scan(&name); err != nil {
		return false, err
	}
	if !orchestrator.GitHubBrokerServes(typ, provider, name) {
		return false, nil
	}
	table := "workspace_mcp_servers"
	if scope == "crew" {
		table = "crew_mcp_servers"
	}
	if err := db.QueryRowContext(ctx, `SELECT transport FROM `+table+` WHERE id = ?`, serverID).Scan(&transport); err != nil {
		return false, err
	}
	return !gateway || transport != "streamable-http", nil
}

// rejectGitHubTokenRoutine answers a save of a routine that would be given a
// GitHub token, and reports whether it did.
func (h *PipelineHandler) rejectGitHubTokenRoutine(w http.ResponseWriter, r *http.Request, workspaceID, crewID, definition string) bool {
	if !pipeline.GitHubBroker() {
		return false
	}
	dsl, err := pipeline.Parse([]byte(definition))
	if err != nil {
		return false // The save itself reports it.
	}
	refusal, err := pipeline.GitHubBrokerRefusal(r.Context(), h.db, pipeline.RunScope{WorkspaceID: workspaceID, AuthorCrewID: crewID}, dsl)
	if err != nil {
		replyInternalError(w, h.logger, "check routine for GitHub tokens", err)
		return true
	}
	if refusal != "" {
		replyError(w, http.StatusUnprocessableEntity, "This routine cannot be saved: "+refusal)
	}
	return refusal != ""
}

// attachDraftWarning tells the author of a draft early that the GitHub broker
// would refuse to publish it. It never fails the request it is part of.
func (h *PipelineHandler) attachDraftWarning(ctx context.Context, d *pipeline.Draft) {
	if d == nil {
		return
	}
	d.Warning = ""
	var doc struct {
		Definition   json.RawMessage `json:"definition"`
		AuthorCrewID string          `json:"author_crew_id"`
	}
	if !pipeline.GitHubBroker() || json.Unmarshal(d.Document, &doc) != nil || len(doc.Definition) == 0 {
		return
	}
	dsl, err := pipeline.Parse(doc.Definition)
	if err != nil {
		return // An unfinished draft; publishing reports it.
	}
	if doc.AuthorCrewID == "" && d.BasePipelineID != "" {
		err = h.db.QueryRowContext(ctx, `SELECT COALESCE(author_crew_id, '') FROM pipelines WHERE id = ? AND workspace_id = ?`, d.BasePipelineID, d.WorkspaceID).Scan(&doc.AuthorCrewID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			h.logger.Warn("draft warning", "error", err)
			return
		}
	}
	refusal, err := pipeline.GitHubBrokerRefusal(ctx, h.db, pipeline.RunScope{WorkspaceID: d.WorkspaceID, AuthorCrewID: doc.AuthorCrewID}, dsl)
	if err != nil {
		h.logger.Warn("draft warning", "error", err)
		return
	}
	if refusal != "" {
		d.Warning = "Publishing this draft will be refused: " + refusal
	}
}

// checkGitHubBroker says whether agents see GitHub tokens, and which
// credentials the broker does not cover.
func (h *DoctorHandler) checkGitHubBroker(ctx context.Context, ws string) doctorCheck {
	c := doctorCheck{Scope: "workspace", Name: "GitHub tokens"}
	if h.githubBroker == nil || !h.githubBroker() {
		c.Code, c.Status = "GITHUB_BROKER_OFF", doctorInfo
		c.Message = "agents receive GitHub tokens in their environment; credentials.github_broker, which keeps them out, is off"
		return c
	}
	qctx, cancel := withDeadline(ctx)
	defer cancel()
	rows, err := h.db.QueryContext(qctx, `SELECT name, type, COALESCE(provider, '') FROM credentials
		WHERE workspace_id = ? AND deleted_at IS NULL AND status = 'ACTIVE'
		  AND (UPPER(COALESCE(provider, '')) = 'GITHUB' OR name IN ('GH_TOKEN', 'GITHUB_TOKEN') OR UPPER(name) LIKE '%GITHUB%')`, ws)
	if err != nil {
		c.Code, c.Status, c.Message = "GITHUB_BROKER_NOT_READ", doctorInfo, "GitHub credentials not read: "+err.Error()
		return c
	}
	defer rows.Close()
	covered := 0
	var open []string
	for rows.Next() {
		var name, typ, provider string
		if err = rows.Scan(&name, &typ, &provider); err != nil {
			break
		}
		if orchestrator.GitHubBrokerServes(typ, provider, name) {
			covered++
		} else {
			open = append(open, fmt.Sprintf("%s (%s)", name, typ))
		}
	}
	if err == nil {
		err = rows.Err()
	}
	if err != nil {
		c.Code, c.Status, c.Message = "GITHUB_BROKER_NOT_READ", doctorInfo, "GitHub credentials not read: "+err.Error()
		return c
	}
	if len(open) == 0 {
		c.Code, c.Status = "GITHUB_BROKER_ON", doctorPass
		c.Message = fmt.Sprintf("the broker keeps %d GitHub token(s) out of agents", covered)
		return c
	}
	sort.Strings(open)
	listed := open
	if len(listed) > doctorListedIDs {
		listed = append(append([]string(nil), open[:doctorListedIDs]...), fmt.Sprintf("and %d more", len(open)-doctorListedIDs))
	}
	c.Code, c.Status = "GITHUB_BROKER_PARTIAL", doctorWarn
	c.Message = fmt.Sprintf("the broker keeps %d GitHub token(s) out of agents, but does not cover %d credential(s) that look like GitHub ones: %s. Only the CLI token type is covered",
		covered, len(open), strings.Join(listed, ", "))
	return c
}

// checkGitHubRoutines names the saved routines that use a GitHub token: the
// broker refuses them, so an operator should know before turning it on.
func (h *DoctorHandler) checkGitHubRoutines(ctx context.Context, ws string) []doctorCheck {
	qctx, cancel := withDeadline(ctx)
	defer cancel()
	c := doctorCheck{Code: "GITHUB_ROUTINES_AFFECTED", Status: doctorInfo, Scope: "workspace", Name: "routines with GitHub tokens"}
	notRead := func(err error) []doctorCheck {
		c.Code, c.Message = "GITHUB_BROKER_NOT_READ", "routines not checked for GitHub tokens: "+err.Error()
		return []doctorCheck{c}
	}
	type routine struct {
		slug, crew, definition string
		open                   bool
	}
	rows, err := h.db.QueryContext(qctx, `SELECT slug, COALESCE(author_crew_id, ''), definition_json,
		workspace_visible = 1 AND COALESCE(chat_origin_id, '') = '' FROM pipelines
		WHERE workspace_id = ? AND deleted_at IS NULL ORDER BY slug`, ws)
	if err != nil {
		return notRead(err)
	}
	defer rows.Close()
	var all []routine
	for rows.Next() {
		var r routine
		if err := rows.Scan(&r.slug, &r.crew, &r.definition, &r.open); err != nil {
			return notRead(err)
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return notRead(err)
	}
	_ = rows.Close() // Before the questions below: one connection may be all there is.

	var named []string
	affected := 0
	for _, r := range all {
		dsl, err := pipeline.Parse([]byte(r.definition))
		if err != nil {
			continue // It cannot run either.
		}
		name, _, err := pipeline.GitHubTokenOfRoutine(qctx, h.db, pipeline.RunScope{WorkspaceID: ws, AuthorCrewID: r.crew}, dsl)
		if err != nil {
			return notRead(err)
		}
		if name == "" {
			continue
		}
		affected++
		// A routine kept to its crew or chat is counted, not named.
		if r.open && len(named) < doctorListedIDs {
			named = append(named, r.slug)
		}
	}
	if affected == 0 {
		return nil
	}
	listed := strings.Join(named, ", ")
	if more := affected - len(named); more > 0 {
		if listed != "" {
			listed += " and "
		}
		listed += fmt.Sprintf("%d more", more)
	}
	if h.githubBroker != nil && h.githubBroker() {
		c.Status = doctorWarn
		c.Message = fmt.Sprintf("%d routine(s) use a GitHub token and are refused when they run: %s. Let an agent step use gh or git instead", affected, listed)
	} else {
		c.Message = fmt.Sprintf("%d routine(s) use a GitHub token and would stop working with credentials.github_broker on: %s", affected, listed)
	}
	return []doctorCheck{c}
}
