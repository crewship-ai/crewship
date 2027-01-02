-- DeckCraft's agent tools are on by default, as for the other Craft
-- applications (20261218140810). 20261224070000 seeded the flag off; this turns
-- on only that untouched seed. A flag an administrator changed, recreated or
-- deleted stays as it is, and so does every workspace override. Without an
-- installed DeckCraft package the flag opens nothing. Running it again changes
-- nothing.
UPDATE feature_flags SET enabled = 1
WHERE id = 'ff_craft_agent_tools_deckcraft' AND key = 'craft_agent_tools_deckcraft'
 AND enabled = 0 AND percentage = 100 AND created_at = updated_at;
