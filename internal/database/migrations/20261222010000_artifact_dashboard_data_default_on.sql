-- Dashboard data becomes a supported default. 20261028085257 seeded the
-- artifact_dashboard_data flag off; this turns it on, but only where the row
-- is still exactly that untouched seed (the rule of 20261105094324):
--   * id 'ff_artifact_dashboard_data' — a flag an admin deleted and recreated
--     has a random id and is left alone, and a deleted flag stays deleted;
--   * updated_at = created_at — every admin change through the API, the CLI or
--     a manifest rewrites updated_at, so a flag an admin ever touched keeps
--     its value.
-- Workspace overrides (feature_flag_overrides) are not touched. Re-running the
-- statement is a no-op.
UPDATE feature_flags SET enabled=1
 WHERE id='ff_artifact_dashboard_data' AND key='artifact_dashboard_data' AND enabled=0 AND updated_at=created_at;
