-- NULL preserves the existing runtime policy for crews without pending work.
ALTER TABLE crews ADD COLUMN network_runtime_domains TEXT;
ALTER TABLE crews ADD COLUMN network_apply_state TEXT;
ALTER TABLE crews ADD COLUMN network_apply_error TEXT;
ALTER TABLE crews ADD COLUMN network_policy_revision INTEGER NOT NULL DEFAULT 0;
CREATE INDEX crews_pending_network_policy ON crews(network_apply_state)
WHERE network_apply_state IS NOT NULL AND network_apply_state <> 'active' AND deleted_at IS NULL;
