package backup_test

import (
	"fmt"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/journal"
)

// Neither source has live entries. Only the compacted chain needs a
// re-sign notice, and that notice must follow its validated checkpoint.
func TestJournalForkWithoutLiveEntries(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		checkpoints, notices int
	}{
		{"empty", 0, 0},
		{"checkpoint only", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openMigratedDB(t)
			ws := seedWorkspace(t, db)
			seedJournalChain(t, db, ws, tc.checkpoints)
			if _, err := db.ExecContext(ctx, "INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('owner',?,'u_admin','OWNER')", ws); err != nil {
				t.Fatal(err)
			}
			var hash, removedJSON, mac string
			if tc.checkpoints != 0 {
				if err := db.QueryRowContext(ctx, "SELECT entry_hash FROM journal_entries WHERE workspace_id=? AND seq=1", ws).Scan(&hash); err != nil {
					t.Fatal(err)
				}
				removed := []journal.RemovedEntry{{Seq: 1, Hash: hash}}
				removedJSON = fmt.Sprintf(`[{"seq":1,"hash":%q}]`, hash)
				mac = journal.CheckpointMAC(journal.ChainKeyFromEnv(), ws, removed)
				if _, err := db.ExecContext(ctx, `INSERT INTO journal_chain_checkpoints(id,workspace_id,removed_json,mac) VALUES('checkpoint',?,?,?)`,
					ws, removedJSON, mac); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, "DELETE FROM journal_entries WHERE workspace_id=? AND seq=1", ws); err != nil {
					t.Fatal(err)
				}
			}
			check := func(id string, notices int) {
				t.Helper()
				var exists bool
				if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workspaces WHERE id=?)", id).Scan(&exists); err != nil || !exists {
					t.Fatalf("workspace missing: %v", err)
				}
				if id == ws && tc.checkpoints != 0 {
					var originalID, originalJSON, originalMAC string
					err := db.QueryRowContext(ctx, `SELECT id, removed_json, mac FROM journal_chain_checkpoints
						WHERE workspace_id=?`, ws).Scan(&originalID, &originalJSON, &originalMAC)
					if err != nil || originalID != "checkpoint" || originalJSON != removedJSON || originalMAC != mac {
						t.Fatalf("source checkpoint changed: %v", err)
					}
				}
				if notices != 0 {
					var seq int64
					var prev string
					err := db.QueryRowContext(ctx, `SELECT seq, prev_hash FROM journal_entries
						WHERE workspace_id=? AND entry_type=?`, id, journal.EntryBackupChainResigned).Scan(&seq, &prev)
					if err != nil || seq != 2 || hash == "" || prev != hash {
						t.Fatalf("notice does not continue compacted chain: seq=%d err=%v", seq, err)
					}
				}
				var originals, added, checkpoints int
				err := db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE entry_type!=?), count(*) FILTER (WHERE entry_type=?),
					(SELECT count(*) FROM journal_chain_checkpoints WHERE workspace_id=?) FROM journal_entries WHERE workspace_id=?`,
					journal.EntryBackupChainResigned, journal.EntryBackupChainResigned, id, id).Scan(&originals, &added, &checkpoints)
				if err != nil || originals != 0 || added != notices || checkpoints != tc.checkpoints {
					t.Fatalf("originals=%d notices=%d checkpoints=%d err=%v", originals, added, checkpoints, err)
				}
				verified, err := journal.VerifyChain(ctx, db, id)
				if err != nil {
					t.Fatal(err)
				}
				if !verified.OK || verified.Count != notices || verified.Checkpoints != checkpoints {
					t.Fatalf("chain ok=%t checked=%d checkpoints=%d", verified.OK, verified.Count, verified.Checkpoints)
				}
			}
			check(ws, 0)
			actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
			const pass = "journal-fork-count-fixture"
			bundle, err := backup.CreateBackup(ctx, db, backup.CreateOptions{
				Scope: backup.ScopeWorkspace, WorkspaceID: ws, Actor: actor,
				Passphrase: pass, OutputDir: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if n, ok := bundle.Manifest.Contents.TableRowCounts["journal_entries"]; !ok || n != 0 {
				t.Fatalf("manifest entries=%d present=%v", n, ok)
			}
			res, err := backup.RestoreConfirmed(ctx, db, backup.RestoreOptions{
				Path: bundle.Path, Actor: actor, Passphrase: pass, AsWorkspace: "journal-copy",
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.RestoredWorkspaceID == "" || res.RestoredWorkspaceID == ws {
				t.Fatal("expected a distinct workspace")
			}
			if res.JournalEntriesResigned != 0 || res.JournalCheckpointsResigned != tc.checkpoints ||
				backup.ClassifyRestore(res, nil) != backup.RestoreResultOK {
				t.Fatalf("entries=%d checkpoints=%d payload gaps=%d insert gaps=%d",
					res.JournalEntriesResigned, res.JournalCheckpointsResigned,
					len(res.PayloadRowCountMismatches), len(res.RowsInsertedShortfalls))
			}
			check(ws, 0)
			check(res.RestoredWorkspaceID, tc.notices)
			t.Logf("source=0 fork_originals=0 fork_notices=%d checkpoints_each=%d", tc.notices, tc.checkpoints)
		})
	}
}
