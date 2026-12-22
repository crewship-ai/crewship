-- Which reader and engine made a result, so that one they could not read or
-- calculate is tried again after an upgrade. Empty for results from before.
ALTER TABLE sheet_recalculations ADD COLUMN evaluated_by TEXT NOT NULL DEFAULT '';
