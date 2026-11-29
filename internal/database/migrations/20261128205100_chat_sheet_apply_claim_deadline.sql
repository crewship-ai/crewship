-- Only native MCP claims are fenced by a deadline. Legacy audit rows stay NULL.
ALTER TABLE chat_sheet_apply_audits ADD COLUMN claim_until INTEGER;
