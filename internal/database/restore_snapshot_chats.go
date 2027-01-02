package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Before an upgrade, adding a person to a chat that was used for a private
// artifact closed it for everybody. The upgrade opens it again, for its author
// only. A snapshot from before still has the group, so going back would give
// the others a place in it that nobody has now. The restored copy therefore
// gets the same repair, and only when the record of it is exact: the same chats
// and the same people as in the snapshot. The snapshot itself never changes.

// SnapshotChats says what the restored copy keeps from that repair.
type SnapshotChats struct {
	Chats  []string `json:"chats"`  // private again, as the upgrade made them
	People int      `json:"people"` // left out of them
}

type repairedChat struct {
	id     string
	people []string // "<role>\x00<joined_at>\x00<user>", sorted
}

// chatRepairRun is the summary that the repair wrote, as the attempt keeps it.
type chatRepairRun struct {
	ID       string `json:"repair_id"`
	Repaired int    `json:"repaired"`
	Closed   int    `json:"left_closed"`
}

const (
	chatRepairTable   = "private_artifact_chat_repair_runs"
	selectUpgradeRuns = `SELECT repair_id,repaired_count,left_closed_count FROM private_artifact_chat_repair_runs WHERE source='upgrade' AND migration_version=?`
)

// bindChatRepair ties the repair to the upgrade that is running, in the
// transaction of the repair itself.
func bindChatRepair(ctx context.Context, tx *sql.Tx) error {
	var run chatRepairRun
	if err := tx.QueryRowContext(ctx, selectUpgradeRuns, privateArtifactGroupChatsVersion).Scan(&run.ID, &run.Repaired, &run.Closed); err != nil {
		return fmt.Errorf("read the summary of repaired chats: %w", err)
	}
	return recordInUpgrade(ctx, tx, "chat_repair", run)
}

// boundChatRepair returns the state of the upgrade that recorded this repair,
// when the snapshot is the one from before that same upgrade. It does not ask
// whether somebody chose a snapshot of unknown origin knowingly.
func boundChatRepair(current *sql.DB, snapshotPath string, run chatRepairRun) (state string, err error) {
	records, err := recordedInUpgrades[chatRepairRun](current, "chat_repair")
	if err != nil {
		return "", err
	}
	var ids []string
	for id, recorded := range records {
		if recorded == run {
			ids = append(ids, id)
		}
	}
	if len(ids) != 1 {
		return "", errors.New("no record of an upgrade says that it made this repair")
	}
	return boundUpgrade(current, snapshotPath, ids[0])
}

// repairableChats lists the chats that the upgrade had to repair. A database
// from before chats were marked has none: the mark was given to private ones only.
func repairableChats(db *sql.DB) ([]string, error) {
	columns, err := columnsOf(db, "chats")
	if err != nil || !columns["private_artifact_author_user_id"] {
		return nil, err
	}
	return chatIDs(db, `SELECT c.id FROM chats c WHERE `+privateArtifactGroupRepairable+` ORDER BY c.id`)
}

func chatIDs(db *sql.DB, query string) ([]string, error) {
	var ids []string
	err := eachRow(db, query, func(scan func(...any) error) error {
		var id string
		err := scan(&id)
		ids = append(ids, id)
		return err
	})
	return ids, err
}

