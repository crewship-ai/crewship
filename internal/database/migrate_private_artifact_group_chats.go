package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
)

const privateArtifactGroupChatsVersion = 20261227124119

// The record says which chats the repair changed and whom it took out of them.
// It grants nothing, and nothing that decides about access may read it. It goes
// with the chat, the workspace, the agent and the person.
//
// removed_count stays when a person is erased, so nobody taken out and a person
// no longer listed are two different things. All chats of one run share its
// repair_id. Every run leaves one permanent summary that names no chat and no
// person, also when it found nothing to repair. The upgrade runs once for a
// database; source tells it from bundles that were imported later.
const privateArtifactChatRepairTables = `
CREATE TABLE private_artifact_chat_repairs (
    chat_id             TEXT PRIMARY KEY REFERENCES chats(id) ON DELETE CASCADE,
    workspace_id        TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    author_user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    agent_id            TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    previous_visibility TEXT NOT NULL CHECK (previous_visibility = 'group'),
    removed_count       INTEGER NOT NULL CHECK (removed_count >= 0),
    source              TEXT NOT NULL CHECK (source IN ('upgrade', 'import')),
    repair_id           TEXT NOT NULL CHECK (length(repair_id) = 32),
    repaired_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);
CREATE TABLE private_artifact_chat_repair_people (
    chat_id   TEXT NOT NULL REFERENCES private_artifact_chat_repairs(chat_id) ON DELETE CASCADE,
    user_id   TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role      TEXT NOT NULL,
    joined_at TEXT NOT NULL,
    PRIMARY KEY (chat_id, user_id)
);
CREATE TABLE private_artifact_chat_repair_runs (
    repair_id         TEXT PRIMARY KEY CHECK (length(repair_id) = 32),
    migration_version INTEGER NOT NULL,
    source            TEXT NOT NULL CHECK (source IN ('upgrade', 'import')),
    repaired_count    INTEGER NOT NULL CHECK (repaired_count >= 0),
    left_closed_count INTEGER NOT NULL CHECK (left_closed_count >= 0),
    finished_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);
CREATE INDEX idx_private_artifact_chat_repair_people_user ON private_artifact_chat_repair_people(user_id);
CREATE INDEX idx_private_artifact_chat_repairs_agent ON private_artifact_chat_repairs(agent_id);
CREATE INDEX idx_private_artifact_chat_repairs_workspace ON private_artifact_chat_repairs(workspace_id);
CREATE TRIGGER private_artifact_chat_repairs_immutable BEFORE UPDATE ON private_artifact_chat_repairs
 BEGIN SELECT RAISE(ABORT, 'the record of a repaired chat does not change'); END;
CREATE TRIGGER private_artifact_chat_repair_runs_immutable BEFORE UPDATE ON private_artifact_chat_repair_runs
 BEGIN SELECT RAISE(ABORT, 'the record of a repaired chat does not change'); END;
CREATE TRIGGER private_artifact_chat_repair_runs_permanent BEFORE DELETE ON private_artifact_chat_repair_runs
 BEGIN SELECT RAISE(ABORT, 'the summary of a repair is permanent'); END;
CREATE TRIGGER private_artifact_chat_repair_people_immutable BEFORE UPDATE ON private_artifact_chat_repair_people
 BEGIN SELECT RAISE(ABORT, 'the record of a repaired chat does not change'); END;
`

// Conditions on a chat c, restated from the rule for reading a chat that was
// used for a private artifact and frozen here. privateArtifactGroupRepairable
// is the whole rule with the visibility the chat has now, so it chooses the
// chats that pass it once they are private. The people and the agent have to
// exist for the record.
const (
	privateArtifactGroupSource = `(c.private_artifact_author_user_id IS NOT NULL
 OR EXISTS(SELECT 1 FROM document_creation_consents s WHERE s.chat_id=c.id)
 OR EXISTS(SELECT 1 FROM document_creations d WHERE d.source_chat_id=c.id))`
	privateArtifactGroupRepairable = `c.visibility='group' AND COALESCE(c.private_artifact_author_user_id,'')<>''
 AND c.private_artifact_author_user_id IS c.created_by AND COALESCE(c.agent_id,'')<>''
 AND NOT EXISTS(SELECT 1 FROM document_creation_consents s
  LEFT JOIN conversation_messages m ON m.id=s.message_id WHERE s.chat_id=c.id AND
  (s.workspace_id IS NOT c.workspace_id OR s.human_user_id IS NOT c.created_by
  OR m.id IS NULL OR m.session_id IS NOT c.id OR m.agent_id IS NOT c.agent_id
  OR m.author_user_id IS NOT s.human_user_id OR m.role IS NOT 'user'))
 AND NOT EXISTS(SELECT 1 FROM document_creations d WHERE d.source_chat_id=c.id AND
  (d.workspace_id IS NOT c.workspace_id
  OR (d.human_user_id IS NOT NULL AND d.human_user_id IS NOT c.private_artifact_author_user_id)
  OR (d.agent_id IS NOT NULL AND d.agent_id IS NOT c.agent_id)))
 AND EXISTS(SELECT 1 FROM users u WHERE u.id=c.created_by)
 AND EXISTS(SELECT 1 FROM agents a WHERE a.id=c.agent_id)
 AND EXISTS(SELECT 1 FROM workspaces w WHERE w.id=c.workspace_id)`
)

