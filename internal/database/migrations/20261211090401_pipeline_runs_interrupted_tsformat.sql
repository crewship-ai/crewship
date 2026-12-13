-- Interrupting a routine run on restart, and every run status update, wrote
-- pipeline_runs.ended_at and updated_at with datetime('now','subsec'), the
-- space form "2026-12-10 08:00:00.123". Every other writer, and every reader
-- that compares these columns as strings, uses the fixed-width tsformat
-- "2026-12-10T08:00:00.123000000Z". The space form failed to parse, so an
-- interrupted run lost its end time, and it sorted before any tsformat value
-- of the same day, so chain activity picked the wrong latest run.
--
-- The writers now bind tsformat. This rewrites the rows already on disk.
-- strftime's %f is "SS.SSS", so six padded zeros give the 9-digit fraction.
-- Only space-form values match the WHERE, so a re-run changes nothing.
UPDATE pipeline_runs
SET ended_at = strftime('%Y-%m-%dT%H:%M:%f', ended_at) || '000000Z'
WHERE ended_at LIKE '____-__-__ __:__:__%'
  AND strftime('%Y-%m-%dT%H:%M:%f', ended_at) IS NOT NULL;

UPDATE pipeline_runs
SET updated_at = strftime('%Y-%m-%dT%H:%M:%f', updated_at) || '000000Z'
WHERE updated_at LIKE '____-__-__ __:__:__%'
  AND strftime('%Y-%m-%dT%H:%M:%f', updated_at) IS NOT NULL;
