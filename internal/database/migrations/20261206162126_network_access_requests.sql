CREATE TABLE crew_network_requests (
    id TEXT PRIMARY KEY,
    crew_id TEXT NOT NULL REFERENCES crews(id) ON DELETE CASCADE,
    host TEXT NOT NULL,
    port INTEGER NOT NULL CHECK(port BETWEEN 1 AND 65535),
    attempts INTEGER NOT NULL DEFAULT 1,
    state TEXT NOT NULL DEFAULT 'pending_approval'
      CHECK(state IN ('pending_approval','pending_idle','active','revoked')),
    created_at TEXT NOT NULL,
    last_requested_at TEXT NOT NULL,
    approved_by TEXT,
    approved_role TEXT,
    approved_grant TEXT,
    approved_source TEXT,
    approved_at TEXT,
    policy_revision INTEGER
);
CREATE UNIQUE INDEX crew_network_requests_pending
ON crew_network_requests(crew_id,host,port) WHERE state IN ('pending_approval','pending_idle');

CREATE TABLE crew_network_request_runs (
    request_id TEXT NOT NULL REFERENCES crew_network_requests(id) ON DELETE CASCADE,
    run_id TEXT NOT NULL,
    chat_id TEXT NOT NULL,
    agent_id TEXT NOT NULL,
    PRIMARY KEY (request_id,run_id)
);
CREATE INDEX crew_network_request_chats ON crew_network_request_runs(chat_id,request_id);
