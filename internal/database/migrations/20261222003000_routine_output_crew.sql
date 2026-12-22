-- The crew whose shared storage a routine's file output was read from. Reading
-- the file back requires access to that crew. NULL means the crew is unknown;
-- only a workspace OWNER or ADMIN can open such a file.
ALTER TABLE pipeline_run_artifacts ADD COLUMN crew_id TEXT REFERENCES crews(id) ON DELETE SET NULL;
CREATE INDEX idx_pipeline_run_artifacts_crew ON pipeline_run_artifacts(crew_id) WHERE crew_id IS NOT NULL;

-- Existing rows get a crew only where the record leaves no doubt. The routine's
-- current crew proves nothing (a routine can move to another crew), but the
-- server writes the crew it runs as into every start and resume of a run. A row
-- is filled when the original start is still recorded, every start names the
-- same crew, that crew is in the run's workspace, and the output was not
-- produced inside a called routine, which runs as its own crew.
-- Restated for restored bundles by replayRoutineOutputCrew.
UPDATE pipeline_run_artifacts SET crew_id = started.crew_id
FROM (
    SELECT r.id AS run_id, r.workspace_id AS workspace_id,
           MAX(COALESCE(json_extract(j.payload, '$.author_crew_id'), '')) AS crew_id
    FROM pipeline_runs r
    JOIN journal_entries j ON j.workspace_id = r.workspace_id AND j.run_id = r.id
    WHERE j.entry_type = 'pipeline.run.started' AND j.actor_type = 'orchestrator'
      AND EXISTS (SELECT 1 FROM pipeline_run_artifacts f WHERE f.run_id = r.id AND f.kind = 'file')
    GROUP BY r.id, r.workspace_id
    HAVING COUNT(DISTINCT COALESCE(json_extract(j.payload, '$.author_crew_id'), '')) = 1
       AND SUM(json_extract(j.payload, '$.resumed') IS NULL) > 0
) AS started
JOIN crews c ON c.id = started.crew_id AND c.workspace_id = started.workspace_id
WHERE pipeline_run_artifacts.run_id = started.run_id
  AND pipeline_run_artifacts.kind = 'file'
  AND pipeline_run_artifacts.crew_id IS NULL
  AND NOT EXISTS (
    SELECT 1 FROM pipeline_step_executions own
    JOIN pipeline_step_executions caller ON caller.run_id = own.run_id AND caller.kind = 'call_pipeline'
    WHERE own.id = pipeline_run_artifacts.step_execution_id
      AND substr(own.execution_path, 1, length(caller.execution_path) + 1) = caller.execution_path || '/');
