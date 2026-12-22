-- Who started the routine a recorded run belongs to. Every access of such a run
-- also needs this person's own access to the artifact. NULL for a webhook or a
-- schedule, and for a routine run recorded before this column: that one reaches
-- nothing more and ends within two hours. There is no foreign key on purpose:
-- a person who is gone has no access, so the run has none either.
ALTER TABLE artifact_unattended_runs ADD COLUMN started_by_user_id TEXT;
DROP TRIGGER artifact_unattended_runs_immutable;
CREATE TRIGGER artifact_unattended_runs_immutable BEFORE UPDATE ON artifact_unattended_runs
WHEN OLD.ended_at IS NOT NULL OR NEW.ended_at IS NULL
 OR NEW.run_id IS NOT OLD.run_id OR NEW.workspace_id IS NOT OLD.workspace_id
 OR NEW.crew_id IS NOT OLD.crew_id OR NEW.agent_id IS NOT OLD.agent_id
 OR NEW.trigger_type IS NOT OLD.trigger_type OR NEW.source_ref IS NOT OLD.source_ref
 OR NEW.capability_sha256 IS NOT OLD.capability_sha256 OR NEW.created_at IS NOT OLD.created_at
 OR NEW.expires_at IS NOT OLD.expires_at OR NEW.started_by_user_id IS NOT OLD.started_by_user_id
BEGIN SELECT RAISE(ABORT,'unattended run is immutable except its end'); END;
