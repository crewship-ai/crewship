package backup_test

// A forked restore of output-stored chat attachments, end to end: the rows
// get keys under the restored crew, chat and attachment ids, and the
// --files-only resume lands each file exactly where its new key points, so
// the readers' check that a key belongs to its own crew and chat passes in
// the copy as it did in the source. Both supported key shapes are covered.

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/testutil/emptycrew"
)

var chatOutputFiles = map[string]string{
	"alice/attachments/chat-files/att-cur/report.xlsx": "quarterly numbers\n",
	"alice/attachments/chat-files/notes.txt":           "older upload without an id folder\n",
	"alice/attachments/chat-files/att-moved/moved.txt": "moved to the blob store, old copy kept\n",
}

// outputOps serves a crew's /output tree with the chat attachment files and
// records what a restore lands into /output, per container.
type outputOps struct {
	recordingOps
	landed map[string]map[string]string // container -> entry -> body
}

func (o *outputOps) CopyFrom(ctx context.Context, id, srcPath string) (io.ReadCloser, error) {
	if srcPath != backup.ContainerOutputPath {
		return o.recordingOps.CopyFrom(ctx, id, srcPath)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "output/", Typeflag: tar.TypeDir, Mode: 0o755})
	for name, body := range chatOutputFiles {
		_ = tw.WriteHeader(&tar.Header{Name: "output/" + name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)), Uid: 1001, Gid: 1001})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
}

func (o *outputOps) CopyToPath(_ context.Context, containerID string, spec backup.ExtractSpec, content io.Reader) error {
	o.written = append(o.written, containerID+":"+emptycrew.Dest(spec.Dest))
	if emptycrew.Dest(spec.Dest) != backup.ContainerOutputPath {
		_, _ = io.Copy(io.Discard, content)
		return nil
	}
	if o.landed == nil {
		o.landed = map[string]map[string]string{}
	}
	files := map[string]string{}
	tr := tar.NewReader(content)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		b, _ := io.ReadAll(tr)
		files[strings.TrimPrefix(h.Name, "./")] = string(b)
	}
	o.landed[containerID] = files
	return nil
}

