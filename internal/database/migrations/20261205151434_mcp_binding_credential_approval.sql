-- Credentials v2 security review, High #3: an MCP binding chooses where a
-- credential is sent, so who made it matters.
--
-- credential_approved_by is the user id of the OWNER or ADMIN who put the
-- credential on this binding. NULL means no admin approved it; the credential
-- is then served to the MCP server only while it is granted to the agent or
-- its crew (agent_credentials, credential_bindings, credential_crews), and
-- never when it is SEALED or a provider login (see mcp_binding_authz.go).
--
-- Existing rows cannot say who made them. Rows carrying an ordinary
-- credential are marked 'legacy' so integrations keep working after the
-- upgrade (Composio, OAuth auto-bind and bindings an admin made by hand did
-- not grant the credential). Rows carrying a SEALED credential or a provider
-- login stay NULL: those are refused until an OWNER or ADMIN saves the
-- binding again. That is the case the finding is about, and nothing legitimate
-- sends a subscription login to an MCP server.
--
-- The provider test must match the runtime's (isLoginRow ->
-- providerlogin.IsProvider: strings.TrimSpace, strings.ToUpper, then the
-- aliases providerlogin.Canonical folds), or a binding would be marked
-- 'legacy' here and still be refused at delivery. SQLite's UPPER and TRIM only
-- know ASCII, so a provider with any character outside printable ASCII is not
-- marked 'legacy' at all: it stays unapproved (served only while granted, and
-- an admin re-save approves it) rather than risk approving a login. For
-- printable ASCII, UPPER(TRIM(provider)) is exactly what the runtime compares.
ALTER TABLE agent_mcp_bindings ADD COLUMN credential_approved_by TEXT;

UPDATE agent_mcp_bindings
SET credential_approved_by = 'legacy'
WHERE COALESCE(credential_id, '') <> ''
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
