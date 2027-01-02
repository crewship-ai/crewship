-- An engine refusal has structural evidence but never a saved version receipt.
ALTER TABLE chat_sheet_apply_audits ADD COLUMN failure_receipt BLOB
    CHECK (failure_receipt IS NULL OR (state IN ('refused', 'retryable') AND length(failure_receipt) BETWEEN 1 AND 4096));