// readRepairedChats returns the chats of the snapshot that the upgrade made
// private again. Anything that does not add up is an error.
func readRepairedChats(current, snapshot *sql.DB, dbPath, snapshotPath string) (chats []repairedChat, err error) {
	after, err := haveTables(current, chatRepairTable)
	if err != nil || !after {
		return nil, err // the upgrade has not come to the repair, so the chats are as they were
	}
	if before, err := haveTables(snapshot, chatRepairTable); err != nil || before {
		return nil, err // the snapshot is from after the repair
	}
	var runs []chatRepairRun
	if err := eachRow(current, fmt.Sprintf(strings.Replace(selectUpgradeRuns, "?", "%d", 1), privateArtifactGroupChatsVersion), func(scan func(...any) error) error {
		var run chatRepairRun
		err := scan(&run.ID, &run.Repaired, &run.Closed)
		runs = append(runs, run)
		return err
	}); err != nil {
		return nil, err
	}
	if len(runs) != 1 {
		return nil, fmt.Errorf("there are %d summaries of what the upgrade did with closed chats, not one", len(runs))
	}
	recorded, err := chatIDs(current, `SELECT chat_id FROM private_artifact_chat_repairs WHERE source='upgrade' ORDER BY chat_id`)
	if err != nil {
		return nil, err
	}
	before, err := repairableChats(snapshot)
	if err != nil {
		return nil, fmt.Errorf("read the closed chats of the snapshot: %w", err)
	}
	if len(before) != runs[0].Repaired {
		return nil, fmt.Errorf("the upgrade made %d chat(s) private again, and the snapshot has %d closed one(s)", runs[0].Repaired, len(before))
	}
	for _, id := range recorded {
		if !slices.Contains(before, id) {
			return nil, fmt.Errorf("the upgrade has a record of chat %s, which was not closed in the snapshot", id)
		}
	}
	missing := 0
	for _, id := range before {
		if slices.Contains(recorded, id) {
			continue
		}
		// The record goes away with its chat. While the chat is there, it has to be too.
		var exists int
		if err := current.QueryRow(`SELECT count(*) FROM chats WHERE id=?`, id).Scan(&exists); err != nil {
			return nil, err
		}
		if exists != 0 {
			return nil, fmt.Errorf("chat %s was closed in the snapshot and there is no record of what the upgrade did with it", id)
		}
		missing++
	}
	if missing > 0 {
		return nil, fmt.Errorf("%d chat(s) that the upgrade made private again are not in the current database any more. The snapshot still has them, and the next upgrade would open them again. Nothing was changed. Keep the current database %s and the copy from before the upgrade %s, and write to us", missing, dbPath, snapshotPath)
	}
	if len(before) == 0 {
		return nil, nil
	}
	state, err := boundChatRepair(current, snapshotPath, runs[0])
	if err != nil {
		return nil, fmt.Errorf("the upgrade made %d chat(s) private again: %w", runs[0].Repaired, err)
	}
	if state != attemptDone {
		return nil, fmt.Errorf("the upgrade made %d chat(s) private again and did not finish. Start the newer version, let it finish the upgrade, stop it and run this again", runs[0].Repaired)
	}

	type record struct {
		id, workspace, author, agent string
		removed                      int
	}
	var records []record
	if err := eachRow(current, `SELECT chat_id,workspace_id,author_user_id,agent_id,removed_count,repair_id FROM private_artifact_chat_repairs WHERE source='upgrade' ORDER BY chat_id`, func(scan func(...any) error) error {
		var r record
		var repair string
		if err := scan(&r.id, &r.workspace, &r.author, &r.agent, &r.removed, &repair); err != nil {
			return err
		}
		if repair != runs[0].ID {
			return fmt.Errorf("the chat %s was repaired by something else", r.id)
		}
		records = append(records, r)
		return nil
	}); err != nil {
		return nil, err
	}
	for _, r := range records {
		recorded, err := chatPeople(current, "private_artifact_chat_repair_people", r.id, `user_id<>?`, r.author)
		if err != nil {
			return nil, err
		}
		if len(recorded) != r.removed {
			return nil, fmt.Errorf("chat %s: %d person(s) were left out and the record names %d, somebody may have been erased", r.id, r.removed, len(recorded))
		}
		authors := [2][]string{}
		for i, side := range []struct {
			name, visibility string
			db               *sql.DB
			others           []string
		}{{"the current database", "private", current, nil}, {"the snapshot", "group", snapshot, recorded}} {
			var valid int
			if err := side.db.QueryRow(`SELECT count(*) FROM chats c WHERE c.id=? AND c.workspace_id=? AND c.created_by=? AND c.agent_id=? AND `+ // nosemgrep: gosql-sqli — constants
				strings.Replace(privateArtifactGroupRepairable, "c.visibility='group'", "c.visibility='"+side.visibility+"'", 1), r.id, r.workspace, r.author, r.agent).Scan(&valid); err != nil {
				return nil, fmt.Errorf("chat %s in %s: %w", r.id, side.name, err)
			}
			if valid != 1 {
				return nil, fmt.Errorf("chat %s: in %s it is not a %s chat of the same author and agent", r.id, side.name, side.visibility)
			}
			others, err := chatPeople(side.db, "chat_participants", r.id, `user_id<>?`, r.author)
			if err != nil {
				return nil, err
			}
			if !slices.Equal(others, side.others) {
				return nil, fmt.Errorf("chat %s: the people in %s are not those of the record", r.id, side.name)
			}
			if authors[i], err = chatPeople(side.db, "chat_participants", r.id, `user_id=?`, r.author); err != nil {
				return nil, err
			}
		}
		if !slices.Equal(authors[0], authors[1]) {
			return nil, fmt.Errorf("chat %s: its author has another place in it than in the snapshot", r.id)
		}
		chats = append(chats, repairedChat{r.id, recorded})
	}
	return chats, nil
}

