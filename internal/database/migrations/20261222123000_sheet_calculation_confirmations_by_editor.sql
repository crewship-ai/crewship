-- A person's decision about a Sheet with formulas Crewship cannot calculate
-- now belongs to that person, to the exact file, to one purpose (edit it, or
-- share this version) and to the editor they decided in. A decision for the
-- whole page says none of that, so the earlier ones are not kept and the Sheet
-- asks again.
DROP TABLE sheet_calculation_confirmations;
CREATE TABLE sheet_calculation_confirmations (
    page_id       TEXT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    editor        TEXT NOT NULL,
    purpose       TEXT NOT NULL CHECK (purpose IN ('edit', 'share')),
    source_sha256 TEXT NOT NULL,
    version       INTEGER NOT NULL,
    cells         TEXT NOT NULL DEFAULT '[]',
    kept          INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL,
    PRIMARY KEY (page_id, user_id, editor, purpose)
);
CREATE INDEX idx_sheet_calculation_confirmations_workspace ON sheet_calculation_confirmations(workspace_id);
CREATE INDEX idx_sheet_calculation_confirmations_user ON sheet_calculation_confirmations(user_id);
