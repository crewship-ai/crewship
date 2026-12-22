-- Small prepared previews of artifact content (a Sheet's first cells), drawn
-- by the browser on a card. Derived data: every row can be made again from the
-- stored version, so it is left out of backups.
--
-- A row is found by the digest of the bytes it was made from, inside one
-- workspace. The digest never grants anything: the only reader is the page's
-- preview route, which checks the page and picks the version first. page_id is
-- where the worker reads those bytes; the row goes with that page.
--
-- attempts is raised before the work starts, so a file that takes the process
-- down is not tried forever.
CREATE TABLE IF NOT EXISTS content_previews (
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    source_sha256 TEXT NOT NULL CHECK (length(source_sha256) = 64),
    renderer      TEXT NOT NULL,
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    state         TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'ready', 'unsupported', 'failed')),
    reason        TEXT NOT NULL DEFAULT '',
    body          TEXT NOT NULL DEFAULT '' CHECK (length(CAST(body AS BLOB)) <= 65536),
    attempts      INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    PRIMARY KEY (workspace_id, source_sha256, renderer)
);
CREATE INDEX IF NOT EXISTS idx_content_previews_page ON content_previews(page_id);
CREATE INDEX IF NOT EXISTS idx_content_previews_pending ON content_previews(updated_at) WHERE state = 'pending';
