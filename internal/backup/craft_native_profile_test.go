package backup_test

import (
	"bytes"
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func TestCraftNativeProfileBackupPreservesExactPinsAndWholeVersions(t *testing.T) {
	for _, app := range []string{"wordcraft", "gridcraft"} {
		t.Run(app, func(t *testing.T) {
			source := openDurableArtifactBackupDB(t)
			ws := seedWorkspace(t, source)
			scope := mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: "native-backup"}
			if _, err := source.Exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES(?,?,?,'Native','u_admin','{}')`, scope.ArtifactID, ws, scope.ArtifactID); err != nil {
				t.Fatal(err)
			}
			principal := mooring.EditLeasePrincipal{ActorID: "u_admin", SessionID: "source-connection"}
			store := func(db *sql.DB) *mooring.NativeStore {
				leases := mooring.NewEditLeaseStore(db, mooring.EditLeaseConfig{Enabled: true, Clock: recoveredOwnerClock{}, TTL: time.Minute, Authority: func(context.Context, *sql.Tx, mooring.EditLeaseAccess) error { return nil }})
				return mooring.NewNativeStore(db, mooring.NativeStoreConfig{Enabled: true, Application: app, EngineRevision: strings.Repeat("a", 40), EngineSHA256: strings.Repeat("b", 64), EditorBundle: strings.Repeat("c", 64), Leases: leases, Authorize: func(context.Context, *sql.Tx, mooring.EditLeaseScope, string) (mooring.EditLeasePrincipal, error) {
					return principal, nil
				}, Validate: func(context.Context, []byte) error { return nil }})
			}
			s := store(source)
			lease, _, err := s.Initialize(t.Context(), scope, principal, []byte(`{"v":1}`))
			if err != nil {
				t.Fatal(err)
			}
			raw := []byte(`{"native":"whole original model","media":"AP+AwAA="}`)
			if _, err = s.Save(t.Context(), lease, 1, raw); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			digest := seedAttachment(t, source, root, ws, "att_blobchat", "original upload")
			name := map[string]string{"wordcraft": "notes.docx", "gridcraft": "notes.xlsx"}[app]
			var shared any
			if app == "gridcraft" {
				shared = "2026-12-18T00:00:00Z"
			}
			if _, err = source.Exec("INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('chat_blob',?,'a_alice','u_admin','private')", ws); err != nil {
				t.Fatal(err)
			}
			if _, err = source.Exec("UPDATE attachments SET owner_type='chat',mission_id=NULL,chat_id='chat_blob',storage='blob',filename=?,state='stored' WHERE id='att_blobchat'", name); err != nil {
				t.Fatal(err)
			}
			if _, err = source.Exec("UPDATE pages SET private_audience=1 WHERE id=?", scope.ArtifactID); err != nil {
				t.Fatal(err)
			}
			if _, err = source.Exec("INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,attachment_id,source_sha256,application,state,created_by,ready_at,shared_at) VALUES(?,?,'chat_blob','att_blobchat',?,?,'ready','u_admin',datetime('now'),?)", scope.ArtifactID, ws, digest, app, shared); err != nil {
				t.Fatal(err)
			}
			dump, err := backup.DumpWorkspace(t.Context(), source, ws)
			if err != nil || len(dump.Tables["chat_attachment_documents"]) != 1 {
				t.Fatalf("missing binding: %v", err)
			}
			page := dump.Tables["pages"][0]
			page["private_audience"] = 0
			if err = backup.RemapIDs(t.Context(), source, dump); err == nil || !strings.Contains(err.Error(), "audience mismatch") {
				t.Fatalf("widened private audience: %v", err)
			}
			page["private_audience"] = 1
			dump.Tables["chat_attachment_documents"][0]["source_sha256"] = strings.Repeat("0", 64)
			if err = backup.RemapIDs(t.Context(), source, dump); err == nil || !strings.Contains(err.Error(), "inconsistent chat attachment document") {
				t.Fatalf("tampered fork: %v", err)
			}
			actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
			for _, visibility := range []string{"private", "group"} {
				// Adding a participant promotes the chat only, leaving the page private.
				if visibility == "group" {
					if _, err := source.Exec("UPDATE chats SET visibility='group' WHERE id='chat_blob'"); err != nil {
						t.Fatal(err)
					}
				}
				created, err := backup.CreateBackup(t.Context(), source, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), AttachmentRoot: root, Passphrase: "native-roundtrip-passphrase", Actor: actor})
				if err != nil {
					t.Fatal(err)
				}
				for _, fork := range []bool{false, true} {
					t.Run(visibility+"/"+map[bool]string{false: "same", true: "fork"}[fork], func(t *testing.T) {
						target := openDurableArtifactBackupDB(t)
						opts := backup.RestoreOptions{Path: created.Path, AttachmentRoot: t.TempDir(), Passphrase: "native-roundtrip-passphrase", Actor: actor}
						if fork {
							opts.AsWorkspace = "native-fork"
						}
						if _, err := backup.RestoreConfirmed(t.Context(), target, opts); err != nil {
							t.Fatal(err)
						}
						var restored mooring.EditLeaseScope
						if err = target.QueryRow(`SELECT workspace_id,page_id FROM craft_native_documents`).Scan(&restored.WorkspaceID, &restored.ArtifactID); err != nil {
							t.Fatal(err)
						}
						if fork && (restored.WorkspaceID == ws || restored.ArtifactID == scope.ArtifactID) {
							t.Fatal("native profile fork not remapped")
						}
						var chat, file string
						var hidden bool
						if err = target.QueryRow(`SELECT d.chat_id,d.attachment_id,p.chat_document_hidden FROM chat_attachment_documents d JOIN pages p ON p.id=d.page_id JOIN chats c ON c.id=d.chat_id
 WHERE c.visibility=? AND d.page_id=? AND d.workspace_id=? AND d.state='ready' AND p.private_audience=1 AND d.shared_at IS ?`, visibility, restored.ArtifactID, restored.WorkspaceID, shared).Scan(&chat, &file, &hidden); err != nil || hidden != (shared == nil) || (chat != "chat_blob") != fork || (file != "att_blobchat") != fork {
							t.Fatalf("restored binding: %s %s hidden=%v err=%v", chat, file, hidden, err)
						}
						state, err := store(target).Read(t.Context(), restored)
						if err != nil || state.LatestVersion != 2 || !bytes.Equal(state.Manifest.Files["document.json"].Content, raw) {
							t.Fatalf("native profile/history lost: %+v %v", state, err)
						}
						var count int
						if err = target.QueryRow(`SELECT count(*) FROM mooring_edit_leases`).Scan(&count); err != nil || count != 0 {
							t.Fatalf("source capability transported: %d %v", count, err)
						}
					})
				}
			}
		})
	}
}
