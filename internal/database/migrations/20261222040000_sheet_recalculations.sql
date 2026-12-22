-- What is known about the formula results of a Sheet's stored file: whether
-- they can be used, wait to be calculated, or could not be calculated.
--
-- A row is about one file of one page, found by its digest. It is derived from
-- that file and can be made again, so it is left out of backups.
--
-- attempts is raised before the work starts, so a file that takes the process
-- down is not tried forever. cells is a JSON list of the formulas without a
-- result, at most 10000 of them; kept is how many there are.
CREATE TABLE IF NOT EXISTS sheet_recalculations (
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    source_sha256 TEXT NOT NULL CHECK (length(source_sha256) = 64),
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    state         TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'current', 'incomplete', 'failed')),
    reason        TEXT NOT NULL DEFAULT '',
    cells         TEXT NOT NULL DEFAULT '[]',
    kept          INTEGER NOT NULL DEFAULT 0,
    attempts      INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    PRIMARY KEY (page_id, source_sha256)
);
CREATE INDEX IF NOT EXISTS idx_sheet_recalculations_pending ON sheet_recalculations(updated_at) WHERE state = 'pending';
CREATE INDEX IF NOT EXISTS idx_sheet_recalculations_workspace ON sheet_recalculations(workspace_id);
