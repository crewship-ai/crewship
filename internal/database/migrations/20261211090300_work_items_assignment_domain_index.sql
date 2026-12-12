-- Assignment lookups ask "does this assignment have a work item?" by domain_id,
-- once per assignment: the claim's live slot count (under the writer lock), the
-- legacy pump and its probe, the RUNNING recovery sweeps and the issue hold.
-- None of them says replay_of IS NULL, so the partial unique
-- idx_work_assignment_domain cannot serve them, and each lookup read every
-- work item of the workspace, or the whole table when no workspace is given.
--
-- domain_id leads so the lookups that do not name a workspace use it too.
CREATE INDEX IF NOT EXISTS idx_work_items_assignment_domain
    ON work_items(domain_id, workspace_id)
    WHERE source = 'assignment' AND domain_kind = 'assignment';
