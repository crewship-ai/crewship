-- Foreign-key indexes for the Craft agent tool tables (20261217212920).
--
-- A child column that does not lead an index turns every parent DELETE into
-- a full scan of the child table under SQLite's single write lock
-- (TestForeignKeyIndexPolicy). Pages are hard-deleted in normal use, so
-- page_id must lead an index on both tables: the primary key of
-- craft_agent_requests leads with workspace_id and does not serve a lookup by
-- page_id alone. The confirmations' chat index is turned around so that it
-- also leads with workspace_id; no query reads it by chat_id alone.
CREATE INDEX IF NOT EXISTS idx_craft_agent_requests_page ON craft_agent_requests(page_id);
CREATE INDEX IF NOT EXISTS idx_craft_agent_confirmations_page ON craft_agent_confirmations(page_id);
DROP INDEX IF EXISTS idx_craft_agent_confirmations_chat;
CREATE INDEX IF NOT EXISTS idx_craft_agent_confirmations_workspace_chat ON craft_agent_confirmations(workspace_id, chat_id);
