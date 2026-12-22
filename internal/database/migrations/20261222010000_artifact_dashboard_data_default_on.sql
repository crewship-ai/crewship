-- Dashboard data becomes a supported default. 20261028085257 seeded the
-- artifact_dashboard_data flag off; this turns it on, but only where the row
-- is still exactly that untouched seed (the rule of 20261105094324):
--   * id 'ff_artifact_dashboard_data' — a flag an admin deleted and recreated
--     has a random id and is left alone, and a deleted flag stays deleted;
--   * updated_at = created_at — every admin change through the API, the CLI or
--     a manifest rewrites updated_at, so a flag an admin ever touched keeps
--     its value.
--   * artifact_interactive is off for the instance and for every workspace —
--     author code runs only where both flags are on, so this must not start
--     it anywhere: where an admin turned it on, Dashboard data stays as it is.
-- Workspace overrides (feature_flag_overrides) are not touched. Re-running the
-- statement is a no-op.
UPDATE feature_flags SET enabled=1
 WHERE id='ff_artifact_dashboard_data' AND key='artifact_dashboard_data' AND enabled=0 AND updated_at=created_at
   AND NOT EXISTS (SELECT 1 FROM feature_flags i WHERE i.key='artifact_interactive'
    AND (i.enabled<>0 OR EXISTS (SELECT 1 FROM feature_flag_overrides o WHERE o.flag_id=i.id AND o.enabled<>0)));