func TestE2E_ForkedRestoreMovesOutputChatAttachmentsToTheirNewIDs(t *testing.T) {
	ctx := context.Background()
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	if _, err := db.Exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,title) VALUES('chat-files',?,'a_alice','u_admin','Files')`, ws); err != nil {
		t.Fatal(err)
	}
	digest := func(s string) string { d := sha256.Sum256([]byte(s)); return hex.EncodeToString(d[:]) }
	rows := []struct{ id, file, key string }{
		{"att-cur", "report.xlsx", "c_alpha/alice/attachments/chat-files/att-cur/report.xlsx"},
		{"att-legacy", "notes.txt", "c_alpha/alice/attachments/chat-files/notes.txt"},
	}
	for _, r := range rows {
		body := chatOutputFiles[strings.TrimPrefix(r.key, "c_alpha/")]
		if _, err := db.Exec(`INSERT INTO attachments(id,workspace_id,owner_type,chat_id,filename,content_type,size_bytes,sha256,storage_key,state)
			VALUES(?,?,'chat','chat-files',?,'application/octet-stream',?,?,?,'stored')`,
			r.id, ws, r.file, len(body), digest(body), r.key); err != nil {
			t.Fatalf("seed attachment %s: %v", r.id, err)
		}
	}

	// Moved by the administrator migration: the row is a blob, and the old
	// copy is still in the agent's tree.
	movedBody := chatOutputFiles["alice/attachments/chat-files/att-moved/moved.txt"]
	movedSum := digest(movedBody)
	if _, err := db.Exec(`INSERT INTO attachments(id,workspace_id,owner_type,chat_id,filename,content_type,size_bytes,sha256,storage,storage_key,legacy_output_key,state)
		VALUES('att-moved',?,'chat','chat-files','moved.txt','text/plain',?,?,'blob',?,'c_alpha/alice/attachments/chat-files/att-moved/moved.txt','stored')`,
		ws, len(movedBody), movedSum, "attachments/"+ws+"/"+movedSum[:2]+"/"+movedSum); err != nil {
		t.Fatalf("seed moved attachment: %v", err)
	}
	blobRoot := t.TempDir()
	blobDir := filepath.Join(blobRoot, "attachments", ws, movedSum[:2])
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobDir, movedSum), []byte(movedBody), 0o600); err != nil {
		t.Fatal(err)
	}

	containerFor := func(id, slug string) string { return "crewship-team-" + slug + "-" + id }
	const passphrase = "dr-chat-attachment-paths"
	actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
	created, err := backup.CreateBackup(ctx, db, backup.CreateOptions{
		Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: actor,
		Passphrase: passphrase, CrewContainerName: containerFor, DockerOps: &outputOps{}, AttachmentRoot: blobRoot,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	if n := created.Manifest.Contents.AttachmentsMissing; n != 0 {
		t.Fatalf("bundle reports %d chat attachments missing; the /output section must carry them", n)
	}

	fork, err := backup.RestoreConfirmed(ctx, db, backup.RestoreOptions{
		Path: created.Path, Passphrase: passphrase, AsWorkspace: "files-copy", Actor: actor,
		DockerOps: &outputOps{}, ContainerFor: containerFor, AttachmentRoot: blobRoot,
	})
	if err != nil {
		t.Fatalf("forked restore: %v", err)
	}
	var crewID, chatID string
	if err := db.QueryRow(`SELECT id FROM crews WHERE workspace_id=? AND slug='alpha'`, fork.RestoredWorkspaceID).Scan(&crewID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT id FROM chats WHERE workspace_id=? AND title='Files'`, fork.RestoredWorkspaceID).Scan(&chatID); err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{} // filename -> key
	ids := map[string]string{}
	rs, err := db.Query(`SELECT id, filename, storage_key, chat_id FROM attachments WHERE workspace_id=? AND owner_type='chat'`, fork.RestoredWorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var id, file, key, chat string
		if err := rs.Scan(&id, &file, &key, &chat); err != nil {
			t.Fatal(err)
		}
		if chat != chatID {
			t.Fatalf("attachment %s belongs to chat %s, want the restored chat %s", id, chat, chatID)
		}
		keys[file], ids[file] = key, id
	}
	_ = rs.Close()
	wantKeys := map[string]string{
		"report.xlsx": crewID + "/alice/attachments/" + chatID + "/" + ids["report.xlsx"] + "/report.xlsx",
		"notes.txt":   crewID + "/alice/attachments/" + chatID + "/notes.txt",
	}
	for file, want := range wantKeys {
		if keys[file] != want {
			t.Errorf("%s key %q, want %q", file, keys[file], want)
		}
	}

	// The source keeps its own keys.
	var srcKey string
	if err := db.QueryRow(`SELECT storage_key FROM attachments WHERE id='att-cur'`).Scan(&srcKey); err != nil || srcKey != rows[0].key {
		t.Fatalf("source row changed: %q %v", srcKey, err)
	}

	resumeOps := &outputOps{}
	if _, err := backup.RestoreConfirmed(ctx, db, backup.RestoreOptions{
		Path: created.Path, Passphrase: passphrase, FilesOnly: true, ResumeWorkspaceID: fork.RestoredWorkspaceID,
		Actor: actor, DockerOps: resumeOps, ContainerFor: containerFor,
	}); err != nil {
		t.Fatalf("--files-only resume: %v", err)
	}
	landed := resumeOps.landed[containerFor(crewID, "alpha")]
	if landed == nil {
		t.Fatalf("no /output landed in the restored alpha crew; landed: %v", resumeOps.landed)
	}
	for file, key := range wantKeys {
		rel := strings.TrimPrefix(key, crewID+"/")
		body, ok := landed[rel]
		if !ok {
			t.Errorf("%s: nothing landed at %s, where its key points; landed %v", file, rel, landed)
			continue
		}
		if digest(body) != digest(chatOutputFiles[strings.TrimPrefix(rows[map[string]int{"report.xlsx": 0, "notes.txt": 1}[file]].key, "c_alpha/")]) {
			t.Errorf("%s landed with different bytes", file)
		}
	}
	// The moved row's old copy lands where its rewritten legacy key points, so
	// deleting the attachment in the copy finds the file.
	var movedLegacy string
	if err := db.QueryRow(`SELECT COALESCE(legacy_output_key,'') FROM attachments WHERE id=?`, ids["moved.txt"]).Scan(&movedLegacy); err != nil {
		t.Fatal(err)
	}
	if want := crewID + "/alice/attachments/" + chatID + "/" + ids["moved.txt"] + "/moved.txt"; movedLegacy != want {
		t.Errorf("moved row legacy key %q, want %q", movedLegacy, want)
	}
	if got := landed[strings.TrimPrefix(movedLegacy, crewID+"/")]; got != movedBody {
		t.Errorf("the moved row's old copy did not land at %s; landed %v", movedLegacy, landed)
	}
	for rel := range landed {
		if strings.Contains(rel, "chat-files") || strings.Contains(rel, "att-cur") || strings.Contains(rel, "att-moved") {
			t.Errorf("an entry kept the bundle's ids: %s", rel)
		}
	}
}
