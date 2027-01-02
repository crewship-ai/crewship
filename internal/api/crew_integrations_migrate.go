package api

// MCP-config JSON-blob parsing + the one-shot migrations that
// turn a stringified mcp_config blob into proper crew_mcp_servers /
// agent_mcp_servers rows. Extracted from crew_integrations.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

type parsedMCPServer struct {
	name        string
	displayName string
	transport   string
	endpoint    *string
	command     *string
	argsJSON    *string
	envJSON     *string
}

// parseMCPConfigBlob parses an mcp_config_json blob into a slice of
// parsedMCPServer values. Returns nil (no error) when the blob is empty
// or contains no servers.

func parseMCPConfigBlob(mcpJSON string) ([]parsedMCPServer, error) {
	if mcpJSON == "" {
		return nil, nil
	}

	var config struct {
		MCPServers map[string]struct {
			Command   string            `json:"command"`
			Args      []string          `json:"args"`
			Env       map[string]string `json:"env"`
			URL       string            `json:"url"`
			Type      string            `json:"type"`
			Transport string            `json:"transport"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(mcpJSON), &config); err != nil {
		return nil, fmt.Errorf("parse mcp_config_json: %w", err)
	}
	if len(config.MCPServers) == 0 {
		return nil, nil
	}

	servers := make([]parsedMCPServer, 0, len(config.MCPServers))
	for name, srv := range config.MCPServers {
		// Only known transports get here (mcpTablesCanHold).
		declared := firstNonEmptyOf(srv.Transport, srv.Type)
		transport := "stdio"
		if declared == "http" || declared == "streamable-http" || (srv.Command == "" && srv.URL != "") {
			transport = "streamable-http"
		}

		var argsJSON *string
		if len(srv.Args) > 0 {
			b, _ := json.Marshal(srv.Args)
			s := string(b)
			argsJSON = &s
		}

		var envJSON *string
		if len(srv.Env) > 0 {
			b, _ := json.Marshal(srv.Env)
			s := string(b)
			envJSON = &s
		}

		var endpoint *string
		if srv.URL != "" {
			endpoint = &srv.URL
		}

		var command *string
		if srv.Command != "" {
			command = &srv.Command
		}

		// strings.Title is deprecated in Go 1.18; cases.Title handles
		// Unicode word boundaries correctly. NoLower preserves any
		// uppercase the caller already supplied in `name`.
		displayName := strings.ReplaceAll(name, "-", " ")
		displayName = cases.Title(language.English, cases.NoLower).String(displayName)

		servers = append(servers, parsedMCPServer{
			name:        name,
			displayName: displayName,
			transport:   transport,
			endpoint:    endpoint,
			command:     command,
			argsJSON:    argsJSON,
			envJSON:     envJSON,
		})
	}
	return servers, nil
}

// insertCrewMCPServersFromBlob inserts parsed MCP servers into crew_mcp_servers
// using INSERT OR IGNORE for idempotency (duplicates by crew_id+name are skipped).
//
// access is the row's default_access. A crew's blob describes servers the whole
// crew had, so it migrates as "all"; an AGENT's blob described that agent's own
// servers and migrates as "bound-only" alongside the binding that names them.
// Before #2072 the distinction was accidental — a server was private exactly
// while somebody held a binding to it — and writing it down is what stops the
// next binding from changing it.
func insertCrewMCPServersFromBlob(ctx context.Context, tx *sql.Tx, crewID, access string, servers []parsedMCPServer) error {
	now := time.Now().UTC().Format(time.RFC3339)
	for _, srv := range servers {
		id := generateCUID()
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO crew_mcp_servers
				(id, crew_id, name, display_name, transport, endpoint, command, args_json, env_json, enabled, default_access, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			id, crewID, srv.name, srv.displayName, srv.transport, srv.endpoint, srv.command, srv.argsJSON, srv.envJSON, access, now, now); err != nil {
			return fmt.Errorf("insert crew server %q: %w", srv.name, err)
		}
	}
	return nil
}

// verifyAllServersExist checks that all server names from the parsed blob
// exist in crew_mcp_servers for the given crew. Returns true when the count
// matches.

func verifyAllServersExist(ctx context.Context, tx *sql.Tx, crewID string, servers []parsedMCPServer) (bool, error) {
	args := make([]any, 0, len(servers)+1)
	args = append(args, crewID)
	placeholders := ""
	for _, srv := range servers {
		if placeholders != "" {
			placeholders += ","
		}
		placeholders += "?"
		args = append(args, srv.name)
	}
	var matching int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM crew_mcp_servers WHERE crew_id = ? AND name IN ("+placeholders+")",
		args...).Scan(&matching); err != nil {
		return false, err
	}
	return matching == len(servers), nil
}

// MigrateJSONBlobToCrewServers converts a crew's mcp_config_json blob into
// individual crew_mcp_servers rows and removes them from the blob. It is
// idempotent. Servers the table cannot hold, or whose name is taken, stay in
// the blob (planMCPConversion).

func MigrateJSONBlobToCrewServers(ctx context.Context, db *sql.DB, logger *slog.Logger, crewID, workspaceID, mcpJSON string) error {
	return convertMCPConfig(ctx, db, logger, mcpConfigOwner{workspaceID: workspaceID, crewID: crewID}, mcpJSON)
}

// MigrateJSONBlobToAgentServers converts an agent's mcp_config_json blob into
// crew_mcp_servers rows (owned by the agent's crew) plus agent_mcp_bindings
// that link the agent to each server, under the same rules.

func MigrateJSONBlobToAgentServers(ctx context.Context, db *sql.DB, logger *slog.Logger, agentID, crewID, workspaceID, mcpJSON string) error {
	return convertMCPConfig(ctx, db, logger, mcpConfigOwner{workspaceID: workspaceID, crewID: crewID, agentID: agentID}, mcpJSON)
}

func convertMCPConfig(ctx context.Context, db *sql.DB, logger *slog.Logger, owner mcpConfigOwner, mcpJSON string) error {
	doc, err := readMCPConfigDoc(mcpJSON)
	if err != nil {
		return err
	}
	// Most configs left are the ones that stay: find that out without a write
	// transaction.
	if convert, _, err := planMCPConversion(ctx, db, owner, doc); err != nil || len(convert.MCPServers) == 0 {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()
	convert, keep, err := planMCPConversion(ctx, tx, owner, doc)
	if err != nil {
		return err
	}
	servers, err := parseMCPConfigBlob(convert.String())
	if err != nil || len(servers) == 0 {
		return err
	}

	table, id, access := "crews", owner.crewID, accessAll
	if owner.agentID != "" {
		table, id, access = "agents", owner.agentID, accessBoundOnly
	}
	carry, err := pipeline.CarrySetups(ctx, tx, owner.workspaceID, owner.crewID)
	if err != nil {
		return fmt.Errorf("read agent setups: %w", err)
	}
	if err := insertCrewMCPServersFromBlob(ctx, tx, owner.crewID, access, servers); err != nil {
		return err
	}
	if owner.agentID != "" {
		now := time.Now().UTC().Format(time.RFC3339)
		for _, srv := range servers {
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO agent_mcp_bindings
					(id, agent_id, mcp_server_id, mcp_server_scope, enabled, created_at)
				SELECT ?, ?, id, 'crew', 1, ? FROM crew_mcp_servers WHERE crew_id = ? AND name = ?`,
				generateCUID(), owner.agentID, now, owner.crewID, srv.name); err != nil {
				return fmt.Errorf("insert agent binding for server %q: %w", srv.name, err)
			}
		}
	}

	// Leave only the unconverted entries, and only if every converted server
	// exists in the table and nobody wrote a new config since.
	allExist, err := verifyAllServersExist(ctx, tx, owner.crewID, servers)
	if err != nil {
		return fmt.Errorf("count matching crew servers: %w", err)
	}
	if allExist {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET mcp_config_json = NULLIF(?, '') WHERE id = ? AND mcp_config_json = ?`, keep.String(), id, mcpJSON); err != nil {
			return fmt.Errorf("clear mcp_config_json: %w", err)
		}
	}
	if err := carry(); err != nil {
		return fmt.Errorf("carry agent setups: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	logger.Info("migrated MCP config from JSON blob to tables", "crew_id", owner.crewID, "agent_id", owner.agentID, "servers", len(servers), "kept_as_json", len(keep.MCPServers))
	return nil
}
