-- What the person confirms is made by Crewship itself, so the question keeps
-- the parameters of its call. They can hold document content: they are cleared
-- once the change is made or cancelled, and with the question's expiry.
-- Older questions have none; those the agent repeats itself, as before.
ALTER TABLE craft_agent_confirmations ADD COLUMN params TEXT
    CHECK (params IS NULL OR (json_valid(params) AND length(CAST(params AS BLOB)) <= 262144));
