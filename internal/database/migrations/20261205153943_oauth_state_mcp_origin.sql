-- OAuth auto-bind matched MCP servers by name only, so an OWNER connecting
-- "linear" could bind their token to a MANAGER-made crew server named
-- "linear" on a host the MANAGER controls. The state of an auto-connect flow
-- now records the origin (scheme://host[:port]) of the MCP URL the account is
-- connected for, and the callback binds only servers on that origin
-- (internal/api/oauth_autobind.go). Empty for a flow that re-authorizes an
-- existing credential; such a flow binds nothing new.
ALTER TABLE oauth_states ADD COLUMN mcp_origin TEXT NOT NULL DEFAULT '';
