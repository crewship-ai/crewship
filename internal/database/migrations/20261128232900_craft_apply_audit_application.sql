-- Existing Sheet receipts retain their original application and request scope.
ALTER TABLE chat_sheet_apply_audits
    ADD COLUMN application TEXT NOT NULL DEFAULT 'gridcraft'
    CHECK (application IN ('gridcraft', 'wordcraft'));
