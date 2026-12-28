package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/blobhold"
	"github.com/crewship-ai/crewship/internal/conversation"
)

// restoreSweepRig is a workspace with one issue attachment and one chat, and a
// bundle of it. The chat makes a restore ask for the transcript lock, which it
// does after it has written the attachment files and before it commits the rows
// naming them. That is the moment the tests below act in.
type restoreSweepRig struct {
	attachFixture
	h        *BackupHandler
	store    *conversation.Store
	sha      string
	content  []byte
	path     string
	identity string
}

func newRestoreSweepRig(t *testing.T) restoreSweepRig {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CREWSHIP_DATA_DIR", home)
	key := newRestoreIdentity(t)
	r := restoreSweepRig{attachFixture: newAttachmentFixture(t), content: []byte("the log the issue was about\n"), identity: key.String()}
	db, log := r.attachFixture.h.db, newTestLogger()
	att, code := upload(t, r.attachFixture, "deploy.log", r.content)
	require.Equal(t, http.StatusCreated, code)
	r.sha = att.SHA256

	var agent string
	require.NoError(t, db.QueryRow(`SELECT id FROM agents WHERE workspace_id=? AND agent_role='LEAD'`, r.wsID).Scan(&agent))
	chat := generateCUID()
	req := withWorkspaceUser(httptest.NewRequest("POST", "/api/v1/agents/"+agent+"/chats", jsonBody(map[string]string{"session_id": chat, "origin": "CLI"})), r.userID, r.wsID, "OWNER")
	req.SetPathValue("agentId", agent)
	rr := httptest.NewRecorder()
	NewAgentHandler(db, log).CreateChat(rr, req)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	r.store = conversation.NewStore(r.storage, log, conversation.WithDB(db))
	t.Cleanup(r.store.Close)
	require.NoError(t, r.store.Append(t.Context(), chat, conversation.Message{ID: generateCUID(), AgentID: agent, Role: conversation.RoleUser, AuthorUserID: r.userID, Content: "question"}))
	mustExec(t, db, "UPDATE chats SET message_count=1 WHERE id=?", chat)

	r.h = NewBackupHandler(db, log, &covBak2Ops{}, "test")
	r.h.SetAttachmentRoot(r.storage)
	r.h.SetTranscriptLock(r.store.LockTranscripts)
	rr = httptest.NewRecorder()
	r.h.Create(rr, withWorkspaceUser(httptest.NewRequest("POST", "/api/v1/admin/backups", jsonBody(map[string]string{"scope": "workspace", "recipient": key.Recipient().String()})), r.userID, r.wsID, "OWNER"))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var bundle createResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &bundle))
	r.path = bundle.Path
	return r
}

// beforeCommit runs fn once during the next restore, between its file writes
// and its commit, with the path of the file it wrote.
func (r restoreSweepRig) beforeCommit(t *testing.T, fn func(ctx context.Context, blob string)) (ran *bool) {
	t.Helper()
	ran = new(bool)
	r.h.SetTranscriptLock(func(ctx context.Context) (func(), error) {
		blobs, err := filepath.Glob(filepath.Join(r.storage, "attachments", "*", r.sha[:2], r.sha))
		if err != nil {
			return nil, err
		}
		for _, blob := range blobs {
			*ran = true
			fn(ctx, blob)
		}
		return r.store.LockTranscripts(ctx)
	})
	return ran
}

// bringBack restores after somebody deleted the attachment and the chat.
func (r restoreSweepRig) bringBack(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	db := r.attachFixture.h.db
	mustExec(t, db, `DELETE FROM chats WHERE workspace_id=?`, r.wsID)
	mustExec(t, db, `DELETE FROM attachments WHERE workspace_id=?`, r.wsID)
	require.NoError(t, os.Remove(blobPathFor(r.storage, r.wsID, r.sha)))
	return postRestoreConfirmed(t, r.h, r.userID, r.wsID, map[string]any{
		"path": r.path, "identity": r.identity, "allow_plaintext_legacy": false,
	})
}

// The collector cannot see the rows of a restore that has not committed, so
// the files that restore just wrote look unreferenced to it. They must survive
// a pass that runs in between, and the collector must work again afterwards.
func TestRestoredAttachmentFilesSurviveACollectorPass(t *testing.T) {
	r := newRestoreSweepRig(t)
	db := r.attachFixture.h.db
	ran := r.beforeCommit(t, func(ctx context.Context, _ string) {
		sweepAttachmentBlobs(ctx, db, newTestLogger(), r.storage)
	})
	rr := r.bringBack(t)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.True(t, *ran, "the collector did not run between the file writes and the commit")
	var rows int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM attachments WHERE workspace_id=? AND sha256=?`, r.wsID, r.sha).Scan(&rows))
	require.Equal(t, 1, rows)
	got, err := os.ReadFile(blobPathFor(r.storage, r.wsID, r.sha))
	require.NoError(t, err, "the restore reported success and the attachment's file is gone")
	require.Equal(t, r.content, got)

	mustExec(t, db, `DELETE FROM attachments WHERE workspace_id=?`, r.wsID)
	require.Equal(t, 1, sweepAttachmentBlobs(t.Context(), db, newTestLogger(), r.storage), "the collector stayed off after the restore")
}

// A file that disappears before the commit fails the restore instead of
// leaving a row whose download cannot work.
func TestRestoreFailsWhenAnAttachmentFileIsGoneBeforeTheCommit(t *testing.T) {
	r := newRestoreSweepRig(t)
	db := r.attachFixture.h.db
	ran := r.beforeCommit(t, func(_ context.Context, blob string) {
		require.NoError(t, os.Remove(blob))
	})
	rr := r.bringBack(t)
	require.True(t, *ran)
	require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "attachment ids: ")
	require.NotContains(t, rr.Body.String(), "deploy.log")
	var rows int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM attachments WHERE workspace_id=?`, r.wsID).Scan(&rows))
	require.Zero(t, rows, "the failed restore was committed")

	// The failure ends the hold as well.
	require.NoError(t, os.WriteFile(blobPathFor(r.storage, r.wsID, r.sha), r.content, 0o600))
	require.Equal(t, 1, sweepAttachmentBlobs(t.Context(), db, newTestLogger(), r.storage), "the collector stayed off after a failed restore")
}

// Deleting the last row that names a file also leaves the file during a
// restore: the restore may have found it in place and count on it.
func TestAttachmentDeleteKeepsTheFileDuringARestore(t *testing.T) {
	f := newAttachmentFixture(t)
	att, code := upload(t, f, "shared.log", []byte("shared\n"))
	require.Equal(t, http.StatusCreated, code)
	mustExec(t, f.h.db, `DELETE FROM attachments WHERE workspace_id=?`, f.wsID)
	blob := blobPathFor(f.storage, f.wsID, att.SHA256)

	release := blobhold.Hold()
	defer release()
	require.Zero(t, reclaimAttachmentDigests(t.Context(), f.h.db, newTestLogger(), f.storage, f.wsID, []string{att.SHA256}))
	require.FileExists(t, blob)
	release()
	require.Equal(t, 1, reclaimAttachmentDigests(t.Context(), f.h.db, newTestLogger(), f.storage, f.wsID, []string{att.SHA256}))
	require.NoFileExists(t, blob)
}
