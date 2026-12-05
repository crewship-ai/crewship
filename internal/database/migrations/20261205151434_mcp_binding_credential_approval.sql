-- Credentials v2 security review, High #3 (and the second review's #4 and
-- #8): an MCP binding chooses where a credential is sent, so who made it
-- matters.
--
-- credential_approved_by is the user id of the OWNER or ADMIN who put the
-- credential on this binding. NULL means no admin approved it; the credential
-- is then served to the MCP server only while it is granted to the agent or
-- its crew (agent_credentials, credential_bindings, credential_crews) AND an
-- admin-approved binding of the same credential points at the same endpoint
-- origin, and never when it is SEALED or a provider login (see
-- mcp_binding_authz.go).
--
-- Existing rows cannot say who made them, so the backfill trusts only what
-- the endpoint's author proves:
--
--   * 'legacy-composio': the Composio managed key bound to a Composio
--     workspace server. Only the roleManage Composio routes create that pair;
--     it counts as an admin approval.
--   * 'legacy': any other ordinary credential bound to a WORKSPACE-scope
--     server. Only an OWNER/ADMIN can create a workspace server or change its
--     endpoint, so the host is admin-chosen. It is not an approval: the
--     credential is served only while it is granted to the agent or its crew.
--   * NULL (needs an OWNER/ADMIN to bind it again): every binding to a
--     CREW-scope server, whose endpoint a MANAGER may have chosen, and every
--     SEALED credential or provider login, whatever the server.
--
-- The provider test must match the runtime's (isLoginRow ->
-- providerlogin.IsProvider: strings.TrimSpace, strings.ToUpper, then the
-- aliases providerlogin.Canonical folds), or a binding would be marked
-- 'legacy' here and still be refused at delivery. SQLite's UPPER and TRIM only
-- know ASCII, so a provider with any character outside printable ASCII is not
-- marked at all: it stays unapproved (an admin re-save approves it) rather
-- than risk approving a login. For printable ASCII, UPPER(TRIM(provider)) is
-- exactly what the runtime compares.
ALTER TABLE agent_mcp_bindings ADD COLUMN credential_approved_by TEXT;

UPDATE agent_mcp_bindings
SET credential_approved_by = CASE
        WHEN mcp_server_id IN (SELECT id FROM workspace_mcp_servers WHERE COALESCE(icon, '') = 'composio')
         AND credential_id IN (SELECT id FROM credentials WHERE name = 'composio-managed-key')
        THEN 'legacy-composio'
        ELSE 'legacy'
    END
WHERE COALESCE(credential_id, '') <> ''
  AND mcp_server_scope = 'workspace'
  AND credential_id IN (
      SELECT c.id FROM credentials c
      WHERE COALESCE(c.sensitivity, '') <> 'SEALED'
        AND COALESCE(c.type, '') NOT IN ('PROVIDER_LOGIN', 'AI_CLI_TOKEN')
        AND COALESCE(c.provider, '') NOT GLOB '*[^ -~]*'
        AND NOT (COALESCE(c.type, '') = 'API_KEY'
                 AND UPPER(TRIM(COALESCE(c.provider, ''))) IN (
                     'ANTHROPIC', 'OPENAI', 'GOOGLE', 'CURSOR', 'FACTORY', 'XAI', 'GROQ',
                     'OPENROUTER', 'DEEPSEEK', 'MOONSHOT', 'ZAI', 'MINIMAX', 'OPENCODE',
                     'OPENCODE_GO', 'ZAI_CODING_PLAN', 'AWS_BEDROCK',
                     -- providerlogin.Canonical aliases
                     'AMAZON-BEDROCK', 'AWS-BEDROCK', 'OPENCODE-GO', 'ZAI-CODING-PLAN'))
  );
