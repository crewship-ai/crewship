-- When an agent's run may last to at the latest.
--
-- Written by the server when the agent's process is about to start, with the
-- limit that really applies to it: a routine step may have a longer one than its
-- agent, and time spent in the queue does not count. Whether a run is live is
-- still read from its journal entries; this only says how long a run without a
-- recorded end counts. A run without a row (started by an older version, or
-- still waiting) counts by its agent's own limit.
--
-- A row is of no use once its run is over; the writer removes old ones.
CREATE TABLE IF NOT EXISTS agent_run_ends (
    run_id       TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    agent_id     TEXT NOT NULL,
    ends_at      TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_agent_run_ends_workspace ON agent_run_ends(workspace_id, ends_at);
CREATE INDEX IF NOT EXISTS idx_agent_run_ends_agent ON agent_run_ends(agent_id, ends_at);