// Adding a person to a chat that was used for a private artifact turned it into
// a group, and then nobody could read it, its author included. Such a chat is
// private again and only its author stays in it. A chat whose origin does not
// add up stays closed: nobody can tell whose it is.
func migrationPrivateArtifactGroupChats(ctx context.Context, tx *sql.Tx, logger *slog.Logger) error {
	if _, err := tx.ExecContext(ctx, privateArtifactChatRepairTables); err != nil {
		return err
	}
	repaired, closed, err := repairPrivateArtifactGroupChats(ctx, tx, "upgrade", "")
	if err != nil {
		return err
	}
	if logger != nil && repaired+closed > 0 {
		logger.Info("chats used for a private artifact that had become groups", "made_private_again", repaired, "left_closed", closed)
	}
	return nil
}

// repairPrivateArtifactGroupChats works on every chat, or on those that match
// only, which is a condition on c with its arguments.
func repairPrivateArtifactGroupChats(ctx context.Context, tx *sql.Tx, source, only string, args ...any) (repaired, closed int, err error) {
	var ids, repair string
	if only != "" {
		only = ` AND ` + only
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*),json_group_array(c.id),lower(hex(randomblob(16))) FROM chats c WHERE `+
		privateArtifactGroupRepairable+only, args...).Scan(&repaired, &ids, &repair); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM chats c WHERE c.visibility<>'private' AND `+
		privateArtifactGroupSource+only, args...).Scan(&closed); err != nil {
		return 0, 0, err
	}
	closed -= repaired
	if _, err := tx.ExecContext(ctx, `INSERT INTO private_artifact_chat_repair_runs(repair_id,migration_version,source,repaired_count,left_closed_count) VALUES(?,?,?,?,?)`,
		repair, privateArtifactGroupChatsVersion, source, repaired, closed); err != nil {
		return 0, 0, fmt.Errorf("sum up the chats that become private again: %w", err)
	}
	if repaired == 0 {
		return 0, closed, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO private_artifact_chat_repairs(chat_id,workspace_id,author_user_id,agent_id,previous_visibility,removed_count,source,repair_id)
 SELECT c.id,c.workspace_id,c.created_by,c.agent_id,c.visibility,
  (SELECT count(*) FROM chat_participants p WHERE p.chat_id=c.id AND p.user_id<>c.created_by),?2,?3
 FROM chats c WHERE c.id IN (SELECT value FROM json_each(?1))`, ids, source, repair); err != nil {
		return 0, 0, fmt.Errorf("record the chats that become private again: %w", err)
	}
	for _, statement := range []string{
		`INSERT INTO private_artifact_chat_repair_people(chat_id,user_id,role,joined_at)
 SELECT p.chat_id,p.user_id,p.role,p.joined_at FROM chat_participants p JOIN chats c ON c.id=p.chat_id JOIN users u ON u.id=p.user_id
 WHERE p.chat_id IN (SELECT value FROM json_each(?1)) AND p.user_id<>c.created_by`,
		`DELETE FROM chat_participants WHERE chat_id IN (SELECT value FROM json_each(?1))
 AND user_id<>(SELECT created_by FROM chats WHERE chats.id=chat_participants.chat_id)`,
		`UPDATE chats SET visibility='private' WHERE id IN (SELECT value FROM json_each(?1))`,
	} {
		if _, err := tx.ExecContext(ctx, statement, ids); err != nil {
			return 0, 0, fmt.Errorf("make chats with a private artifact private again: %w", err)
		}
	}
	return repaired, closed, nil
}

// replayPrivateArtifactGroupChats does the same for the chats a restore
// inserted from a bundle that is older than the repair.
func replayPrivateArtifactGroupChats(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	workspaces, ok, err := workspaceScopeJSON(scope.WorkspaceIDs)
	if err != nil || !ok {
		return err
	}
	rows, err := json.Marshal(append([]int64{}, scope.Inserted["chats"]...))
	if err != nil {
		return err
	}
	_, _, err = repairPrivateArtifactGroupChats(ctx, tx, "import",
		`c.workspace_id IN (SELECT value FROM json_each(?1)) AND c.rowid IN (SELECT value FROM json_each(?2))`, workspaces, string(rows))
	return err
}
