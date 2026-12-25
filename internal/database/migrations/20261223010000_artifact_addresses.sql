-- Short addresses of artifacts: /artifacts/<name>, one name per installation.
-- A renamed artifact keeps its earlier names, so old links still open it. A
-- name that was given up (released_at) or whose artifact was deleted (page_id
-- is null) stays taken for every other workspace; it goes with its workspace.
CREATE TABLE artifact_addresses (
    name         TEXT NOT NULL PRIMARY KEY CHECK (length(name) BETWEEN 3 AND 64 AND name NOT GLOB '*[^a-z0-9-]*'),
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    page_id      TEXT REFERENCES pages(id) ON DELETE SET NULL,
    is_current   INTEGER NOT NULL DEFAULT 1 CHECK (is_current IN (0, 1)),
    released_at  TEXT,
    created_at   TEXT NOT NULL,
    CHECK (released_at IS NULL OR is_current = 0)
);
CREATE UNIQUE INDEX idx_artifact_addresses_current ON artifact_addresses(page_id) WHERE is_current = 1;
CREATE INDEX idx_artifact_addresses_page ON artifact_addresses(page_id);
CREATE INDEX idx_artifact_addresses_workspace ON artifact_addresses(workspace_id);
