package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/database"
)

// A consent in a snapshot has no expiry before a run takes it. One that was
// used or withdrawn since must not let the same message create a document
// again, and the rights of a run must not outlive the restore.
func TestRestoredSnapshotGivesNoConsentAndNoRunRights(t *testing.T) {
	for name, change := range map[string]string{
		"withdrawn": `UPDATE document_creation_consents SET revoked_at='2026-12-20T00:00:00Z'`,
		"unchanged": ``,
	} {
		t.Run(name, func(t *testing.T) {
			f, intent := documentCreationAdmissionFixture(t)
			var path string
			require.NoError(t, f.rig.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path))
			snapshot := path + ".pre-migrate-v1-to-v2-20261227T000000Z.bak"
			mustExec(t, f.rig.db, `VACUUM INTO '`+strings.ReplaceAll(snapshot, "'", "''")+`'`)
			if change != "" {
				mustExec(t, f.rig.db, change)
			}
			require.NoError(t, f.rig.db.Close())
			_, err := database.RestoreSnapshotReport(path, snapshot)
			require.NoError(t, err)
			restored, err := database.Open("file:" + path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = restored.Close() })

			f.pages.db = restored.DB
			require.Error(t, f.pages.checkArtifactRunPrincipal(t.Context(), &f.a), "the run kept its rights")

			// The message is admitted once more, as after a restart.
			r := httptest.NewRequest("POST", "/", nil)
			require.NoError(t, captureArtifactChatPrincipal(r, restored.DB, f.a.RunID, f.a.WorkspaceID, f.a.AgentID, f.a.CrewID, f.a.ChatID, f.a.MessageID, f.receipt))
			require.ErrorContains(t, bindDocumentCreationRun(r, restored.DB, f.a.RunID, f.a.MessageID, f.receipt, intent), "consent")
		})
	}
}
