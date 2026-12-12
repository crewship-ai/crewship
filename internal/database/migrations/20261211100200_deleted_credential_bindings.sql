-- Remove the links a deleted credential left behind.
--
-- Credential delete is a soft delete (credentials.deleted_at), so the
-- ON DELETE CASCADE / SET NULL on its links never fires; the delete paths
-- clear them by hand. Before #5843 that clean-up ran outside the delete's
-- transaction, so a failure after the soft delete left grants, slot claims
-- and MCP binding credentials pointing at a credential the vault no longer
-- lists. A stale slot claim blocks binding a replacement credential to that
-- slot. This removes those leftovers, and as a one-time cleanup also the crew
-- links of deleted credentials (the user delete keeps those; they are not
-- leftovers of a failed delete, only links to nothing):
--
--   * agent_credentials rows (grants and leases): deleted
--   * credential_bindings rows (slot claims): deleted
--   * credential_crews rows (crew links): deleted
--   * agent_mcp_bindings: credential_id and credential_approved_by cleared;
--     the binding itself stays and shows the credential as missing
--
-- A link matches when its credential is soft-deleted or its row is gone
-- entirely (only possible with foreign keys off). A link to a live credential
-- never matches. The credentials rows, credential_audit and every other
-- history table are not touched.
--
-- Each statement probes credentials by primary key once per link row, so the
-- cost is linear in the link tables. Idempotent: a second run matches nothing.

DELETE FROM agent_credentials
 WHERE NOT EXISTS (SELECT 1 FROM credentials c
                    WHERE c.id = agent_credentials.credential_id AND c.deleted_at IS NULL);

DELETE FROM credential_bindings
 WHERE NOT EXISTS (SELECT 1 FROM credentials c
                    WHERE c.id = credential_bindings.credential_id AND c.deleted_at IS NULL);

DELETE FROM credential_crews
 WHERE NOT EXISTS (SELECT 1 FROM credentials c
                    WHERE c.id = credential_crews.credential_id AND c.deleted_at IS NULL);

UPDATE agent_mcp_bindings
   SET credential_id = NULL, credential_approved_by = NULL
 WHERE credential_id > ''
   AND NOT EXISTS (SELECT 1 FROM credentials c
                    WHERE c.id = agent_mcp_bindings.credential_id AND c.deleted_at IS NULL);
