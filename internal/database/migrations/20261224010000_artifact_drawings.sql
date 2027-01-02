-- DXF drawings attached to artifact versions, plotted as PDF for readers
-- without CAD. Derived data: every row can be made again from the attached
-- file, so it is left out of backups.
--
-- A row belongs to one page, the digest of the file it was made from and the
-- renderer that made it. A ready row stays when the renderer changes, so what
-- a reader has seen, and what somebody approved, does not change by itself.
-- No digest here grants anything: a reader's right to the version and its file
-- is checked first.
--
-- attempts is raised before the work starts, so a file that takes the process
-- down is not tried forever.
CREATE TABLE IF NOT EXISTS artifact_drawings (
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    source_sha256 TEXT NOT NULL CHECK (length(source_sha256) = 64),
    renderer      TEXT NOT NULL,
    state         TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'ready', 'refused')),
    reason        TEXT NOT NULL DEFAULT '',
    detail_json   TEXT NOT NULL DEFAULT '[]',
    attempts      INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    pages         INTEGER NOT NULL DEFAULT 0,
    missing_json  TEXT NOT NULL DEFAULT '{}',
    unchecked     INTEGER NOT NULL DEFAULT 0,
    pdf_sha256    TEXT NOT NULL DEFAULT '',
    pdf_bytes     INTEGER NOT NULL DEFAULT 0,
    pdf           BLOB CHECK (pdf IS NULL OR length(pdf) <= 8388608),
    PRIMARY KEY (workspace_id, page_id, source_sha256, renderer),
    CHECK ((state = 'ready') = (pdf IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS idx_artifact_drawings_page ON artifact_drawings(page_id);
CREATE INDEX IF NOT EXISTS idx_artifact_drawings_pending ON artifact_drawings(updated_at) WHERE state = 'pending';
CREATE INDEX IF NOT EXISTS idx_artifact_drawings_size ON artifact_drawings(workspace_id, pdf_bytes);
