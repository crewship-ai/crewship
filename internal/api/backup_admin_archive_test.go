package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/crewship-ai/crewship/internal/backup"
)

// A workspace ADMIN makes, downloads and opens a backup with a passphrase of
// their own. It has the workspace in it and nobody's password.
func TestBackup_WorkspaceAdminOpensAnArchiveWithoutPasswords(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newInstanceFixture(t)
	const pass, hash, name = "workspace-admin-own-pass-1", "$2a$10$synthetic-password-hash-of-the-owner", "synthetic-crew-name"
	execOrFatal(t, f.db, `UPDATE users SET hashed_password=?`, hash)
	execOrFatal(t, f.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew-old','ws-old',?,'crew-old')`, name)
	execOrFatal(t, f.db, `INSERT INTO crew_members(id,crew_id,user_id,role) VALUES('cm-boss','crew-old','boss','MANAGER')`)
	for scope, body := range map[string]string{
		"workspace": `{"scope":"workspace","passphrase":"` + pass + `"}`,
		"crew":      `{"scope":"crew","crew_id":"crew-old","passphrase":"` + pass + `"}`,
	} {
		t.Run(scope, func(t *testing.T) {
			rr := f.do(f.wsAdmin, "POST", "/api/v1/admin/backups?workspace_id=ws-old", body)
			wantCode(t, rr, http.StatusCreated, "create")
			var created struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			rr = f.do(f.wsAdmin, "GET", "/api/v1/admin/backups/download?workspace_id=ws-old&path="+url.QueryEscape(created.Path), "")
			wantCode(t, rr, http.StatusOK, "download")
			_, sealed, err := backup.ReadBundle(rr.Body)
			if err != nil {
				t.Fatal(err)
			}
			opened, err := backup.DecryptStreamPassphrase(sealed, pass)
			if err != nil {
				t.Fatal(err)
			}
			unpacked, err := zstd.NewReader(opened)
			if err != nil {
				t.Fatal(err)
			}
			defer unpacked.Close()
			archive, err := io.ReadAll(unpacked)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(archive, []byte(name)) {
				t.Fatal("the crew is not in the archive, so this looks in the wrong place")
			}
			if bytes.Contains(archive, []byte(hash)) {
				t.Error("the archive has the owner's password hash")
			}
		})
	}
}
