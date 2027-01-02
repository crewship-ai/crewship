package api

// The raw JSON MCP config of a crew or an agent (mcp_config_json) next to the
// integrations. One rule decides who a name belongs to, on write, when the
// config is converted into integrations and when an agent runs: an integration,
// unless an OWNER or ADMIN (who alone may edit integrations) wrote the JSON
// server while that integration existed. The other way round, only they may
// create an integration under the name of a JSON server.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	stdmaps "maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
)

// mcpConfigDoc is a stored mcp_config_json.
type mcpConfigDoc struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
	// Replaces holds, for a server an OWNER or ADMIN put in the place of
	// integrations of the same name, the ids of those integrations. Only
	// prepareMCPConfigWrite sets it; what a client sends is dropped.
	Replaces map[string][]string `json:"replacesIntegrations,omitempty"`
}

func readMCPConfigDoc(raw string) (doc mcpConfigDoc, err error) {
	if raw == "" {
		return doc, nil
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return mcpConfigDoc{}, fmt.Errorf("parse mcp_config_json: %w", err)
	}
	return doc, nil
}

// String is the stored form, "" without servers.
func (d mcpConfigDoc) String() string {
	if len(d.MCPServers) == 0 {
		return ""
	}
	out, _ := json.Marshal(d)
	return string(out)
}

// split divides the servers in two, each with what it replaces.
func (d mcpConfigDoc) split(first func(name string) bool) (yes, no mcpConfigDoc) {
	for name, entry := range d.MCPServers {
		part := &no
		if first(name) {
			part = &yes
		}
		if part.MCPServers == nil {
			part.MCPServers = map[string]json.RawMessage{}
		}
		part.MCPServers[name] = entry
		if ids := d.Replaces[name]; len(ids) > 0 {
			if part.Replaces == nil {
				part.Replaces = map[string][]string{}
			}
			part.Replaces[name] = ids
		}
	}
	return yes, no
}

// mcpServerEntryProblem says what is wrong with the types of a server entry,
// "" if nothing. It never repeats a value: env and headers hold secrets.
func mcpServerEntryProblem(entry json.RawMessage) string {
	if trimmed := bytes.TrimSpace(entry); len(trimmed) == 0 || trimmed[0] != '{' {
		return "it must be an object"
	}
	for _, field := range []struct {
		into any
		must string
	}{
		{&struct {
			Env map[string]string `json:"env"`
		}{}, `every value in env must be text; put numbers in quotes`},
		{&struct {
			Headers map[string]string `json:"headers"`
		}{}, `every value in headers must be text; put numbers in quotes`},
		{&struct {
			Args []string `json:"args"`
		}{}, `args must be a list of text values; put numbers in quotes`},
		{&struct {
			Command   string `json:"command"`
			Type      string `json:"type"`
			Transport string `json:"transport"`
			URL       string `json:"url"`
			HTTPURL   string `json:"httpUrl"`
			Cwd       string `json:"cwd"`
		}{}, `command, type, transport, url, httpUrl and cwd must be text`},
	} {
		if json.Unmarshal(entry, field.into) != nil {
			return field.must
		}
	}
	return ""
}

