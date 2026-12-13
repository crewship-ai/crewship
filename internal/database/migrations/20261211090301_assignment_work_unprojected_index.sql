-- The assignment projection flush runs on every dispatcher pass (each 2 s tick
-- and each hint) and asks for terminal assignment work whose result has not
-- been written back. Nothing indexed work_projected_at, so the flush scanned
-- every work item on every pass for a result that is almost always empty.
--
-- The index holds only unprojected assignments, in the flush's order, so the
-- flush walks that short list and probes each one's work item by domain
-- (idx_work_items_assignment_domain).
CREATE INDEX IF NOT EXISTS idx_assignments_work_unprojected
    ON assignments(COALESCE(work_projection_attempted_at, created_at), id)
    WHERE work_projected_at IS NULL;

-- Terminal assignments that finished before the work queue owned assignments
-- have no work item to project, so work_projected_at stayed NULL and they would
-- sit in the index above for good, walked by every flush. Stamp them. The flush
-- and the projection both require a work item, so neither ever reads these
-- rows; the stamp only takes them out of the index. Idempotent: a stamped row
-- no longer matches. Touches only terminal assignments without a work item,
-- each found through idx_work_items_assignment_domain.
UPDATE assignments
   SET work_projected_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
 WHERE work_projected_at IS NULL
   AND status IN ('COMPLETED', 'FAILED', 'CANCELLED')
   AND NOT EXISTS (
     SELECT 1 FROM work_items w
      WHERE w.source = 'assignment' AND w.domain_kind = 'assignment'
        AND w.domain_id = assignments.id AND w.workspace_id = assignments.workspace_id);
