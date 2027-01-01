-- assignments.request_run_id / request_key / request_hash
--
-- An agent that handed a task over and got no answer (a timeout, a restart of
-- the server) repeats the call. The key names the intended task within the run
-- that hands it over, so the repeated call finds the assignment the first one
-- created instead of starting the same work twice.
--
-- request_hash is the SHA-256 of what was asked for: the same key with another
-- target or another task is a conflict, not a repeat.
--
-- NULL means the caller gave no key: work from a routine, an issue or an older
-- row. Such rows never match a repeated call and do not enter the index.
ALTER TABLE assignments ADD COLUMN request_run_id TEXT;
ALTER TABLE assignments ADD COLUMN request_key TEXT;
ALTER TABLE assignments ADD COLUMN request_hash TEXT;
CREATE UNIQUE INDEX idx_assignments_request_key
    ON assignments(workspace_id, assigned_by_id, request_run_id, request_key)
    WHERE request_key IS NOT NULL;
