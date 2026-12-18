-- Existing questions lack a request binding and cannot authorize a retry.
ALTER TABLE craft_agent_confirmations ADD COLUMN request_id TEXT;