// mcpTablesCanHold reports whether an integration can hold all of a valid
// entry. Converting any other would drop a field (headers, httpUrl, cwd, ...)
// or change its transport (SSE) for good.
func mcpTablesCanHold(entry json.RawMessage) bool {
	var fields map[string]any
	if json.Unmarshal(entry, &fields) != nil {
		return false
	}
	for name, value := range fields {
		if value == nil || value == "" {
			continue
		}
		if v := reflect.ValueOf(value); (v.Kind() == reflect.Slice || v.Kind() == reflect.Map) && v.Len() == 0 {
			continue
		}
		switch name {
		case "command", "args", "env", "url":
		case "type", "transport":
			if value != "stdio" && value != "http" && value != "streamable-http" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// foldMCPName is the form names are compared in: two that differ only in case
// or in spaces around them look the same to whoever reads them.
func foldMCPName(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// mcpNameHolder is the integration an agent of a crew gets under a name: the
// crew's, or else the workspace's.
type mcpNameHolder struct {
	name       string
	ids        []string // of both, the effective one first
	crew       bool
	enabled    bool
	access     string
	binding    sql.NullBool // the agent's own switch
	definition mcpDefinition
}

type mcpDefinition struct{ transport, endpoint, command, args, env string }

type mcpConfigQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// mcpHolders finds the integration that has a name, before one that has it
// only when folded.
type mcpHolders struct{ exact, folded map[string]*mcpNameHolder }

func (h mcpHolders) of(name string) *mcpNameHolder {
	if holder := h.exact[name]; holder != nil {
		return holder
	}
	return h.folded[foldMCPName(name)]
}

func mcpNameHolders(ctx context.Context, db mcpConfigQuerier, workspaceID, crewID, agentID string) (holders mcpHolders, err error) {
	rows, err := db.QueryContext(ctx, `
		SELECT s.*, b.enabled FROM (
			SELECT 1 AS crew, id, name, COALESCE(enabled, 0), default_access, transport, COALESCE(endpoint, ''), COALESCE(command, ''), COALESCE(args_json, ''), COALESCE(env_json, '')
			FROM crew_mcp_servers WHERE crew_id = ? AND deleted_at IS NULL
			UNION ALL
			SELECT 0, id, name, COALESCE(enabled, 0), default_access, transport, COALESCE(endpoint, ''), COALESCE(command, ''), COALESCE(args_json, ''), COALESCE(env_json, '')
			FROM workspace_mcp_servers WHERE workspace_id = ? AND deleted_at IS NULL
		) s LEFT JOIN agent_mcp_bindings b ON b.mcp_server_id = s.id AND b.agent_id = ?
		ORDER BY s.crew DESC, s.id`, crewID, workspaceID, agentID)
	if err != nil {
		return holders, fmt.Errorf("read integrations by name: %w", err)
	}
	defer rows.Close()
	holders = mcpHolders{map[string]*mcpNameHolder{}, map[string]*mcpNameHolder{}}
	for rows.Next() {
		var h mcpNameHolder
		var id string
		d := &h.definition
		if err := rows.Scan(&h.crew, &id, &h.name, &h.enabled, &h.access, &d.transport, &d.endpoint, &d.command, &d.args, &d.env, &h.binding); err != nil {
			return holders, fmt.Errorf("read integrations by name: %w", err)
		}
		if holders.exact[h.name] == nil {
			holders.exact[h.name] = &h
		}
		if holders.folded[foldMCPName(h.name)] == nil {
			holders.folded[foldMCPName(h.name)] = &h
		}
		if ids := &holders.exact[h.name].ids; !slices.Contains(*ids, id) {
			*ids = append(*ids, id)
		}
	}
	return holders, rows.Err()
}

// same reports whether the integration is what converting entry gives.
func (h *mcpNameHolder) same(name string, entry json.RawMessage) bool {
	if mcpServerEntryProblem(entry) != "" || !mcpTablesCanHold(entry) {
		return false
	}
	parsed, err := parseMCPConfigBlob(mcpConfigDoc{MCPServers: map[string]json.RawMessage{name: entry}}.String())
	if err != nil || len(parsed) != 1 {
		return false
	}
	text := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	p := parsed[0]
	return h.definition == mcpDefinition{p.transport, text(p.endpoint), text(p.command), text(p.argsJSON), text(p.envJSON)}
}

// mcpConfigOwner is whose config it is: an agent's, or without agentID the crew's.
type mcpConfigOwner struct{ workspaceID, crewID, agentID string }

// planMCPConversion picks the servers to turn into integrations of the crew.
// The rest stays in the JSON: what a table cannot hold, a name an integration
// already has, and a name another JSON config of the crew uses for a different
// server, which the new integration would switch off.
func planMCPConversion(ctx context.Context, db mcpConfigQuerier, owner mcpConfigOwner, doc mcpConfigDoc) (convert, keep mcpConfigDoc, err error) {
	holders, err := mcpNameHolders(ctx, db, owner.workspaceID, owner.crewID, owner.agentID)
	if err != nil {
		return convert, keep, err
	}
	others, err := otherMCPConfigs(ctx, db, owner)
	if err != nil {
		return convert, keep, err
	}
	convert, keep = doc.split(func(name string) bool {
		entry := doc.MCPServers[name]
		if mcpServerEntryProblem(entry) != "" || !mcpTablesCanHold(entry) {
			return false
		}
		if holder := holders.of(name); holder != nil {
			// Already converted: the config only has to let go of it.
			return holder.crew && holder.name == name && holder.same(name, entry) && (owner.agentID != "" || holder.access == accessAll)
		}
		for _, other := range append(others, doc) {
			for theirName, theirs := range other.MCPServers {
				if foldMCPName(theirName) == foldMCPName(name) && (theirName != name || !sameJSON(theirs, entry)) {
					return false
				}
			}
		}
		return true
	})
	return convert, keep, nil
}

func otherMCPConfigs(ctx context.Context, db mcpConfigQuerier, owner mcpConfigOwner) ([]mcpConfigDoc, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT mcp_config_json FROM crews WHERE id = ? AND ? != '' AND COALESCE(mcp_config_json, '') != ''
		UNION ALL
		SELECT mcp_config_json FROM agents WHERE crew_id = ? AND id != ? AND deleted_at IS NULL AND COALESCE(mcp_config_json, '') != ''`,
		owner.crewID, owner.agentID, owner.crewID, owner.agentID)
	if err != nil {
		return nil, fmt.Errorf("read the other MCP configs of the crew: %w", err)
	}
	defer rows.Close()
	var docs []mcpConfigDoc
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("read the other MCP configs of the crew: %w", err)
		}
		if doc, err := readMCPConfigDoc(raw); err == nil { // an unreadable one runs nothing
			docs = append(docs, doc)
		}
	}
	return docs, rows.Err()
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// limitMCPConfigsToRunnable reduces both raw configs in data to what this
// agent's run may use, and says which servers it leaves out by mistake rather
// than by somebody's choice. replaced maps the id of every integration a
// server runs in place of to that server's name. If the integrations cannot be
// read, nothing runs from JSON.
func (h *InternalHandler) limitMCPConfigsToRunnable(ctx context.Context, data *agentConfigData, agentID string) (notices []string, replaced map[string]string) {
	configs := []struct {
		whose string
		raw   *string
		agent bool
	}{{"crew", &data.crewMCPConfigJSON.String, false}, {"agent", &data.agentMCPConfigJSON.String, true}}
	if *configs[0].raw == "" && *configs[1].raw == "" {
		return nil, nil
	}
	replaced = map[string]string{}
	// With the workspace's default connector active nothing of it runs, like
	// every other legacy server.
	active, _, _, err := h.defaultComposioConnector(ctx, data.wsID)
	var holders mcpHolders
	if err == nil && !active {
		holders, err = mcpNameHolders(ctx, h.db, data.wsID, data.crewID.String, agentID)
	}
	if err != nil {
		h.logger.Error("check the servers of the raw MCP config; leaving them out of the run", "agent_id", agentID, "error", err)
		notices = append(notices, "The integrations could not be read, so no MCP server from a JSON config runs.")
	}
	for _, config := range configs {
		raw := *config.raw
		*config.raw = ""
		if raw == "" || active || err != nil {
			continue
		}
		doc, docErr := readMCPConfigDoc(raw)
		if docErr != nil {
			notices = append(notices, "The "+config.whose+"'s JSON MCP config cannot be read, so none of its servers runs. Set the config again.")
			continue
		}
		leftOut := map[string]bool{}
		for _, name := range slices.Sorted(stdmaps.Keys(doc.MCPServers)) {
			reason, quiet := mcpServerLeftOut(name, doc, holders.of(name), config.agent)
			if leftOut[name] = reason != "" || quiet; reason != "" {
				notices = append(notices, fmt.Sprintf("MCP server %q from the %s's JSON config does not run: %s.", name, config.whose, reason))
			}
		}
		_, run := doc.split(func(name string) bool { return leftOut[name] })
		for name, ids := range run.Replaces {
			for _, id := range ids {
				replaced[id] = name
			}
		}
		run.Replaces = nil
		*config.raw = run.String()
	}
	return notices, replaced
}

// withoutReplaced leaves out the integrations a JSON server runs in place of.
// They are known by id: the names may differ in case. An HTTP integration that
// the MCP gateway serves goes before a JSON server of the same name, so with
// the gateway on it stays, under that name.
func withoutReplaced(servers []mcpServerEntry, replaced map[string]string, gateway bool) []mcpServerEntry {
	kept := servers[:0]
	for _, server := range servers {
		if name, ok := replaced[server.ID]; ok {
			if !gateway || (server.Transport != "streamable-http" && server.Transport != "http") {
				continue
			}
			server.Name = name
		}
		kept = append(kept, server)
	}
	return kept
}

// mcpServerLeftOut decides whether a JSON server stays out of an agent's run:
// with a reason to show, or quietly where that is what somebody set.
func mcpServerLeftOut(name string, doc mcpConfigDoc, holder *mcpNameHolder, agentConfig bool) (reason string, quiet bool) {
	entry := doc.MCPServers[name]
	if problem := mcpServerEntryProblem(entry); problem != "" {
		return problem, false
	}
	switch {
	case holder == nil:
		return "", false
	case holder.same(name, entry):
		return "", true // it is the integration
	case !slices.Contains(doc.Replaces[name], holder.ids[0]):
		return "the integration of the same name takes its place. Give the server another name, or have an OWNER or ADMIN set the JSON config again", false
	case !holder.enabled, holder.binding.Valid && !holder.binding.Bool:
		return "", true
	case holder.access == accessBoundOnly && !holder.binding.Valid && !agentConfig:
		return "", true
	}
	return "", false
}

// prepareMCPConfigWrite checks a config somebody sets on a crew, or on an
// agent of crewID, and returns what to store. Refusals carry the status. db is
// the transaction that stores it, so no integration can take a name between.
func prepareMCPConfigWrite(ctx context.Context, db mcpConfigQuerier, role, workspaceID, crewID, raw string) (stored string, status int, err error) {
	if mcpConfigBlobHasRedacted(raw) {
		return "", http.StatusBadRequest, errors.New(errIntegrationRedactedWrite)
	}
	if raw == "" {
		return "", 0, nil
	}
	var doc mcpConfigDoc
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return "", http.StatusBadRequest, fmt.Errorf("mcp_config_json is not valid JSON: %w", err)
	}
	if doc.MCPServers == nil {
		return "", http.StatusBadRequest, errors.New(`mcp_config_json must contain a "mcpServers" object`)
	}
	names := slices.Sorted(stdmaps.Keys(doc.MCPServers))
	for _, name := range names {
		if problem := mcpServerEntryProblem(doc.MCPServers[name]); problem != "" {
			return "", http.StatusBadRequest, fmt.Errorf("mcp_config_json, server %q: %s", name, problem)
		}
	}
	if mcpBlobWriteRefused(role, raw) {
		return "", http.StatusForbidden, errors.New(errMCPBlobCredentialRefs)
	}
	uses, err := mcpUsesGitHubToken(ctx, db, workspaceID, raw)
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	if uses {
		return "", http.StatusUnprocessableEntity, errors.New(errGitHubBrokerMCP)
	}
	holders, err := mcpNameHolders(ctx, db, workspaceID, crewID, "")
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	sent := doc.Replaces != nil
	doc.Replaces = map[string][]string{}
	var taken []string
	for _, name := range names {
		if holder := holders.of(name); holder != nil {
			doc.Replaces[name] = holder.ids
			taken = append(taken, fmt.Sprintf("%q", name))
		}
	}
	if len(taken) > 0 && !canRole(role, "manage") {
		return "", http.StatusForbidden, fmt.Errorf("mcp_config_json uses the name of an existing integration: %s. Ask an OWNER or ADMIN to set this config, or give the server another name", strings.Join(taken, ", "))
	}
	if len(taken) == 0 && !sent {
		return raw, 0, nil
	}
	if len(doc.MCPServers) == 0 {
		return `{"mcpServers":{}}`, 0, nil
	}
	return doc.String(), 0, nil
}

// mcpJSONNameUsed reports whether the JSON config of a crew or of one of its
// agents has a server of this name. Without crewID it looks in all crews of
// the workspace.
func mcpJSONNameUsed(ctx context.Context, db mcpConfigQuerier, workspaceID, crewID, name string) (bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT mcp_config_json FROM crews
		WHERE workspace_id = ?1 AND (?2 = '' OR id = ?2) AND deleted_at IS NULL AND COALESCE(mcp_config_json, '') != ''
		UNION ALL
		SELECT mcp_config_json FROM agents
		WHERE workspace_id = ?1 AND (?2 = '' OR crew_id = ?2) AND deleted_at IS NULL AND COALESCE(mcp_config_json, '') != ''`,
		workspaceID, crewID)
	if err != nil {
		return false, fmt.Errorf("read the JSON MCP configs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, fmt.Errorf("read the JSON MCP configs: %w", err)
		}
		doc, err := readMCPConfigDoc(raw)
		if err != nil {
			continue // runs nothing
		}
		for used := range doc.MCPServers {
			if foldMCPName(used) == foldMCPName(name) {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func replyMCPConfigWriteError(w http.ResponseWriter, logger *slog.Logger, status int, err error) {
	if status == http.StatusInternalServerError {
		replyInternalError(w, logger, "check mcp_config_json", err)
		return
	}
	replyError(w, status, err.Error())
}
