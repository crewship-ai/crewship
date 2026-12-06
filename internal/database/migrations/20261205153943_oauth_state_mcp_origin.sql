-- OAuth auto-bind matched MCP servers by name only, so an OWNER connecting
-- "linear" could bind their token to a MANAGER-made crew server named
-- "linear" on a host the MANAGER controls; matching by name and origin still
-- stamped the OWNER's approval on every same-name server of every crew. The
-- state of an auto-connect flow now records the one MCP server the account is
-- connected for (mcp_server_id, mcp_server_scope) and the origin
-- (scheme://host[:port]) of its MCP URL; the callback binds only that server,
-- only while it is still on that origin, and only for agents of its crew
-- (internal/api/oauth_autobind.go). All empty for a flow that re-authorizes an
-- existing credential or names no server; such a flow binds nothing new.
ALTER TABLE oauth_states ADD COLUMN mcp_origin TEXT NOT NULL DEFAULT '';
ALTER TABLE oauth_states ADD COLUMN mcp_server_id TEXT NOT NULL DEFAULT '';
ALTER TABLE oauth_states ADD COLUMN mcp_server_scope TEXT NOT NULL DEFAULT '';
