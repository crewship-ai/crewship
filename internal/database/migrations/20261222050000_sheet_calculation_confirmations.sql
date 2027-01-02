-- A person's decision to edit a Sheet although some of its formulas have no
-- calculated result. It holds for the page and for what the person was shown:
-- the reason, and for formulas the exact cells. Another reason or another cell
-- asks again.
CREATE TABLE IF NOT EXISTS sheet_calculation_confirmations (
    page_id      TEXT PRIMARY KEY REFERENCES pages(id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    reason       TEXT NOT NULL,
    cells        TEXT NOT NULL DEFAULT '[]',
    kept         INTEGER NOT NULL DEFAULT 0,
    created_at   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sheet_calculation_confirmations_workspace ON sheet_calculation_confirmations(workspace_id);
CREATE INDEX IF NOT EXISTS idx_sheet_calculation_confirmations_user ON sheet_calculation_confirmations(user_id);
