-- Who last saved the schedule set on an agent itself. A run of that schedule
-- has no person; it reaches artifacts only while the person who saved the
-- schedule still vouches for it (same membership, good standing) and only as
-- far as that person's own access goes. The server writes the three columns
-- together from the signed-in person of the request, and clears them when an
-- agent or an internal path changes the schedule.
--
-- Existing schedules keep NULL: they run as before, but reach no artifact
-- until a person saves them again. No foreign keys, so deleting a person
-- neither fails nor changes the schedule; an author who is not a member any
-- more vouches for nothing. Forward-only.
ALTER TABLE agents ADD COLUMN schedule_set_by_user_id TEXT;
ALTER TABLE agents ADD COLUMN schedule_set_by_member_id TEXT;
ALTER TABLE agents ADD COLUMN schedule_set_at TEXT;

-- What the agent was set up as when that person saved the schedule (a SHA-256
-- of its instructions, model, tools, skills and integrations). Anybody who may
-- change the agent can change what the schedule does, so a run whose agent is
-- set up differently now reaches no artifact until a person saves the schedule
-- again.
ALTER TABLE agents ADD COLUMN schedule_set_config_sha256 TEXT;

-- Renewed by every persona change (an agent's or its crew's), because the
-- persona is a file the digest does not read. NULL until the first one.
ALTER TABLE agents ADD COLUMN persona_revision TEXT;

-- The same for a routine's schedule: its definition, the agents its steps
-- name, and the routines it calls with theirs. Existing schedules keep NULL
-- and reach no artifact until a person saves them again.
ALTER TABLE pipeline_schedules ADD COLUMN creator_setup_sha256 TEXT;

-- Who issued the agent's current webhook secret, or last confirmed it, and what
-- the agent was set up as then. A webhook's run reads only as far as that
-- person's own access goes, while they hold the same membership in good
-- standing and the agent is unchanged. An existing secret keeps NULL: its runs
-- reach no artifact until a person confirms it or issues a new one.
ALTER TABLE agents ADD COLUMN webhook_secret_set_by_user_id TEXT;
ALTER TABLE agents ADD COLUMN webhook_secret_set_by_member_id TEXT;
ALTER TABLE agents ADD COLUMN webhook_secret_set_at TEXT;
ALTER TABLE agents ADD COLUMN webhook_secret_set_config_sha256 TEXT;
