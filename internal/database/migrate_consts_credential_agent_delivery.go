package database

// credential_agent_delivery — explicit plaintext exception for agent delivery
// (credentials PRD 1.0, creddelivery.Decide).
//
//   - credentials.agent_delivery: empty (default, protected or refused per
//     creddelivery.Decide) or 'exception' (an admin approved that the agent's
//     process may receive the value in plaintext).
//   - agent_delivery_reason / _by / _at: who approved the exception, when and
//     why; required when agent_delivery = 'exception'.
//
// The empty default keeps every existing row unchanged; whether a row without an
// exception is still delivered is decided by creddelivery.Decide and the
// delivery-v2 flag, not by this migration.
const migrationCredentialAgentDelivery = `
ALTER TABLE credentials ADD COLUMN agent_delivery TEXT NOT NULL DEFAULT '';
ALTER TABLE credentials ADD COLUMN agent_delivery_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE credentials ADD COLUMN agent_delivery_by TEXT NOT NULL DEFAULT '';
ALTER TABLE credentials ADD COLUMN agent_delivery_at TEXT NOT NULL DEFAULT '';
`