func chatPeople(db *sql.DB, table, chat, where, user string) ([]string, error) {
	rows, err := db.Query(`SELECT role||char(0)||joined_at||char(0)||user_id FROM `+table+` WHERE chat_id=? AND `+where, chat, user) // nosemgrep: gosql-sqli — constants
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var people []string
	for rows.Next() {
		var person string
		if err := rows.Scan(&person); err != nil {
			return nil, err
		}
		people = append(people, person)
	}
	slices.Sort(people)
	return people, rows.Err()
}

// repairStagedChats does in a copy of the snapshot what the upgrade did, to
// exactly these chats and people.
func repairStagedChats(path string, chats []repairedChat) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	one := func(query string, args ...any) error {
		done, err := tx.Exec(query, args...)
		if err != nil {
			return err
		}
		if n, err := done.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, fmt.Errorf("%d rows changed, not one", n))
		}
		return nil
	}
	for _, chat := range chats {
		for _, person := range chat.people {
			parts := strings.SplitN(person, "\x00", 3)
			if err := one(`DELETE FROM chat_participants WHERE chat_id=? AND role=? AND joined_at=? AND user_id=?`, chat.id, parts[0], parts[1], parts[2]); err != nil {
				return fmt.Errorf("leave a person out of chat %s: %w", chat.id, err)
			}
		}
		if err := one(`UPDATE chats SET visibility='private' WHERE id=? AND visibility='group'`, chat.id); err != nil {
			return fmt.Errorf("make chat %s private: %w", chat.id, err)
		}
	}
	return errors.Join(tx.Commit(), db.Close())
}

func snapshotChats(chats []repairedChat) SnapshotChats {
	var out SnapshotChats
	for _, chat := range chats {
		out.Chats = append(out.Chats, chat.id)
		out.People += len(chat.people)
	}
	return out
}

// repairedSnapshot is a private copy of the snapshot with the repair, for the
// comparison. The caller removes it.
func repairedSnapshot(dbPath, snapshotPath string, repair snapshotRepair) (*sql.DB, func(), error) {
	parent := filepath.Dir(dbPath)
	info, err := os.Stat(snapshotPath)
	if err != nil {
		return nil, nil, err
	}
	free, err := freeBytes(parent)
	if err != nil {
		return nil, nil, fmt.Errorf("read the free space for a copy of the snapshot: %w", err)
	}
	if need := info.Size() + 32<<20; free < need {
		return nil, nil, fmt.Errorf("not enough free space in %s to compare a copy of the snapshot: %s needed, %s free", parent, megabytes(need), megabytes(free))
	}
	dir, err := os.MkdirTemp(parent, filepath.Base(dbPath)+".reading-*")
	if err != nil {
		return nil, nil, err
	}
	remove := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "snapshot.db")
	if err := copyDatabaseFile(snapshotPath, path); err != nil {
		remove()
		return nil, nil, err
	}
	if err := repair.apply(path); err != nil {
		remove()
		return nil, nil, err
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}).String())
	if err != nil {
		remove()
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	return db, func() { _ = db.Close(); remove() }, nil
}
