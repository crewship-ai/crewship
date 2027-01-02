-- A routine's run list and the purge on resurrecting a deleted routine find
-- journal entries by payload.pipeline_id. No index covered it, so the run list
-- read every journal entry of the workspace when the routine had fewer
-- matching entries than the page size, and the purge read the whole table.
--
-- Payloads are free text, so the json_valid guard is required: without it an
-- entry with a malformed payload could not be inserted. Entries without a
-- pipeline_id are left out to keep the index small.
CREATE INDEX IF NOT EXISTS idx_journal_ws_pipeline_ts
    ON journal_entries(workspace_id, json_extract(payload, '$.pipeline_id'), ts)
    WHERE json_valid(payload) AND json_extract(payload, '$.pipeline_id') IS NOT NULL;
