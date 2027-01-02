-- chat_credential_waits.reason: what the saved message waits for. '' is a model
-- credential, 'place' a free run place in the agent's crew or on the server.
ALTER TABLE chat_credential_waits ADD COLUMN reason TEXT NOT NULL DEFAULT '';
