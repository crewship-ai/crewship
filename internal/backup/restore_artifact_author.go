package backup

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
)

// An artifact that is gone comes back to its author alone: the same account,
// active and a full member of the workspace today. The folder, the crew and the
// people it was shared with do not return. Without such an author it stays in
// the backup, and the list says why.
const (
	authorNone = "Artifacts that an agent made for a crew: no person is recorded as their author"
	authorGone = "Artifacts whose author is not an active full member of the workspace"

	stillInBackup = "They are still in the backup. A restore of the whole instance brings them back."
)

// authorHoldsSQL is the rule for who may be given an artifact here.
const authorHoldsSQL = `SELECT EXISTS(SELECT 1 FROM workspace_members m JOIN users u ON u.id=m.user_id AND u.suspended_at IS NULL
	WHERE m.workspace_id=? AND m.user_id=? AND NOT EXISTS(SELECT 1 FROM workspace_members guest WHERE guest.user_id=m.user_id AND guest.access_mode='restricted'))`

// artifactAuthor is the owner, or whoever wrote the first version of an
// artifact that belongs to a crew. A later edit makes nobody the author.
func artifactAuthor(dump *DBDump, page map[string]any) string {
	if owner := rowString(page, "owner_user_id"); owner != "" {
		return owner
	}
	for _, row := range dump.Tables["page_versions"] {
		if rowString(row, "page_id") == rowString(page, "id") && rowString(row, "seq") == "1" && rowString(row, "author_agent_id") == "" {
			return rowString(row, "author_user_id")
		}
	}
	return ""
}

// giveToAuthors makes the returning artifacts private and says which of them
// have nobody to return to.
func (k *keptArtifacts) giveToAuthors(ctx context.Context, db collabRestoreQuerier, dump *DBDump) error {
	private := RestoreChange{What: "Artifacts that only their author sees now", State: RestoredRestricted, Next: "Share the artifact again, or move it to a folder."}
	none := RestoreChange{What: authorNone, State: RestoredNot, Next: stillInBackup}
	gone := RestoreChange{What: authorGone, State: RestoredNot, Next: stillInBackup}
	k.unowned = map[string]bool{}
	for _, row := range dump.Tables["pages"] {
		id := rowString(row, "id")
		if k.pages[id] {
			continue
		}
		author, holds := artifactAuthor(dump, row), false
		if author != "" {
			if err := db.QueryRowContext(ctx, authorHoldsSQL, k.workspace, author).Scan(&holds); err != nil {
				return fmt.Errorf("backup: look for the author of an artifact: %w", err)
			}
		}
		switch {
		case author == "":
			none.add(row)
		case !holds:
			gone.add(row)
		default:
			if rowString(row, "owner_crew_id") != "" || rowString(row, "folder_id") != "" || rowString(row, "private_audience") != "1" {
				private.add(row)
			}
			row["owner_user_id"], row["owner_crew_id"], row["folder_id"] = author, nil, nil
			row["private_audience"], row["chat_document_hidden"] = 1, 0
			continue
		}
		k.unowned[id], k.archive[pageArchiveKey(id)] = true, true
	}
	for _, change := range []RestoreChange{none, gone, private} {
		if change.Count > 0 {
			slices.Sort(change.Names)
			k.changes = append(k.changes, change)
		}
	}
	return nil
}

func (c *RestoreChange) add(row map[string]any) {
	c.Count++
	if name := ownName(row); name != "" && len(c.Names) < maxChangeNames && !slices.Contains(c.Names, name) {
		c.Names = append(c.Names, name)
	}
}

// authorsStillHold runs in the restore's transaction, before anything is written.
func authorsStillHold(ctx context.Context, tx *sql.Tx, workspace string, dump *DBDump) error {
	for _, row := range dump.Tables["pages"] {
		var holds bool
		if err := tx.QueryRowContext(ctx, authorHoldsSQL, workspace, rowString(row, "owner_user_id")).Scan(&holds); err != nil {
			return fmt.Errorf("backup: look for the author of an artifact: %w", err)
		}
		if !holds {
			return ErrArtifactsChanged
		}
	}
	return nil
}
