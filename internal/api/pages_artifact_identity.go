package api

import (
	"context"
	"database/sql"
	"fmt"
)

// Attribution is retained without identifying an erased human. Live grants are
// removed rather than transplanted to a successor. This function participates
// in the existing workspace identity-erasure transaction and is safe on a
// database predating this optional pilot's tables.
func anonymiseArtifactProjectIdentity(ctx context.Context, tx *sql.Tx, workspace, user string) error {
	for _, step := range []struct{ table, statement string }{
		{"artifact_project_message_intents", `DELETE FROM artifact_project_message_intents WHERE workspace_id=? AND human_user_id=?`},
		{"artifact_project_run_consents", `DELETE FROM artifact_project_run_consents WHERE workspace_id=? AND human_user_id=?`},
		// A source path can name the person, and later versions carry it on. This
		// runs while the versions and the origin still say whose files they are.
		{"artifact_version_files", `UPDATE artifact_version_files SET source_crew_id=NULL,source_path=NULL
			WHERE workspace_id=?1 AND source_path IS NOT NULL AND (
				page_id IN (SELECT page_id FROM artifact_project_origins WHERE workspace_id=?1 AND human_user_id=?2)
				OR (page_id,source_path) IN (SELECT f.page_id,f.source_path FROM artifact_version_files f
					JOIN artifact_versions v ON v.workspace_id=f.workspace_id AND v.page_id=f.page_id AND v.version=f.version
					WHERE f.workspace_id=?1 AND v.actor IN (?2,'user:'||?2)))`},
		{"artifact_versions", `UPDATE artifact_versions SET actor='erased' WHERE workspace_id=?1 AND actor IN (?2,'user:'||?2)`},
		{"artifact_data_documents", `UPDATE artifact_data_documents SET updated_by='erased' WHERE workspace_id=?1 AND updated_by IN (?2,'user:'||?2)`},
		{"artifact_data_runs", `UPDATE artifact_data_runs SET started_by='erased' WHERE workspace_id=?1 AND started_by IN (?2,'user:'||?2)`},
		{"artifact_data_runs", `UPDATE artifact_data_runs SET finished_by='erased' WHERE workspace_id=?1 AND finished_by IN (?2,'user:'||?2)`},
		{"artifact_design_documents", `UPDATE artifact_design_documents SET updated_by='erased' WHERE workspace_id=?1 AND updated_by IN (?2,'user:'||?2)`},
		{"artifact_project_comment_replies", `UPDATE artifact_project_comment_replies SET author='erased' WHERE comment_id IN(SELECT id FROM artifact_project_comments WHERE workspace_id=?) AND author=?`},
		{"artifact_project_comments", `UPDATE artifact_project_comments SET author='erased' WHERE workspace_id=? AND author=?`},
		{"artifact_library_publications", `UPDATE artifact_library_publications SET published_by='erased' WHERE workspace_id=?1 AND published_by IN (?2,'user:'||?2)`},
		{"artifact_library_pins", `UPDATE artifact_library_pins SET copied_by='erased' WHERE workspace_id=?1 AND copied_by IN (?2,'user:'||?2)`},
		{"artifact_project_origins", `UPDATE artifact_project_origins SET human_user_id='erased',chat_id=NULL,agent_id=NULL,message_id='' WHERE workspace_id=? AND human_user_id=?`},
	} {
		var installed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name=? AND type='table')`, step.table).Scan(&installed); err != nil {
			return err
		}
		if !installed {
			continue
		}
		if _, err := tx.ExecContext(ctx, step.statement, workspace, user); err != nil {
			return fmt.Errorf("erase %s attribution: %w", step.table, err)
		}
	}
	return nil
}
