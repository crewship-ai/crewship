package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// Restore replay for SQL-file migrations.
//
// A migration that transforms existing rows (an UPDATE backfill, an
// INSERT…SELECT, a DELETE repair) only reaches the rows that exist when it
// runs. A workspace bundle written before that migration carries rows in the
// old shape, and restoring it into a newer instance inserts them AFTER the
// migration already ran there. Without a replay the restored copy ends up
// different from what an in-place upgrade of the same data would have
// produced: approvals missing, revoked grants back.
//
// A Go migration can carry a restoreBackfill hook. A .sql file cannot, so the
// replays for file migrations live here, keyed by version. Unlike
// restoreBackfill hooks, a replay is SCOPED: it receives the ids of the
// workspaces the restore just wrote and must not touch rows outside them. A
// restore into a live instance must not re-run a data migration over
// workspaces that were never part of the bundle.
//
// # Contract
//
//   - Scoped: every statement filters on the given workspace ids. An empty
//     list is a no-op. Repairs of imported data also filter by the SQLite
//     rowids collected in this transaction, including on partial retries.
//   - Idempotent: a restore that fails after a replay committed is re-run,
//     and the replay runs again over the same rows. Use conditional updates
//     (`WHERE col IS NULL`), INSERT OR IGNORE, and deletes whose condition
//     the delete itself falsifies.
//   - Same result as the migration: a replay restates the migration's
//     transform with the workspace filter added. When the two drift, the
//     restored copy and the upgraded copy drift too.
//
// The caller (internal/backup) runs the replay for every version the target
// has applied and the bundle's manifest does not list, in version order,
// inside the restore transaction. The scope is a workspace, which on a plain
// restore is live and also holds the target's own rows; the caller keeps
// the target's own rows out of the replays that approve something.
//
// TestFileMigrationsWithDMLDeclareRestoreReplay keeps this list honest: a new
// file migration that rewrites rows must either register a replay here or be
// exempted there with a reason.

// RestoreReplayScope lives only inside one restore transaction. SQLite rowids
// identify successful inserts even for composite keys and remapped IDs. The
// data repairs below must leave existing rows in the same workspace alone.
type RestoreReplayScope struct {
	WorkspaceIDs []string
	Inserted     map[string][]int64
}

// NewRestoreReplayScope tracks only tables needed by pending data repairs.
// All tracked tables are SQLite rowid tables, including credential_crews.
func NewRestoreReplayScope(workspaceIDs []string, versions []int) RestoreReplayScope {
	scope := RestoreReplayScope{WorkspaceIDs: workspaceIDs, Inserted: make(map[string][]int64)}
	for _, v := range versions {
		switch v {
		case 20261211090100:
			scope.Inserted["missions"] = nil
		case 20261211090200:
			scope.Inserted["escalations"] = nil
		case 20261211090301:
			scope.Inserted["assignments"] = nil
		case 20261211090401:
			scope.Inserted["pipeline_runs"] = nil
		case 20261211100200:
			for _, table := range []string{"agent_credentials", "credential_bindings", "credential_crews", "agent_mcp_bindings"} {
				scope.Inserted[table] = nil
			}
		case 20261225021448:
			scope.Inserted["pipelines"] = nil
		case 20261222003000:
			scope.Inserted["pipeline_run_artifacts"] = nil
		case 20261224080000:
			scope.Inserted["workspace_artifact_creation_policy"] = nil
		case 20261224145858, agentsWithoutRunLimitVersion:
			scope.Inserted["agents"] = nil
		case 20261228094048:
			scope.Inserted["composio_settings"] = nil
			scope.Inserted["credentials"] = nil
		case composioOwnKeysVersion:
			for _, table := range []string{"composio_settings", "credentials", "workspace_mcp_servers", "agent_mcp_bindings"} {
				scope.Inserted[table] = nil
			}
		case privateArtifactGroupChatsVersion:
			scope.Inserted["chats"] = nil
		case invitationApprovalVersion:
			scope.Inserted["workspace_invitations"] = nil
		}
	}
	return scope
}

// runInserted binds the workspace list and the inserted rowids separately.
// An ignored insert never supplies a rowid, even on a unique-key collision.
func (s RestoreReplayScope) runInserted(ctx context.Context, tx *sql.Tx, table string, statements ...string) error {
	rows := s.Inserted[table]
	if len(rows) == 0 {
		return nil
	}
	workspaces, ok, err := workspaceScopeJSON(s.WorkspaceIDs)
	if err != nil || !ok {
		return err
	}
	ids, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	for _, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt, workspaces, string(ids)); err != nil {
			return fmt.Errorf("restore replay for inserted %s: %w", table, err)
		}
	}
	return nil
}

