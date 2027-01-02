-- Only the Composio provisioning transaction may establish this link.
-- The display name of a credential is user-controlled.
ALTER TABLE composio_settings ADD COLUMN managed_credential_id TEXT REFERENCES credentials(id) ON DELETE SET NULL;

-- The upgrade recorded the original link before suspending the apps.
UPDATE composio_settings SET managed_credential_id = (
    SELECT c.id FROM credentials c JOIN credential_audit ca ON ca.credential_id = c.id
    WHERE c.workspace_id = composio_settings.workspace_id AND ca.workspace_id = c.workspace_id
      AND c.name = 'composio-managed-key' AND c.deleted_at IS NULL AND ca.event_type = 'COMPOSIO_COPY'
)
WHERE managed_credential_id IS NULL;
