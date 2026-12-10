-- Explicit access to one crew file or folder for a person (docs/specs/crew-files.md).
-- A grant gives a level on the item and everything beneath it, never more than
-- the person's workspace role allows, and never across a chat's audience.
CREATE TABLE crew_file_grants (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    crew_id TEXT NOT NULL REFERENCES crews(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    storage_key TEXT NOT NULL,
    level TEXT NOT NULL CHECK (level IN ('viewer', 'editor', 'manager')),
    created_by TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    expires_at TEXT,
    UNIQUE (crew_id, user_id, storage_key)
);
CREATE INDEX crew_file_grants_user ON crew_file_grants(user_id, crew_id);
