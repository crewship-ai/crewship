-- An interrupted compensation can have zero remaining entries while the
-- pending row still exists. Keep its old operation IDs reserved until that
-- row is removed, so a retry starts with fresh per-entry operation IDs.
ALTER TABLE chat_memory_saves ADD COLUMN compensating INTEGER NOT NULL DEFAULT 0
    CHECK (compensating IN (0, 1));
