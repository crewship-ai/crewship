-- Where a chat attachment moved to the blob store used to live (#5826).
--
-- The administrator migration copies an older chat attachment out of the
-- agent's output tree and switches the row to its blob; the copy in the tree
-- stays until a separate, approved step removes it. Deleting the attachment
-- must remove that copy too, so the row keeps the key it was moved from.
-- NULL for every row that never lived in the output tree.
ALTER TABLE attachments ADD COLUMN legacy_output_key TEXT;