// RestoreReplayFunc re-applies one file migration's data transform to the
// rows a restore just wrote, limited to the given workspaces.
type RestoreReplayFunc func(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error

// restoreReplays maps a file migration's version to its scoped replay.
var restoreReplays = map[int]RestoreReplayFunc{
	20261119163553: replayRetirePageGrantsOfGoneOwnerCrews,
	20261119175019: replayRevokeDeletedAgentCredentialGrants,
	20261205151434: replayMCPBindingCredentialApproval,
	20261205185757: replayRoutineHTTPCredentialApprovals,
	20261211090100: replayMissionsResumingToFailed,
	20261211090200: replayEscalationCreatedAtRFC3339,
	20261211090301: replayStampUnprojectableAssignments,
	20261211090401: replayPipelineRunsInterruptedTSFormat,
	20261211100200: replayDeletedCredentialBindings,
	20261217183356: replaySkillWorkspaceOwner,
	20261222003000: replayRoutineOutputCrew,
	20261224080000: replayChatRunCreateCap,
	20261224145858: replayCraftSkillForExistingAgents,
	20261225021448: replayRoutineVersionApprovals,
	20261228094048: replayComposioManagedCredential,

	privateArtifactGroupChatsVersion: replayPrivateArtifactGroupChats,
	composioOwnKeysVersion:           replayComposioOwnKeys,
	invitationApprovalVersion:        replayWithdrawInvitations,
	agentsWithoutRunLimitVersion:     replayAgentsWithoutRunLimit,
}

// 20270102095400_agents_without_run_limit
const agentsWithoutRunLimitVersion = 20270102095400

// replayAgentsWithoutRunLimit repeats the migration for the agents a restore
// inserted from an older bundle, where 1800 still stood for "nothing chosen".
func replayAgentsWithoutRunLimit(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return scope.runInserted(ctx, tx, "agents", `UPDATE agents SET timeout_seconds = 0
 WHERE timeout_seconds = 1800 AND workspace_id IN (SELECT value FROM json_each(?1)) AND rowid IN (SELECT value FROM json_each(?2))`)
}

// Only link a restored settings row to a credential inserted by the same restore.
func replayComposioManagedCredential(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	if len(scope.Inserted["credentials"]) == 0 || len(scope.Inserted["composio_settings"]) == 0 {
		return nil
	}
	workspaces, ok, err := workspaceScopeJSON(scope.WorkspaceIDs)
	if !ok || err != nil {
		return err
	}
	settings, err := json.Marshal(scope.Inserted["composio_settings"])
	if err != nil {
		return err
	}
	ids, err := json.Marshal(scope.Inserted["credentials"])
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE composio_settings SET managed_credential_id = (
    SELECT c.id FROM credentials c JOIN credential_audit ca ON ca.credential_id = c.id
    WHERE c.workspace_id = composio_settings.workspace_id AND ca.workspace_id = c.workspace_id
      AND c.rowid IN (SELECT value FROM json_each(?3)) AND c.name = 'composio-managed-key' AND c.deleted_at IS NULL AND ca.event_type = 'COMPOSIO_COPY'
)
WHERE managed_credential_id IS NULL AND workspace_id IN (SELECT value FROM json_each(?1)) AND rowid IN (SELECT value FROM json_each(?2))`, workspaces, string(settings), string(ids))
	return err
}

const invitationApprovalVersion = 20261227200000

// replayWithdrawInvitations restates 20261227200000_invitation_approval for
// invitations from an older bundle: the people who ran the workspace were
// handed their codes. Invitations the target had stay open.
func replayWithdrawInvitations(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return scope.runInserted(ctx, tx, "workspace_invitations", `UPDATE workspace_invitations SET token = CASE WHEN token LIKE 'revoked:%' THEN token ELSE 'revoked:upgrade:' || id END, expires_at='1970-01-01T00:00:00Z'
		WHERE accepted_at IS NULL
		  AND workspace_id IN (SELECT value FROM json_each(?1)) AND rowid IN (SELECT value FROM json_each(?2))`)
}

// replayRoutineVersionApprovals restates the backfill of
// 20261225021448_routine_version_approvals for the routines a restore just
// inserted from an older bundle: their live version runs as after an upgrade,
// every other version waits for an approval. Routines the target had stay as
// they are.
func replayRoutineVersionApprovals(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return scope.runInserted(ctx, tx, "pipelines", `INSERT OR IGNORE INTO routine_version_approvals
		    (pipeline_id, workspace_id, version, definition_hash, author_crew_id, decision, approved_by, approved_at)
		SELECT id, workspace_id, COALESCE((SELECT v.version FROM pipeline_versions v
				WHERE v.pipeline_id = pipelines.id AND v.definition_hash = pipelines.definition_hash
				  AND v.authority_fingerprint = pipelines.publication_authority_fingerprint), head_version),
		       definition_hash, COALESCE(author_crew_id, ''), 'before_approvals', NULL, strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		FROM pipelines
		WHERE workspace_id IN (SELECT value FROM json_each(?1)) AND rowid IN (SELECT value FROM json_each(?2))
		  AND deleted_at IS NULL AND COALESCE(status, 'active') = 'active'`)
}

// RestoreReplayFor returns the scoped restore replay registered for the given
// migration version, or nil when the migration needs none.
func RestoreReplayFor(version int) RestoreReplayFunc {
	return restoreReplays[version]
}

// workspaceScopeJSON encodes the workspace ids as the JSON array the replay
// statements read through json_each(?1). One bound parameter, whatever the
// number of workspaces.
func workspaceScopeJSON(workspaceIDs []string) (string, bool, error) {
	ids := make([]string, 0, len(workspaceIDs))
	for _, id := range workspaceIDs {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return "", false, nil
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return "", false, fmt.Errorf("encode workspace scope: %w", err)
	}
	return string(b), true, nil
}

func runScopedReplay(ctx context.Context, tx *sql.Tx, version int, workspaceIDs []string, statements ...string) error {
	scope, ok, err := workspaceScopeJSON(workspaceIDs)
	if err != nil || !ok {
		return err
	}
	for i, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt, scope); err != nil {
			return fmt.Errorf("restore replay v%d statement %d: %w", version, i+1, err)
		}
	}
	return nil
}

// Legacy bundles store the limit in one column. Keep even an ambiguous
// three on newly inserted policies. Existing destination choices stay intact.
func replayChatRunCreateCap(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return scope.runInserted(ctx, tx, "workspace_artifact_creation_policy",
		`UPDATE workspace_artifact_creation_policy SET chat_run_create_cap=chat_run_create_limit
 WHERE chat_run_create_cap IS NULL AND workspace_id IN (SELECT value FROM json_each(?1))
 AND rowid IN (SELECT value FROM json_each(?2))`)
}

// replayRetirePageGrantsOfGoneOwnerCrews restates the one-time sweep of
// 20261119163553_page_owner_crew_deleted: a live page grant whose issuer held
// standing only through the page's owning crew, and that crew is deleted or
// sits in another workspace, is retired. A bundle from before that migration
// can carry such a grant unretired; restored as-is it would keep granting
// access on a newer instance where an in-place upgrade retired it.
//
// The view page_grant_verdicts already reads ownership the new way on the
// target, so the restated statement is the migration's own, limited to pages
// of the restored workspaces.
//
// Scope: pages in a restored workspace. Idempotent: a retired grant no longer
// matches `retired_at IS NULL`, so a second run changes nothing, and the
// retirement trigger records each grant in page_grant_retired_issuances once.
func replayRetirePageGrantsOfGoneOwnerCrews(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return runScopedReplay(ctx, tx, 20261119163553, scope.WorkspaceIDs,
		`UPDATE page_grants SET retired_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		 WHERE rowid IN (SELECT v.grant_rowid FROM page_grant_verdicts v
		                   JOIN pages p ON p.id = v.page_id
		                   JOIN crews oc ON oc.id = p.owner_crew_id
		                  WHERE v.retired_at IS NULL AND v.issuer_standing = 0
		                    AND (oc.deleted_at IS NOT NULL OR oc.workspace_id <> p.workspace_id)
		                    AND p.workspace_id IN (SELECT value FROM json_each(?1)))`,
	)
}

// replayRevokeDeletedAgentCredentialGrants restates
// 20261119175019_revoke_deleted_agent_credential_grants: grants held by a
// tombstoned (or vanished) agent are removed, each with a REVOKE audit row on
// a credential that still exists. A bundle from before #5529 carries those
// grants; restored as-is they count in `credential list`, cannot be
// unassigned, and follow the agent if it is ever revived.
//
// Scope: a grant whose credential or agent belongs to a restored workspace.
// Idempotent: once the grants are gone both statements match nothing, so a
// second run writes no second audit row.
func replayRevokeDeletedAgentCredentialGrants(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return runScopedReplay(ctx, tx, 20261119175019, scope.WorkspaceIDs,
		`INSERT INTO credential_audit
		    (id, credential_id, workspace_id, event_type, agent_id, metadata_json, occurred_at)
		SELECT 'c' || lower(hex(randomblob(12))),
		       ac.credential_id,
		       cr.workspace_id,
		       'REVOKE',
		       a.id,
		       json_object(
		           'reason', 'agent_deleted_repair',
		           'grant_source', 'explicit',
		           'assignment_id', ac.id,
		           'agent_id', ac.agent_id,
		           'env_var_name', ac.env_var_name,
		           'expires_at', ac.expires_at,
		           'lease_source', ac.lease_source,
		           'agent_deleted_at', a.deleted_at,
		           'restored', 1),
		       strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
		  FROM agent_credentials ac
		  JOIN credentials cr ON cr.id = ac.credential_id
		  LEFT JOIN agents a ON a.id = ac.agent_id
		 WHERE (a.id IS NULL OR a.deleted_at IS NOT NULL)
		   AND (cr.workspace_id IN (SELECT value FROM json_each(?1))
		        OR a.workspace_id IN (SELECT value FROM json_each(?1)))`,
		`DELETE FROM agent_credentials
		 WHERE NOT EXISTS (SELECT 1 FROM agents a
		                    WHERE a.id = agent_credentials.agent_id AND a.deleted_at IS NULL)
		   AND (credential_id IN (SELECT c.id FROM credentials c
		                           WHERE c.workspace_id IN (SELECT value FROM json_each(?1)))
		        OR agent_id IN (SELECT a.id FROM agents a
		                         WHERE a.workspace_id IN (SELECT value FROM json_each(?1))))`,
	)
}

// replayMCPBindingCredentialApproval restates the backfill of
// 20261205151434_mcp_binding_credential_approval on restored bindings: a
// bundle from before it lands every credential_approved_by NULL, which the MCP
// gateway then refuses, while an in-place upgrade marked the same bindings
// 'legacy' or 'legacy-composio'.
//
// Scope: bindings of agents in a restored workspace whose approval is still
// NULL. The migration ran over a column it had just added, so every row was
// NULL; here only NULL rows are candidates, so an approval or a deliberate
// re-save is never overwritten and a second run changes nothing. The UPDATE
// itself also marks NULL bindings the target workspace already had before the
// restore; the restore caller records those first and sets them back to NULL
// afterwards (restoreReplayGuard in internal/backup), so only rows the bundle
// brought in keep the marker. Do not call this replay without that guard.
func replayMCPBindingCredentialApproval(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return runScopedReplay(ctx, tx, 20261205151434, scope.WorkspaceIDs,
		`UPDATE agent_mcp_bindings
		SET credential_approved_by = CASE
		        WHEN mcp_server_id IN (SELECT id FROM workspace_mcp_servers WHERE COALESCE(icon, '') = 'composio')
		         AND credential_id IN (SELECT id FROM credentials WHERE name = 'composio-managed-key')
		        THEN 'legacy-composio'
		        ELSE 'legacy'
		    END
		WHERE credential_approved_by IS NULL
		  AND agent_id IN (SELECT a.id FROM agents a WHERE a.workspace_id IN (SELECT value FROM json_each(?1)))
		  AND COALESCE(credential_id, '') <> ''
		  AND mcp_server_scope = 'workspace'
		  AND credential_id IN (
		      SELECT c.id FROM credentials c
		      WHERE COALESCE(c.sensitivity, '') <> 'SEALED'
		        AND COALESCE(c.type, '') NOT IN ('PROVIDER_LOGIN', 'AI_CLI_TOKEN')
		        AND COALESCE(c.provider, '') NOT GLOB '*[^ -~]*'
		        AND NOT (COALESCE(c.type, '') = 'API_KEY'
		                 AND UPPER(TRIM(COALESCE(c.provider, ''))) IN (
		                     'ANTHROPIC', 'OPENAI', 'GOOGLE', 'CURSOR', 'FACTORY', 'XAI', 'GROQ',
		                     'OPENROUTER', 'DEEPSEEK', 'MOONSHOT', 'ZAI', 'MINIMAX', 'OPENCODE',
		                     'OPENCODE_GO', 'ZAI_CODING_PLAN', 'AWS_BEDROCK',
		                     'AMAZON-BEDROCK', 'AWS-BEDROCK', 'OPENCODE-GO', 'ZAI-CODING-PLAN'))
		  )`,
	)
}

// replayRoutineHTTPCredentialApprovals restates the backfill of
// 20261205185757_routine_http_credential_approvals on restored routines: a
// bundle from before it has no routine_http_credential_approvals rows at all,
// so every http credential step of a restored routine is refused at delivery,
// while an in-place upgrade approved the steps of OWNER/ADMIN-authored
// versions.
//
// Scope: routines of a restored workspace that have no approval row yet. A
// routine that already has one was approved under the current rules (by an
// admin save or by an earlier run of this replay) and is left alone, so this
// never widens what an admin approved. INSERT OR IGNORE keeps a second run a
// no-op.
func replayRoutineHTTPCredentialApprovals(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return runScopedReplay(ctx, tx, 20261205185757, scope.WorkspaceIDs,
		`WITH steps AS (
		    SELECT p.id AS pipeline_id, p.workspace_id, COALESCE(p.author_crew_id, '') AS author_crew_id,
		           TRIM(json_extract(t.value, '$.credential_ref.type')) AS ref,
		           json_extract(t.value, '$.url') AS url_template,
		           COALESCE(json_extract(t.value, '$.credential_ref.inject_as'), '') AS inject_as,
		           COALESCE(json_extract(t.value, '$.credential_ref.header_name'), '') AS header_name,
		           COALESCE(json_extract(t.value, '$.credential_ref.query_name'), '') AS query_name,
		           v.definition_hash, v.author_id
		    FROM pipeline_versions v
		    JOIN pipelines p ON p.id = v.pipeline_id
		    JOIN workspace_members m ON m.workspace_id = p.workspace_id AND m.user_id = v.author_id AND m.role IN ('OWNER', 'ADMIN')
		    JOIN json_tree(CASE WHEN json_valid(v.definition_json) THEN v.definition_json ELSE '{}' END) t
		    WHERE v.author_type = 'user'
		      AND p.workspace_id IN (SELECT value FROM json_each(?1))
		      AND NOT EXISTS (SELECT 1 FROM routine_http_credential_approvals ap WHERE ap.pipeline_id = p.id)
		      AND t.type = 'object'
		      AND json_type(t.value, '$.url') = 'text'
		      AND json_type(t.value, '$.credential_ref.type') = 'text'
		      AND TRIM(json_extract(t.value, '$.credential_ref.type')) <> ''
		),
		resolved AS (
		    SELECT s.*, (
		        SELECT c.id FROM credentials c
		        WHERE c.workspace_id = s.workspace_id
		          AND CASE WHEN LOWER(SUBSTR(s.ref, 1, 5)) = 'name.' AND LENGTH(TRIM(SUBSTR(s.ref, 6))) > 0
		                   THEN c.name = TRIM(SUBSTR(s.ref, 6))
		                   ELSE UPPER(c.type) = UPPER(s.ref) END
		          AND UPPER(COALESCE(c.provider, '')) NOT IN ('AWS_BEDROCK', 'OPENAI_COMPAT')
		          AND c.status = 'ACTIVE' AND c.deleted_at IS NULL
		          AND (
		            EXISTS (SELECT 1 FROM credential_crews cc
		                    JOIN crews cr ON cr.id = cc.crew_id AND cr.workspace_id = c.workspace_id AND cr.deleted_at IS NULL
		                    WHERE cc.credential_id = c.id AND cc.crew_id = s.author_crew_id)
		            OR (c.scope = 'WORKSPACE' AND COALESCE(c.crew_id, '') = ''
		                AND NOT EXISTS (SELECT 1 FROM credential_crews cc WHERE cc.credential_id = c.id))
		          )
		        ORDER BY EXISTS (SELECT 1 FROM credential_crews cc
		                         JOIN crews cr ON cr.id = cc.crew_id AND cr.workspace_id = c.workspace_id AND cr.deleted_at IS NULL
		                         WHERE cc.credential_id = c.id AND cc.crew_id = s.author_crew_id) DESC,
		                 c.created_at DESC, c.id
		        LIMIT 1
		    ) AS credential_id
		    FROM steps s
		)
		INSERT OR IGNORE INTO routine_http_credential_approvals
		    (pipeline_id, workspace_id, credential_id, credential_type, url_template, inject_as, header_name, query_name,
		     step_id, definition_hash, approved_by, approved_at)
		SELECT pipeline_id, workspace_id, credential_id, LOWER(ref), url_template, inject_as, header_name, query_name,
		       NULL, definition_hash, author_id, datetime('now')
		FROM resolved
		WHERE credential_id IS NOT NULL`,
	)
}

// replayPipelineRunsInterruptedTSFormat restates
// 20261211090401_pipeline_runs_interrupted_tsformat: ended_at and updated_at
// written in the space form datetime('now','subsec') are rewritten to the
// fixed-width tsformat every reader compares as a string. A bundle from before
// it carries the space form; restored as-is an interrupted run loses its end
// time and sorts before same-day tsformat runs.
//
// Scope: inserted runs of a restored workspace. Idempotent: only space-form values a
// strftime can read match, and the rewritten value no longer does.
func replayPipelineRunsInterruptedTSFormat(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return scope.runInserted(ctx, tx, "pipeline_runs",
		`UPDATE pipeline_runs
		SET ended_at = strftime('%Y-%m-%dT%H:%M:%f', ended_at) || '000000Z'
		WHERE ended_at LIKE '____-__-__ __:__:__%'
		  AND strftime('%Y-%m-%dT%H:%M:%f', ended_at) IS NOT NULL
		  AND rowid IN (SELECT value FROM json_each(?2))
		  AND workspace_id IN (SELECT value FROM json_each(?1))`,
		`UPDATE pipeline_runs
		SET updated_at = strftime('%Y-%m-%dT%H:%M:%f', updated_at) || '000000Z'
		WHERE updated_at LIKE '____-__-__ __:__:__%'
		  AND strftime('%Y-%m-%dT%H:%M:%f', updated_at) IS NOT NULL
		  AND rowid IN (SELECT value FROM json_each(?2))
		  AND workspace_id IN (SELECT value FROM json_each(?1))`,
	)
}

// replayRoutineOutputCrew restates 20261222003000_routine_output_crew: a file
// output from a bundle that predates the column gets the crew its run's start
// records name, when they leave no doubt; otherwise it stays unknown and only
// an OWNER or ADMIN can open it. A fork gives runs and crews new ids that the
// journal payload does not follow, so nothing matches there and the rows stay
// unknown.
//
// Scope: inserted file outputs of runs in a restored workspace. Idempotent:
// only rows without a crew match.
func replayRoutineOutputCrew(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return scope.runInserted(ctx, tx, "pipeline_run_artifacts",
		`UPDATE pipeline_run_artifacts SET crew_id = started.crew_id
		FROM (
		    SELECT r.id AS run_id, r.workspace_id AS workspace_id,
		           MAX(COALESCE(json_extract(j.payload, '$.author_crew_id'), '')) AS crew_id
		    FROM pipeline_runs r
		    JOIN journal_entries j ON j.workspace_id = r.workspace_id AND j.run_id = r.id
		    WHERE j.entry_type = 'pipeline.run.started' AND j.actor_type = 'orchestrator'
		      AND r.workspace_id IN (SELECT value FROM json_each(?1))
		      AND EXISTS (SELECT 1 FROM pipeline_run_artifacts f WHERE f.run_id = r.id AND f.kind = 'file')
		    GROUP BY r.id, r.workspace_id
		    HAVING COUNT(DISTINCT COALESCE(json_extract(j.payload, '$.author_crew_id'), '')) = 1
		       AND SUM(json_extract(j.payload, '$.resumed') IS NULL) > 0
		) AS started
		JOIN crews c ON c.id = started.crew_id AND c.workspace_id = started.workspace_id
		WHERE pipeline_run_artifacts.run_id = started.run_id
		  AND pipeline_run_artifacts.rowid IN (SELECT value FROM json_each(?2))
		  AND pipeline_run_artifacts.kind = 'file'
		  AND pipeline_run_artifacts.crew_id IS NULL
		  AND NOT EXISTS (
		    SELECT 1 FROM pipeline_step_executions own
		    JOIN pipeline_step_executions caller ON caller.run_id = own.run_id AND caller.kind = 'call_pipeline'
		    WHERE own.id = pipeline_run_artifacts.step_execution_id
		      AND substr(own.execution_path, 1, length(caller.execution_path) + 1) = caller.execution_path || '/')`,
	)
}

// replayDeletedCredentialBindings restates
// 20261211100200_deleted_credential_bindings: grants, slot claims and crew
// links of a soft-deleted (or vanished) credential are removed, and an MCP
// binding to one loses its credential and approval. A bundle from before it
// carries those leftovers; restored as-is a stale slot claim blocks binding a
// replacement credential.
//
// The replay runs after the restore wrote every table of the bundle, so a
// credential the bundle carries is already in credentials: NOT EXISTS matches
// only a credential that is deleted or absent from both the bundle and the
// target, exactly as the migration does.
//
// Scope: an inserted link whose credential belongs to a restored workspace, or whose own
// workspace (the slot claim's, the crew's, the agent's) is one. Idempotent: a
// second run matches nothing.
func replayDeletedCredentialBindings(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	const gone = `NOT EXISTS (SELECT 1 FROM credentials c WHERE c.id = %[1]s.credential_id AND c.deleted_at IS NULL)`
	const credInScope = `%[1]s.credential_id IN (SELECT c.id FROM credentials c WHERE c.workspace_id IN (SELECT value FROM json_each(?1)))`
	if err := scope.runInserted(ctx, tx, "agent_credentials",
		`DELETE FROM agent_credentials
		 WHERE rowid IN (SELECT value FROM json_each(?2))
		   AND `+fmt.Sprintf(gone, "agent_credentials")+`
		   AND (`+fmt.Sprintf(credInScope, "agent_credentials")+`
		        OR agent_credentials.agent_id IN (SELECT a.id FROM agents a WHERE a.workspace_id IN (SELECT value FROM json_each(?1))))`); err != nil {
		return err
	}
	if err := scope.runInserted(ctx, tx, "credential_bindings",
		`DELETE FROM credential_bindings
		 WHERE rowid IN (SELECT value FROM json_each(?2))
		   AND `+fmt.Sprintf(gone, "credential_bindings")+`
		   AND credential_bindings.workspace_id IN (SELECT value FROM json_each(?1))`); err != nil {
		return err
	}
	if err := scope.runInserted(ctx, tx, "credential_crews",
		`DELETE FROM credential_crews
		 WHERE rowid IN (SELECT value FROM json_each(?2))
		   AND `+fmt.Sprintf(gone, "credential_crews")+`
		   AND (`+fmt.Sprintf(credInScope, "credential_crews")+`
		        OR credential_crews.crew_id IN (SELECT cr.id FROM crews cr WHERE cr.workspace_id IN (SELECT value FROM json_each(?1))))`); err != nil {
		return err
	}
	if err := scope.runInserted(ctx, tx, "agent_mcp_bindings",
		`UPDATE agent_mcp_bindings
		    SET credential_id = NULL, credential_approved_by = NULL
		  WHERE rowid IN (SELECT value FROM json_each(?2))
		    AND credential_id > ''
		    AND `+fmt.Sprintf(gone, "agent_mcp_bindings")+`
		    AND agent_mcp_bindings.agent_id IN (SELECT a.id FROM agents a WHERE a.workspace_id IN (SELECT value FROM json_each(?1)))`); err != nil {
		return err
	}
	return nil
}

// replayMissionsResumingToFailed restates
// 20261211090100_missions_resuming_to_failed: a mission left in the transient
// RESUMING status, which no route accepts, goes back to FAILED so it can be
// resumed again. A bundle taken while a resume was half done carries it.
//
// Scope: inserted missions of a restored workspace. Idempotent: a FAILED mission no
// longer matches.
func replayMissionsResumingToFailed(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return scope.runInserted(ctx, tx, "missions",
		`UPDATE missions
		SET status = 'FAILED', updated_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
		WHERE status = 'RESUMING'
		  AND rowid IN (SELECT value FROM json_each(?2))
		  AND workspace_id IN (SELECT value FROM json_each(?1))`,
	)
}

// replayEscalationCreatedAtRFC3339 restates
// 20261211090200_escalation_created_at_rfc3339: an auto-escalation stored with
// datetime('now') gets the same instant in RFC 3339, so text comparisons put
// it in the standup window and in order.
//
// Scope: inserted escalations of a restored workspace. Idempotent: the GLOB matches only
// the exact space form, which the rewrite removes.
func replayEscalationCreatedAtRFC3339(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return scope.runInserted(ctx, tx, "escalations",
		`UPDATE escalations
		   SET created_at = replace(created_at, ' ', 'T') || 'Z'
		 WHERE created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9] [0-9][0-9]:[0-9][0-9]:[0-9][0-9]'
		   AND rowid IN (SELECT value FROM json_each(?2))
		   AND workspace_id IN (SELECT value FROM json_each(?1))`,
	)
}

// replayStampUnprojectableAssignments restates the data step of
// 20261211090301_assignment_work_unprojected_index: a terminal assignment with
// no work item can never be projected, so it is stamped out of the partial
// index every dispatcher flush walks. Restored without the stamp it would sit
// in that index for good.
//
// Scope: inserted assignments of a restored workspace. Idempotent: a stamped row no
// longer matches.
func replayStampUnprojectableAssignments(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return scope.runInserted(ctx, tx, "assignments",
		`UPDATE assignments
		   SET work_projected_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		 WHERE work_projected_at IS NULL
		   AND status IN ('COMPLETED', 'FAILED', 'CANCELLED')
		   AND rowid IN (SELECT value FROM json_each(?2))
		   AND workspace_id IN (SELECT value FROM json_each(?1))
		   AND NOT EXISTS (
		     SELECT 1 FROM work_items w
		      WHERE w.source = 'assignment' AND w.domain_kind = 'assignment'
		        AND w.domain_id = assignments.id AND w.workspace_id = assignments.workspace_id)`,
	)
}

// replaySkillWorkspaceOwner restates the single-holder step of
// 20261217183356_skill_workspace_owner on restored skills: a bundle from
// before it carries its custom skills with no owner, and restored as-is they
// would stay unowned (visible to the restored workspace's agents, but
// changeable by no one) where an in-place upgrade gave them to the workspace
// whose agents hold them.
//
// Scope: a skill whose holders all belong to one restored workspace. The
// other steps of the migration read the journal, authors' memberships and the
// instance's workspace count, which a restore into a live instance does not
// speak for, so they are not replayed. The caller preserves preexisting
// unowned skills with restoreReplayGuard. An owned row no longer matches.
func replaySkillWorkspaceOwner(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return runScopedReplay(ctx, tx, 20261217183356, scope.WorkspaceIDs,
		`UPDATE skills
		    SET workspace_id = (SELECT MIN(a.workspace_id)
		                          FROM agent_skills h JOIN agents a ON a.id = h.agent_id
		                         WHERE h.skill_id = skills.id AND a.deleted_at IS NULL)
		  WHERE workspace_id IS NULL
		    AND source != 'BUNDLED'
		    AND (SELECT COUNT(DISTINCT a.workspace_id)
		           FROM agent_skills h JOIN agents a ON a.id = h.agent_id
		          WHERE h.skill_id = skills.id AND a.deleted_at IS NULL) = 1
		    AND (SELECT MIN(a.workspace_id)
		           FROM agent_skills h JOIN agents a ON a.id = h.agent_id
		          WHERE h.skill_id = skills.id AND a.deleted_at IS NULL) IN (SELECT value FROM json_each(?1))`,
	)
}

// replayCraftSkillForExistingAgents restates
// 20261224145858_craft_skill_for_existing_agents for the agents a restore
// inserted: a bundle from before it carries agents without Crewship Craft. An
// agent the target already had is left alone. The target's catalogue already
// has the bundled skill (its installer runs at every start). A bundle taken
// without the journal cannot show a removal recorded only there.
func replayCraftSkillForExistingAgents(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	return scope.runInserted(ctx, tx, "agents", `INSERT OR IGNORE INTO agent_skills (id, agent_id, skill_id, enabled, created_at)
SELECT 'as_' || lower(hex(randomblob(12))), a.id, craft.id, 1, strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
  FROM agents a
  JOIN skills craft ON craft.vendor = 'crewship' AND craft.slug = 'crewship-craft'
                   AND craft.source = 'BUNDLED' AND craft.workspace_id IS NULL
 WHERE a.deleted_at IS NULL
   AND a.workspace_id IN (SELECT value FROM json_each(?1))
   AND a.rowid IN (SELECT value FROM json_each(?2))
   AND NOT EXISTS (
       SELECT 1 FROM journal_entries j
        WHERE j.agent_id = a.id AND j.entry_type = 'skill.unassigned'
          AND CASE WHEN json_valid(j.payload) THEN
                json_extract(j.payload, '$.skill_id') = craft.id
                OR json_extract(j.payload, '$.skill_id') NOT IN (SELECT id FROM skills)
              ELSE 0 END)
   AND NOT EXISTS (
       SELECT 1 FROM agent_skills h JOIN skills s ON s.id = h.skill_id
        WHERE h.agent_id = a.id AND s.source = 'BUNDLED' AND s.vendor = 'crewship'
          AND (h.id LIKE 'as\_%' ESCAPE '\'
               OR (s.slug IN ('crewship-artifacts', 'crewship-excel')
                   AND abs(julianday(h.created_at) - julianday(a.created_at)) * 86400 <= 60)))`)
}
