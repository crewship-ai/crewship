package database

// credential_value_shape — a cleartext marker of what a credential's stored
// value looks like, when that changes where the agent runtime puts it
// (credentials v2, security review 3 finding 2).
//
// The orchestrator delivers a value shaped like a Claude subscription
// setup-token (sk-ant-oat…) as CLAUDE_CODE_OAUTH_TOKEN whatever the row's type
// says. The API tier decides delivery before it decrypts, so it needs the
// shape as metadata: creddelivery.Input.ValueShape.
//
//   - credentials.value_shape: NULL = not classified yet, ” = nothing
//     special, 'claude_setup_token'. The API classifies NULL rows lazily
//     (ensureCredentialValueShapes) before any delivery decision or mode view.
//   - The trigger resets the marker to NULL whenever the value, the type or the
//     provider changes, so no write path has to remember to update it.
const migrationCredentialValueShape = `
ALTER TABLE credentials ADD COLUMN value_shape TEXT;
CREATE TRIGGER IF NOT EXISTS credentials_value_shape_reset
AFTER UPDATE OF encrypted_value, type, provider ON credentials
FOR EACH ROW
WHEN NEW.value_shape IS NOT NULL
 AND (NEW.encrypted_value IS NOT OLD.encrypted_value OR NEW.type IS NOT OLD.type OR NEW.provider IS NOT OLD.provider)
BEGIN
	UPDATE credentials SET value_shape = NULL WHERE id = NEW.id;
END;
`

// credential_value_shape_all_types — the marker used to be classified only for
// the sidecar-held types (API_KEY, ENDPOINT_URL); every other row was marked
// ” without its value being looked at. Every type is classified now (security
// review 4, finding 5: a SECRET holding a Claude setup-token went to Keeper
// without the D6 exception), so the rows marked ” unseen are reset and the API
// classifies them again (ensureCredentialValueShapes, startup backfill).
const migrationCredentialValueShapeAllTypes = `
UPDATE credentials SET value_shape = NULL WHERE value_shape = '';
`
