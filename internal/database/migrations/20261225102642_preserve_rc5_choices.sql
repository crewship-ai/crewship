-- The pre-migration capture only exists for choices still pending at upgrade.
-- Keep the final schema identical when installing from scratch or upgrading a
-- nightly that already ran one or more of the affected migrations.
CREATE TABLE IF NOT EXISTS _rc5_choices_v1 (
    version INTEGER NOT NULL, marker INTEGER NOT NULL, subject TEXT NOT NULL,
    PRIMARY KEY(version,marker,subject)
);

CREATE TABLE rc5_upgrade_report (
    version INTEGER PRIMARY KEY,
    preserved INTEGER NOT NULL DEFAULT 0,
    changed INTEGER NOT NULL DEFAULT 0
);

-- No capture means no inference. A marker with no subjects means that the
-- original installation had no narrower choices for this migration.
INSERT INTO rc5_upgrade_report(version)
SELECT version FROM _rc5_choices_v1 WHERE marker=1;

-- Compare actual migration effects before correction and again afterwards.
-- No identifiers remain in the report.
CREATE TEMP VIEW rc5_differences AS
SELECT c.version, c.subject FROM _rc5_choices_v1 c
JOIN workspace_artifact_creation_policy p ON p.workspace_id=c.subject
WHERE c.marker=0 AND c.version=20261224080000 AND p.chat_run_create_cap IS NULL
UNION ALL
SELECT c.version, c.subject FROM _rc5_choices_v1 c
JOIN agent_skills h ON h.agent_id=c.subject JOIN skills s ON s.id=h.skill_id
WHERE c.marker=0 AND c.version=20261224145858 AND s.slug='crewship-craft'
  AND s.vendor='crewship' AND s.source='BUNDLED' AND s.workspace_id IS NULL AND h.enabled=1
UNION ALL
SELECT c.version, c.subject FROM _rc5_choices_v1 c JOIN feature_flags f ON f.id=c.subject
WHERE c.marker=0 AND c.version IN (20261218140810,20261224120000,20261222010000,20261224100000)
  AND f.enabled=1;

UPDATE rc5_upgrade_report SET preserved=(
    SELECT count(*) FROM rc5_differences d WHERE d.version=rc5_upgrade_report.version
);

UPDATE workspace_artifact_creation_policy SET chat_run_create_cap=3
WHERE workspace_id IN (SELECT subject FROM rc5_differences WHERE version=20261224080000);

UPDATE feature_flags SET enabled=0
WHERE id IN (SELECT subject FROM rc5_differences WHERE version IN
    (20261218140810,20261224120000,20261222010000,20261224100000));

UPDATE rc5_upgrade_report SET changed=(
    SELECT count(*) FROM rc5_differences d WHERE d.version=rc5_upgrade_report.version
);
UPDATE rc5_upgrade_report SET preserved=preserved-changed;
DROP VIEW temp.rc5_differences;
DROP TABLE _rc5_choices_v1;
