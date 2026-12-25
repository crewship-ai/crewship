-- Agent access modes for artifacts become a supported default. 20261113180124
-- seeded the artifact_agent_access_modes flag off; this turns it on, but only
-- where the row is still exactly that untouched seed (the rule of
-- 20261105094324):
--   * id 'ff_artifact_agent_access_modes' — a flag an admin deleted and
--     recreated has a random id and is left alone, and a deleted flag stays
--     deleted;
--   * updated_at = created_at — every admin change through the API, the CLI or
--     a manifest rewrites updated_at, so a flag an admin ever touched keeps
--     its value.
-- Workspace overrides (feature_flag_overrides) are not touched. Re-running the
-- statement is a no-op.
UPDATE feature_flags SET enabled=1
 WHERE id='ff_artifact_agent_access_modes' AND key='artifact_agent_access_modes' AND enabled=0 AND updated_at=created_at;
