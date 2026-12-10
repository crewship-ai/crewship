-- The inbox and journal read filters look up the host's source markers once per
-- row. Without these indexes each lookup reads every marker in the workspace.
--
-- Refs are free text, so the json_valid guard is required: without it a marker
-- with malformed refs could not be inserted.
--
-- The question marker needs two indexes because SQLite matches an index to a
-- comparison by its type conversion. Journal refs compare JSON to JSON, with no
-- conversion. An inbox source_id is a TEXT column and compares as text.
CREATE INDEX IF NOT EXISTS idx_journal_question_marker
    ON journal_entries(workspace_id, json_extract(refs, '$.escalation_id'))
    WHERE entry_type = 'escalation.source_classified' AND actor_type = 'system' AND json_valid(refs);

CREATE INDEX IF NOT EXISTS idx_journal_question_marker_text
    ON journal_entries(workspace_id, CAST(json_extract(refs, '$.escalation_id') AS TEXT))
    WHERE entry_type = 'escalation.source_classified' AND actor_type = 'system' AND json_valid(refs);

CREATE INDEX IF NOT EXISTS idx_journal_approval_marker
    ON journal_entries(workspace_id, json_extract(refs, '$.approval_id'))
    WHERE entry_type = 'approval.source_retired' AND actor_type = 'system' AND json_valid(refs);
