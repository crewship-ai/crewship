-- The workspace flag for DeckCraft's agent tools, as for the other Craft
-- applications (20261218140802), but off on fresh and upgraded instances until
-- an administrator turns it on.
INSERT OR IGNORE INTO feature_flags (id, key, description, enabled, percentage) VALUES
 ('ff_craft_agent_tools_deckcraft', 'craft_agent_tools_deckcraft', 'Agents use DeckCraft''s native tools on a chat presentation.', 0, 100);
