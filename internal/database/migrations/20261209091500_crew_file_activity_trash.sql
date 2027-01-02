-- Who did what with a crew's files, from which door (docs/specs/crew-files.md).
-- Agent writes are in the run journal (file.written); this holds what people
-- and scripts did through the file API.
CREATE TABLE crew_file_events (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    crew_id TEXT NOT NULL REFERENCES crews(id) ON DELETE CASCADE,
    action TEXT NOT NULL,
    path TEXT NOT NULL,
    to_path TEXT,
    actor_user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    source TEXT NOT NULL,
    idempotency_key TEXT,
    status INTEGER,
    response TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);
CREATE INDEX crew_file_events_crew ON crew_file_events(crew_id, created_at);
CREATE UNIQUE INDEX crew_file_events_idempotency ON crew_file_events(crew_id, actor_user_id, idempotency_key)
WHERE idempotency_key IS NOT NULL;

-- What was moved to a crew's trash, and from where. The bytes sit in the
-- tree's own .trash folder until restored or purged.
CREATE TABLE crew_file_trash (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    crew_id TEXT NOT NULL REFERENCES crews(id) ON DELETE CASCADE,
    original_path TEXT NOT NULL,
    trash_path TEXT NOT NULL,
    name TEXT NOT NULL,
    is_dir INTEGER NOT NULL DEFAULT 0,
    size INTEGER NOT NULL DEFAULT 0,
    deleted_by TEXT REFERENCES users(id) ON DELETE SET NULL,
    deleted_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);
CREATE INDEX crew_file_trash_crew ON crew_file_trash(crew_id, deleted_at);
