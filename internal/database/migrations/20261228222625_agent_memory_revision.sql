-- Zero belongs to runs recorded before revisions existed. Disabling memory
-- invalidates all earlier grants in the same transaction, including direct
-- updates and a disable followed immediately by a re-enable.
ALTER TABLE agents ADD COLUMN memory_revision INTEGER NOT NULL DEFAULT 1
    CHECK (typeof(memory_revision) = 'integer' AND memory_revision > 0);

CREATE TRIGGER agents_revoke_memory AFTER UPDATE OF memory_enabled ON agents
WHEN OLD.memory_enabled = 1 AND NEW.memory_enabled IS NOT 1
BEGIN
    UPDATE agents SET memory_revision = OLD.memory_revision + 1 WHERE id = NEW.id;
END;
