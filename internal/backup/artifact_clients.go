package backup

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

const (
	artifactClientsTable  = "artifact_client_recipients"
	artifactReleasesTable = "artifact_client_releases"
)

// withoutClientLink takes the link and the code of a client out of row, a
// recipient of an App. It runs when a bundle is written, because a short code
// can be guessed from its hash, and again when one is read. The public link of
// a release goes the same way. The client, the
// answers and the messages come back; the link is revoked, so the owner
// decides anew who opens a restored App.
func withoutClientLink(table string, row map[string]any, restore bool) map[string]any {
	if table != artifactClientsTable && table != artifactReleasesTable {
		return row
	}
	out := maps.Clone(row)
	if table == artifactReleasesTable {
		// A backup from before public links has no such columns.
		for _, name := range []string{"public_id", "public_at"} {
			if _, ok := out[name]; ok {
				out[name] = nil
			}
		}
		return out
	}
	for _, name := range []string{"token_hash", "next_token_hash", "next_expires_at", "code_hash"} {
		out[name] = nil
	}
	if restore && out["revoked_at"] == nil {
		out["revoked_at"] = tsformat.Format(time.Now())
	}
	return out
}

// revokeRecoveredClientLinks is withoutClientLink for a whole database that was
// copied as it was. It reports how many links it ended.
func revokeRecoveredClientLinks(ctx context.Context, db *sql.DB) (int64, error) {
	res, err := db.ExecContext(ctx, `UPDATE artifact_client_recipients SET revoked_at=COALESCE(revoked_at,?),token_hash=NULL,next_token_hash=NULL,next_expires_at=NULL,code_hash=NULL
		WHERE revoked_at IS NULL OR token_hash IS NOT NULL OR next_token_hash IS NOT NULL OR code_hash IS NOT NULL`, tsformat.Format(time.Now()))
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return 0, nil
		}
		return 0, fmt.Errorf("backup: revoke client links: %w", err)
	}
	public, err := db.ExecContext(ctx, `UPDATE artifact_client_releases SET public_id=NULL,public_at=NULL WHERE public_id IS NOT NULL`)
	if err != nil {
		return 0, fmt.Errorf("backup: turn off public links: %w", err)
	}
	ended, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	off, err := public.RowsAffected()
	return ended + off, err
}

// clientNotices are what the source ID of an Inbox notice about a client starts
// with, before the client's ID.
var clientNotices = []string{"client-answers:", "client-message:"}

// withoutErasedClients takes out of dump the clients whose data was erased on
// this installation after the backup, with all they wrote and the notices that
// name them. It runs before a copy gets new IDs.
func withoutErasedClients(ctx context.Context, db rowQuerier, dump *DBDump) error {
	if dump == nil || len(dump.Tables[artifactClientsTable])+len(dump.Tables["artifact_client_answers"])+len(dump.Tables["artifact_client_messages"])+len(dump.Tables["inbox_items"]) == 0 {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT recipient_id FROM artifact_client_erasures`)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return nil
		}
		return fmt.Errorf("backup: read erased clients: %w", err)
	}
	defer rows.Close()
	erased := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		erased[id] = true
	}
	if err := rows.Err(); err != nil || len(erased) == 0 {
		return err
	}
	about := func(column string) func(map[string]any) bool {
		return func(row map[string]any) bool { return erased[rowString(row, column)] }
	}
	for table, drop := range map[string]func(map[string]any) bool{
		artifactClientsTable:       about("id"),
		"artifact_client_answers":  about("recipient_id"),
		"artifact_client_messages": about("recipient_id"),
		"inbox_items": func(row map[string]any) bool {
			for _, prefix := range clientNotices {
				if rest, ok := strings.CutPrefix(rowString(row, "source_id"), prefix); ok {
					id, _, _ := strings.Cut(rest, ":")
					return erased[id]
				}
			}
			return false
		},
	} {
		if kept := dump.Tables[table]; slices.ContainsFunc(kept, drop) {
			dump.Tables[table] = slices.DeleteFunc(slices.Clone(kept), drop)
		}
	}
	return nil
}
