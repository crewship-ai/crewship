package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/safepath"
)

// ErrTrashChanged stops a restore when something in the trash, or what uses it,
// changed between the first look and the write. Nothing was written.
var ErrTrashChanged = errors.New("backup: something in the trash changed in the workspace while the restore was starting; run the restore again")

var errTrashLoss = errors.New("backup: the restore would have changed something that is here today. Nothing was restored")

const agentSlugReservations = "agent_slug_reservations"

// elsewhere is what a person can do when a part cannot be left out.
const elsewhere = "Use a newer backup of this workspace. To look at older data you need a backup of the whole instance that was made then; a workspace backup is not enough. Recover it into an empty folder: crewship recover --bundle <instance-bundle> --identity <key-file> --data-dir <empty-dir>"

// keptTrash are the bundle's agents, crews, routines and the like that are in
// the trash here and stay there. To bring one back its row has to be written
// anew, and the database removes or changes what hangs on the old row. So it
// returns only when nothing here uses it and nobody took its place.
type keptTrash struct {
	things           map[string]map[string]*trashed // by table and id
	bundle           map[string][]map[string]any    // the bundle's rows of those tables, as they came
	same             map[string]map[string]any      // rows of the bundle that were compared, as they came
	rows             map[string]int                 // left out, per table
	changes          []RestoreChange
	schema           *trashSchema
	again            []rowHere // today's rows that go with the old row and come back the same
	guarded          []string  // temporary copies of today's keys
	guardedAddresses bool
	names            []map[string]any // the bundle's reserved names, as they came

	// Folders by the slug of a crew in the bundle, only for a crew with an agent
	// that does not return: that agent's, everybody's, and those of nobody known.
	filesStay, filesKnown map[string]map[string]bool
	filesUnclear          map[string]bool
}

type rowHere struct {
	table string
	row   map[string]any
}

type trashed struct {
	table, id     string
	today, bundle map[string]any
	why           string // it stays; empty when it returns
	absent        bool   // it is not here at all, and another one has its name or place
}

// silent: it was in the trash already when the backup was made, so nobody
// expects it back. It stays as it is, and only what is left out is counted.
func (t *trashed) silent() bool { return !t.absent && rowString(t.bundle, "deleted_at") != "" }

func (t *trashed) String() string {
	name := ownName(t.bundle)
	if name == "" {
		return t.id
	}
	return name + " (" + t.id + ")"
}

// rowLink is a foreign key, or a trigger that deletes like one.
type rowLink struct {
	table, ref string
	from, to   []string
	action     string
	nullable   bool
}

type uniqueIndex struct {
	columns, collations []string // a column without a name is an expression
	where               string
}

type trashSchema struct {
	keys     map[string][]string
	columns  map[string][]string
	links    map[string][]rowLink // by the table they point at
	order    map[string]int
	replaces []string        // tables where a row in the trash is written anew
	opaque   map[string]bool // deleting a row of it deletes others that no key names
	indexes  map[string][]uniqueIndex
}

var (
	deleteTrigger = regexp.MustCompile(`(?i)\bDELETE\s+ON\b`)
	triggerDelete = regexp.MustCompile(`(?i)\bDELETE\s+FROM\s+"?(\w+)"?`)
	triggerMatch  = regexp.MustCompile(`(?i)\bDELETE\s+FROM\s+"?(\w+)"?\s+WHERE\s[^;]*?\b(\w+)\s*=\s*OLD\.(\w+)`)
	indexWhere    = regexp.MustCompile(`(?is)\)\s*WHERE\s+(.*)$`)
)

func readTrashSchema(ctx context.Context, tx *sql.Tx) (*trashSchema, error) {
	s := &trashSchema{keys: map[string][]string{}, columns: map[string][]string{}, links: map[string][]rowLink{}, order: map[string]int{}, opaque: map[string]bool{}, indexes: map[string][]uniqueIndex{}}
	each := func(query string, scan func(*sql.Rows) error) error {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("backup: read the schema: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return fmt.Errorf("backup: read the schema: %w", err)
			}
		}
		return rows.Err()
	}
	const tables = `sqlite_master m WHERE m.type='table' AND m.name NOT LIKE 'sqlite_%' AND m.sql NOT LIKE 'CREATE VIRTUAL%'`
	required, names := map[string]bool{}, map[string]string{}
	if err := each(`SELECT m.name,c.name,c."notnull",c.pk FROM pragma_table_info(m.name) c JOIN `+tables+` ORDER BY m.name,c.pk,c.cid`, func(rows *sql.Rows) error {
		var table, column string
		var notNull, pk int
		if err := rows.Scan(&table, &column, &notNull, &pk); err != nil {
			return err
		}
		names[strings.ToLower(table)] = table
		s.columns[table] = append(s.columns[table], column)
		if pk > 0 {
			s.keys[table] = append(s.keys[table], column)
		}
		required[table+"."+column] = notNull != 0 || pk > 0
		return nil
	}); err != nil {
		return nil, err
	}
	var all []*rowLink
	last := ""
	if err := each(`SELECT m.name,f.id,f."table",f."from",f."to",f.on_delete FROM pragma_foreign_key_list(m.name) f JOIN `+tables+` ORDER BY m.name,f.id,f.seq`, func(rows *sql.Rows) error {
		var table, ref, from, action string
		var to sql.NullString
		var id int
		if err := rows.Scan(&table, &id, &ref, &from, &to, &action); err != nil {
			return err
		}
		if key := fmt.Sprint(table, " ", id); key != last {
			last = key
			if name := names[strings.ToLower(ref)]; name != "" {
				ref = name
			}
			all = append(all, &rowLink{table: table, ref: ref, action: strings.ToUpper(action)})
		}
		link := all[len(all)-1]
		link.from = append(link.from, from)
		if to.Valid && to.String != "" {
			link.to = append(link.to, to.String)
		}
		link.nullable = link.nullable || !required[table+"."+from]
		return nil
	}); err != nil {
		return nil, err
	}
	for _, link := range all {
		if len(link.to) == 0 {
			link.to = s.keys[link.ref]
		}
		if len(link.to) != len(link.from) {
			return nil, fmt.Errorf("backup: cannot tell what %s points at in %s", link.table, link.ref)
		}
		s.links[link.ref] = append(s.links[link.ref], *link)
	}
	for i, table := range BackupTables {
		s.order[table] = i
		if has := s.columns[table]; slices.Contains(has, "id") && slices.Contains(has, "deleted_at") && !revocationTombstoneTables[table] {
			s.replaces = append(s.replaces, table)
		}
	}
	return s, each(`SELECT tbl_name,sql FROM sqlite_master WHERE type='trigger' ORDER BY name`, func(rows *sql.Rows) error {
		var table, body string
		if err := rows.Scan(&table, &body); err != nil {
			return err
		}
		if !deleteTrigger.MatchString(body) {
			return nil
		}
		found := triggerMatch.FindAllStringSubmatch(body, -1)
		clear := len(found) == len(triggerDelete.FindAllString(body, -1))
		for _, m := range found {
			// Only a match on the row itself says what goes with it.
			clear = clear && m[3] == "id" && slices.Contains(s.columns[m[1]], m[2])
		}
		if !clear {
			if slices.Contains(s.replaces, table) {
				return fmt.Errorf("cannot tell what goes with a row of %s. This version cannot restore into a workspace that exists; update Crewship and try again", table)
			}
			s.opaque[table] = true
			return nil
		}
		for _, m := range found {
			s.links[table] = append(s.links[table], rowLink{table: m[1], ref: table, from: []string{m[2]}, to: []string{m[3]}, action: "CASCADE"})
		}
		return nil
	})
}

// uniques lists what no two rows of table may share, without the primary key.
func (s *trashSchema) uniques(ctx context.Context, tx *sql.Tx, table string) ([]uniqueIndex, error) {
	if known, ok := s.indexes[table]; ok {
		return known, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT l.seq,COALESCE(x.name,''),x.coll,COALESCE((SELECT sql FROM sqlite_master WHERE type='index' AND name=l.name),''),l.partial
		FROM pragma_index_list(?) l JOIN pragma_index_xinfo(l.name) x WHERE l."unique"=1 AND l.origin<>'pk' AND x.key=1 ORDER BY l.seq,x.seqno`, table)
	if err != nil {
		return nil, fmt.Errorf("backup: read the indexes of %s: %w", table, err)
	}
	defer rows.Close()
	var out []uniqueIndex
	last := -1
	for rows.Next() {
		var seq, partial int
		var column, collation, body string
		if err := rows.Scan(&seq, &column, &collation, &body, &partial); err != nil {
			return nil, err
		}
		if seq != last {
			last = seq
			index := uniqueIndex{}
			if partial != 0 {
				m := indexWhere.FindStringSubmatch(body)
				if m == nil {
					return nil, fmt.Errorf("backup: cannot tell which rows of %s an index covers", table)
				}
				index.where = m[1]
			}
			out = append(out, index)
		}
		index := &out[len(out)-1]
		index.columns, index.collations = append(index.columns, column), append(index.collations, collation)
	}
	s.indexes[table] = out
	return out, rows.Err()
}

// plainValue makes a value of the database and the same one from a bundle's
// JSON equal.
func plainValue(v any) any {
	switch n := v.(type) {
	case []byte:
		return string(n)
	case bool:
		if n {
			return int64(1)
		}
		return int64(0)
	case int:
		return int64(n)
	case float64:
		if n == float64(int64(n)) {
			return int64(n)
		}
	}
	return v
}

// joined is the value of several columns, or "" when one of them is empty.
func joined(row map[string]any, columns []string) string {
	var b strings.Builder
	for _, column := range columns {
		v := plainValue(row[column])
		if v == nil {
			return ""
		}
		fmt.Fprintf(&b, "%v\x00", v)
	}
	return b.String()
}

const hangingRowsRead = 200

// hanging reads today's rows of link that point at parent, up to hangingRowsRead.
func (s *trashSchema) hanging(ctx context.Context, tx *sql.Tx, link rowLink, parent map[string]any, limit int) ([]map[string]any, error) {
	where, args := make([]string, len(link.from)), make([]any, len(link.from))
	for i, column := range link.from {
		if parent[link.to[i]] == nil {
			return nil, nil
		}
		where[i], args[i] = quoteIdent(column)+"=?", parent[link.to[i]]
	}
	return readRowsTx(ctx, tx, link.table, fmt.Sprintf("%s LIMIT %d", strings.Join(where, " AND "), limit), args...)
}

func (k *keptTrash) thing(table, id string) *trashed {
	if k == nil {
		return nil
	}
	return k.things[table][id]
}

// stays says that a row of the bundle is in the trash here and is not written.
func (k *keptTrash) stays(table string, row map[string]any) bool {
	t := k.thing(table, rowString(row, "id"))
	return t != nil && t.why != ""
}

// returning are the rows of a table without those that stay in the trash.
func (k *keptTrash) returning(table string, rows []map[string]any) []map[string]any {
	if k == nil || len(k.things[table]) == 0 {
		return rows
	}
	return slices.DeleteFunc(slices.Clone(rows), func(row map[string]any) bool { return k.stays(table, row) })
}

// notHere counts the rows of a table that are not added and are not here either.
// The result still says that these rows are short.
func (k *keptTrash) notHere(table string, rows []map[string]any) (n int) {
	for _, row := range rows {
		if t := k.thing(table, rowString(row, "id")); t != nil && t.absent {
			n++
		}
	}
	return n
}

// count is how many things would have returned if the trash did not keep them,
// or the parts that were left out when all of those were in the trash before.
func (k *keptTrash) count() (n int) {
	if k == nil {
		return 0
	}
	for _, t := range k.sorted() {
		if t.why != "" && !t.silent() {
			n++
		}
	}
	if n == 0 {
		for _, parts := range k.rows {
			n += parts
		}
	}
	return n
}

func (k *keptTrash) sorted() []*trashed {
	var out []*trashed
	for _, table := range slices.Sorted(maps.Keys(k.things)) {
		for _, id := range slices.Sorted(maps.Keys(k.things[table])) {
			out = append(out, k.things[table][id])
		}
	}
	return out
}

// listed are the changes for a restore of files only, which has no other list.
func (k *keptTrash) listed() []RestoreChange {
	if k == nil {
		return nil
	}
	return k.changes
}

func (k *keptTrash) leftOut() map[string]int {
	if k == nil {
		return nil
	}
	return k.rows
}

// keepTodaysTrash decides, before anything is written, what returns from the
// trash, and takes out of the payload what belongs to a thing that does not.
func keepTodaysTrash(ctx context.Context, db *sql.DB, payload *ExtractedPayload) (*keptTrash, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	dump := payload.DBDump
	k := &keptTrash{same: map[string]map[string]any{}, bundle: map[string][]map[string]any{}, rows: map[string]int{}}
	if k.schema, err = readTrashSchema(ctx, tx); err != nil {
		return nil, err
	}
	for _, table := range k.schema.replaces {
		for _, row := range dump.Tables[table] {
			k.bundle[table] = append(k.bundle[table], maps.Clone(row))
		}
	}
	for _, table := range []string{"agent_credentials", "credential_bindings"} {
		for _, row := range dump.Tables[table] {
			k.bundle[table] = append(k.bundle[table], maps.Clone(row))
		}
	}
	k.names = slices.Clone(dump.Tables[agentSlugReservations])
	if err := k.decide(ctx, tx, dump); err != nil {
		return nil, err
	}
	left, err := k.takeOut(ctx, tx, dump)
	if err != nil {
		return nil, err
	}
	k.rows = left
	for _, t := range k.sorted() {
		if t.why != "" && t.table == "crews" {
			delete(payload.EnvironmentBySlug, rowString(t.bundle, "slug"))
		}
	}
	if err := k.keepFiles(ctx, tx, dump); err != nil {
		return nil, err
	}
	k.report()
	return k, nil
}

// A renamed, moved or deleted agent keeps its old folders. Both restore
// modes must respect that reservation even when no active agent uses the slug.
const otherAgentReservation = `SELECT agent_id FROM agent_slug_reservations WHERE crew_id=?1 AND slug=?2 AND agent_id<>?3`

// filesOfTrashedAgents is for --files-only, which restores no rows: the files of
// an agent that is in the trash here are not added, and neither are those of an
// agent whose name another one has now.
func filesOfTrashedAgents(ctx context.Context, db *sql.DB, dump *DBDump) (*keptTrash, error) {
	k := &keptTrash{things: map[string]map[string]*trashed{"agents": {}}}
	if dump == nil {
		return nil, errors.New("backup: this backup does not say which agents its files belong to, so files alone cannot be restored from it. Nothing was restored. " + elsewhere)
	}
	k.bundle, k.names = map[string][]map[string]any{"agents": dump.Tables["agents"]}, dump.Tables[agentSlugReservations]
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, row := range dump.Tables["agents"] {
		t := &trashed{table: "agents", id: rowString(row, "id"), bundle: row}
		var there bool
		var other string
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE id=?3 AND COALESCE(deleted_at,'')<>''),
			COALESCE((SELECT id FROM agents WHERE id<>?3 AND crew_id=?1 AND slug=?2 AND COALESCE(deleted_at,'')=''),
				(`+otherAgentReservation+`),'')`, row["crew_id"], row["slug"], t.id).Scan(&there, &other); err != nil {
			return nil, fmt.Errorf("backup: look for an agent in the trash: %w", err)
		}
		switch {
		case there:
			t.why = "it is in the trash here"
		case other != "":
			t.why = "another one has its name now: " + other
		default:
			continue
		}
		k.things["agents"][t.id] = t
	}
	if err := k.keepFiles(ctx, tx, dump); err != nil {
		return nil, err
	}
	change := RestoreChange{What: "Agents whose files are not added", State: RestoredNot, Next: "Their files are still in the backup."}
	for _, t := range k.sorted() {
		if !t.silent() {
			change.Count++
			change.Names = append(change.Names, t.String()+": "+t.why)
		}
	}
	if change.Count > 0 {
		k.changes = append(k.changes, change)
	}
	return k, nil
}

type address struct{ crew, slug, agent string }

// addresses are the names agents have or had, in the backup and today.
func (k *keptTrash) addresses(ctx context.Context, tx *sql.Tx) ([]address, error) {
	todaysAgents, err := readRowsTx(ctx, tx, "agents", "1")
	if err != nil {
		return nil, err
	}
	todaysNames, err := readRowsTx(ctx, tx, agentSlugReservations, "1")
	if err != nil {
		return nil, err
	}
	var out []address
	for _, row := range slices.Concat(k.bundle["agents"], todaysAgents) {
		out = append(out, address{rowString(row, "crew_id"), rowString(row, "slug"), rowString(row, "id")})
	}
	for _, row := range slices.Concat(k.names, todaysNames) {
		out = append(out, address{rowString(row, "crew_id"), rowString(row, "slug"), rowString(row, "agent_id")})
	}
	return out, nil
}

// keepFiles finds the folders of the agents that do not return. An agent has one
// under every name it had in a crew: files stay behind when it is renamed.
func (k *keptTrash) keepFiles(ctx context.Context, tx *sql.Tx, dump *DBDump) error {
	crews := map[string]string{}
	for _, row := range slices.Concat(dump.Tables["crews"], k.bundle["crews"]) {
		crews[rowString(row, "id")] = rowString(row, "slug")
	}
	stay, known := map[string]map[string]bool{}, map[string]map[string]bool{}
	note := func(crew, slug, agent string) error {
		if crews[crew] == "" {
			return nil
		}
		if known[crew] == nil {
			known[crew] = map[string]bool{}
		}
		known[crew][slug] = true
		t := k.thing("agents", agent)
		if t == nil || t.why == "" {
			return nil
		}
		if _, err := safepath.ValidateComponent(slug); err != nil || slug == "" {
			return fmt.Errorf("backup: agent %s does not return, and its files in the backup cannot be told from others. Nothing was restored. %s", t, elsewhere)
		}
		if stay[crew] == nil {
			stay[crew] = map[string]bool{}
		}
		stay[crew][slug] = true
		return nil
	}
	names, err := k.addresses(ctx, tx)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := note(name.crew, name.slug, name.agent); err != nil {
			return err
		}
	}
	k.filesStay, k.filesKnown, k.filesUnclear = map[string]map[string]bool{}, map[string]map[string]bool{}, map[string]bool{}
	for crew, slugs := range stay {
		k.filesStay[crews[crew]], k.filesKnown[crews[crew]] = slugs, known[crew]
	}
	return nil
}

// skipsFile says that a file of a crew's section is in a folder that belongs to
// an agent that does not return. In such a crew a folder that no agent is known
// by could be that agent's as well, so it is left out and named.
func (k *keptTrash) skipsFile(crew, section, name string, dir bool) bool {
	if k == nil || k.filesStay[crew] == nil {
		return false
	}
	parts := strings.Split(path.Clean(name), "/")
	switch section {
	case "output":
		// A file next to the folders is nobody's, and the crew's own folder
		// holds the progress of its issues.
		if len(parts) == 1 && !dir || parts[0] == crew && !k.filesKnown[crew][crew] {
			return false
		}
		if !k.filesKnown[crew][parts[0]] {
			k.filesUnclear[crew+": output/"+parts[0]] = true
			return true
		}
		return k.filesStay[crew][parts[0]]
	case "crew-memory", "crew-agent-state":
		if len(parts) < 2 || parts[0] != "agents" && parts[0] != "runs" {
			return false
		}
		if !k.filesKnown[crew][parts[1]] {
			k.filesUnclear[crew+": "+parts[0]+"/"+parts[1]] = true
			return true
		}
		return k.filesStay[crew][parts[1]]
	}
	return false
}

// unclear names the folders skipsFile could not match, once the files were read.
func (k *keptTrash) unclear() []RestoreChange {
	if k == nil || len(k.filesUnclear) == 0 {
		return nil
	}
	return []RestoreChange{{What: "Folders of crews that no agent is known by", State: RestoredNot, Count: len(k.filesUnclear), Names: slices.Sorted(maps.Keys(k.filesUnclear)),
		Next: "They are not added, because they can belong to an agent that does not return. They are still in the backup."}}
}

// cannotStart: a crew that is not here now is not offered to be started when it
// stays in the trash, or when another crew has its name and would start instead.
func (k *keptTrash) cannotStart(ctx context.Context, db *sql.DB, id, slug, filesOnlyInto string) (no bool, err error) {
	if filesOnlyInto == "" {
		return k.stays("crews", map[string]any{"id": id}), nil
	}
	err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM crews WHERE id=?) OR EXISTS(SELECT 1 FROM crews WHERE workspace_id=? AND slug=? AND id<>? AND deleted_at IS NULL)`, id, filesOnlyInto, slug, id).Scan(&no)
	return no, err
}

// decide finds what of the bundle is in the trash here and repeats until
// nothing changes: an agent that stays keeps its crew in the trash as well.
func (k *keptTrash) decide(ctx context.Context, tx *sql.Tx, dump *DBDump) error {
	k.things, k.again = map[string]map[string]*trashed{}, nil
	otherAccess, err := agentsWithOtherAccess(ctx, tx, k.bundle)
	if err != nil {
		return err
	}
	var absent []*trashed
	for _, table := range k.schema.replaces {
		if len(k.bundle[table]) == 0 {
			continue
		}
		rows, err := readRowsTx(ctx, tx, table, `COALESCE(deleted_at,'')<>''`)
		if err != nil {
			return err
		}
		today := map[string]map[string]any{}
		for _, row := range rows {
			today[rowString(row, "id")] = row
		}
		k.things[table] = map[string]*trashed{}
		live := map[string]bool{}
		if slices.Contains(namedPlaces, table) {
			ids, err := readRowsTx(ctx, tx, table, `COALESCE(deleted_at,'')=''`)
			if err != nil {
				return err
			}
			for _, row := range ids {
				live[rowString(row, "id")] = true
			}
		}
		for _, row := range k.bundle[table] {
			id := rowString(row, "id")
			if today[id] != nil {
				t := &trashed{table: table, id: id, today: today[id], bundle: row}
				if t.silent() {
					t.why = "it was in the trash when the backup was made"
				} else if table == "agents" && otherAccess[id] {
					t.why = "its access to a credential is different today"
				}
				k.things[table][id] = t
			} else if slices.Contains(namedPlaces, table) && !live[id] {
				absent = append(absent, &trashed{table: table, id: id, today: row, bundle: row, absent: true})
			}
		}
	}
	for changed := true; changed; {
		changed = false
		k.again = nil
		for _, t := range k.sorted() {
			if t.why != "" {
				continue
			}
			why, err := k.obstacle(ctx, tx, dump, t)
			if err != nil {
				return err
			}
			if why != "" {
				t.why, changed = why, true
			}
		}
		for _, t := range absent {
			if t.why != "" {
				continue
			}
			why, err := k.placeTaken(ctx, tx, t)
			if err != nil {
				return err
			}
			if why != "" {
				t.why, changed = why, true
				k.things[t.table][t.id] = t
			}
		}
	}
	return nil
}

// namedPlaces are the tables where a row of the bundle that is not here at all
// can find its name or place taken. The rest of the restore would then miss it.
var namedPlaces = []string{"agents", "crews", "pipelines"}

func (k *keptTrash) obstacle(ctx context.Context, tx *sql.Tx, dump *DBDump, t *trashed) (string, error) {
	for _, ref := range k.schema.replaces {
		for _, link := range k.schema.links[ref] {
			if link.table != t.table || !belongs(link) {
				continue
			}
			for _, parent := range k.things[ref] {
				if parent != t && parent.why != "" && joined(t.bundle, link.from) != "" && joined(t.bundle, link.from) == joined(parent.today, link.to) {
					return called(ref, false) + " " + parent.String() + " stays in the trash", nil
				}
			}
		}
	}
	for _, link := range k.schema.links[t.table] {
		rows, err := k.schema.hanging(ctx, tx, link, t.today, hangingRowsRead)
		if err != nil {
			return "", err
		}
		for _, row := range rows {
			ok, err := k.survives(ctx, tx, dump, t, link, row)
			if err != nil {
				return "", err
			}
			if !ok {
				return "used here today by " + called(link.table, true), nil
			}
		}
		if len(rows) == hangingRowsRead {
			return "used here today by " + called(link.table, true), nil
		}
	}
	return k.placeTaken(ctx, tx, t)
}

// takesAddress: an agent that returns lives at the address row reserves for it.
func (k *keptTrash) takesAddress(row map[string]any) bool {
	agent := k.thing("agents", rowString(row, "agent_id"))
	return agent != nil && agent.why == "" && !agent.silent() &&
		rowString(row, "crew_id") == rowString(agent.bundle, "crew_id") && rowString(row, "slug") == rowString(agent.bundle, "slug")
}

// belongs: a row that points at a thing this way is part of it. Work may still
// name an agent that is in the trash, as history.
func belongs(link rowLink) bool {
	return link.action == "CASCADE" || link.action != "SET NULL" && link.ref != "agents"
}

// survives says that today's row, which hangs on t, is here in the same form
// after t was written anew.
func (k *keptTrash) survives(ctx context.Context, tx *sql.Tx, dump *DBDump, t *trashed, link rowLink, row map[string]any) (bool, error) {
	if other := k.thing(link.table, rowString(row, "id")); other != nil {
		return other == t || other.why == "" && k.schema.order[link.table] >= k.schema.order[t.table], nil
	}
	switch link.table {
	case agentSlugReservations:
		// The agent has this very address itself again. Its files can be under
		// any other one it had, so that one must stay reserved.
		return k.takesAddress(row), nil
	case approvalOwners:
		// Who answers for an agent today is not written anew.
		return false, nil
	}
	_, starts := selfStarting[link.table]
	_, opens := openings[link.table]
	_, place := audiences[link.table]
	order, saved := k.schema.order[link.table]
	if starts || opens || place || k.schema.opaque[link.table] || !saved || order <= k.schema.order[t.table] || link.action != "CASCADE" || !k.sameInBundle(dump, link.table, row) {
		return false, nil
	}
	for _, below := range k.schema.links[link.table] {
		if rows, err := k.schema.hanging(ctx, tx, below, row, 1); err != nil || len(rows) > 0 {
			return false, err
		}
	}
	k.again = append(k.again, rowHere{link.table, row})
	return true, nil
}

func (k *keptTrash) sameInBundle(dump *DBDump, table string, row map[string]any) bool {
	id := joined(row, k.schema.keys[table])
	if id == "" {
		return false
	}
	bundled, seen := k.same[table+"\x00"+id]
	if !seen {
		for _, candidate := range dump.Tables[table] {
			if joined(candidate, k.schema.keys[table]) == id {
				bundled = maps.Clone(candidate)
				break
			}
		}
		k.same[table+"\x00"+id] = bundled
	}
	if bundled == nil {
		return false
	}
	for column, value := range row {
		if !reflect.DeepEqual(plainValue(value), plainValue(bundled[column])) {
			return false
		}
	}
	return true
}

func (k *keptTrash) placeTaken(ctx context.Context, tx *sql.Tx, t *trashed) (string, error) {
	indexes, err := k.schema.uniques(ctx, tx, t.table)
	if err != nil {
		return "", err
	}
	for _, index := range indexes {
		var where []string
		var args []any
		for i, column := range index.columns {
			if column == "" {
				return "cannot tell whether another one has its place now", nil
			}
			if t.bundle[column] == nil {
				break
			}
			where, args = append(where, quoteIdent(column)+"=? COLLATE "+index.collations[i]), append(args, plainValue(t.bundle[column]))
		}
		if len(where) < len(index.columns) {
			continue
		}
		if index.where != "" {
			// Does the index cover the bundle's row?
			var values []string
			var row []any
			for _, column := range k.schema.columns[t.table] {
				values, row = append(values, "? AS "+quoteIdent(column)), append(row, plainValue(t.bundle[column]))
			}
			var covered bool
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE((`+index.where+`),0)<>0 FROM (SELECT `+strings.Join(values, ",")+`)`, row...).Scan(&covered); err != nil {
				return "", fmt.Errorf("backup: check an index of %s: %w", t.table, err)
			}
			if !covered {
				continue
			}
			where = append(where, "("+index.where+")")
		}
		rows, err := readRowsTx(ctx, tx, t.table, strings.Join(where, " AND "), args...)
		if err != nil {
			return "", err
		}
		for _, row := range rows {
			if other := k.thing(t.table, rowString(row, "id")); other == t || other != nil && other.why == "" {
				continue
			}
			switch {
			case slices.Contains(index.columns, "slug"), slices.Contains(index.columns, "name"):
				return "another one has its name now: " + rowString(row, "id"), nil
			case strings.Contains(index.where, "LEAD"):
				return "its crew has another lead now: " + rowString(row, "id"), nil
			}
			return "another one has its place now: " + rowString(row, "id"), nil
		}
	}
	if t.table != "agents" || rowString(t.bundle, "crew_id") == "" {
		return "", nil
	}
	var other string
	err = tx.QueryRowContext(ctx, otherAgentReservation, t.bundle["crew_id"], t.bundle["slug"], t.id).Scan(&other)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return "its name belongs to another agent in the crew: " + other, nil
}

type bundleRow struct {
	table string
	i     int
}

func (k *keptTrash) todaysRow(ctx context.Context, tx *sql.Tx, table string, row map[string]any) (map[string]any, error) {
	keys := k.schema.keys[table]
	if len(keys) == 0 {
		return nil, nil
	}
	where, args := make([]string, len(keys)), make([]any, len(keys))
	for i, column := range keys {
		where[i], args[i] = quoteIdent(column)+"=?", plainValue(row[column])
	}
	rows, err := readRowsTx(ctx, tx, table, strings.Join(where, " AND "), args...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// takeOut removes the bundle's rows that are part of a thing that stays in the
// trash and are not here. What cannot be taken apart stops the restore. Rows that
// name a chat without a key (execution_origins, page_question_holds)
// come back: deleting a chat leaves them here as well, as history.
func (k *keptTrash) takeOut(ctx context.Context, tx *sql.Tx, dump *DBDump) (map[string]int, error) {
	const kept, here, out = 1, 2, 3
	type step struct {
		table string
		row   map[string]any
		state int
	}
	var (
		queue   []step
		state   = map[bundleRow]int{}
		index   = map[string]map[string][]int{}
		keys    = primaryKeys{}
		loosen  []func()
		refused []func() error
	)
	drop := func(at bundleRow) {
		state[at] = out
		queue = append(queue, step{at.table, dump.Tables[at.table][at.i], out})
	}
	memory := map[string]bool{}
	for _, t := range k.sorted() {
		if t.why == "" {
			continue
		}
		if t.absent {
			queue = append(queue, step{t.table, t.bundle, out})
		} else {
			queue = append(queue, step{t.table, t.today, kept})
		}
		if t.table == "crews" {
			memory["crew:"+t.id] = true
		}
	}
	if len(queue) == 0 {
		return nil, nil
	}
	// A version names its agent only by the name it had, without the crew. When
	// another agent has or had that name too, it is unclear whose it is, so it is
	// left out and counted.
	names, err := k.addresses(ctx, tx)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if t := k.thing("agents", name.agent); t != nil && t.why != "" {
			memory["agent:"+name.slug] = true
		}
	}
	for i, row := range dump.Tables["memory_versions"] {
		if owner, _, _ := strings.Cut(rowString(row, "path"), "/"); memory[owner] {
			if found, err := keys.here(ctx, tx, "memory_versions", row); err != nil {
				return nil, err
			} else if !found {
				drop(bundleRow{"memory_versions", i})
			}
		}
	}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for n, link := range k.schema.links[parent.table] {
			at := fmt.Sprint(parent.table, " ", n)
			if index[at] == nil {
				index[at] = map[string][]int{}
				for i, row := range dump.Tables[link.table] {
					if value := joined(row, link.from); value != "" {
						index[at][value] = append(index[at][value], i)
					}
				}
			}
			value := joined(parent.row, link.to)
			if value == "" {
				continue
			}
			for _, i := range index[at][value] {
				child := bundleRow{link.table, i}
				if state[child] != 0 {
					continue
				}
				row := dump.Tables[link.table][i]
				found, err := keys.here(ctx, tx, link.table, row)
				if err != nil {
					return nil, err
				}
				switch {
				case found && link.action == "CASCADE":
					// What is here belongs to what it hangs on today, not to
					// what it hung on when the backup was made.
					today, err := k.todaysRow(ctx, tx, link.table, row)
					if err != nil {
						return nil, err
					}
					if joined(today, link.from) == value {
						state[child] = here
						queue = append(queue, step{link.table, today, here})
					}
				case found || parent.state == here && link.action != "CASCADE":
				case link.action == "CASCADE":
					drop(child)
				case parent.state == kept && (link.action == "RESTRICT" || !belongs(link)):
					if link.action == "RESTRICT" {
						refused = append(refused, k.refuse(state, child, row, parent.table, parent.row))
					}
				case parent.state == kept || !link.nullable:
					drop(child)
				case link.action == "SET NULL":
					loosen = append(loosen, func() {
						if state[child] != out {
							for _, column := range link.from {
								row[column] = nil
							}
						}
					})
				default:
					refused = append(refused, k.refuse(state, child, row, parent.table, parent.row))
				}
			}
		}
	}
	for _, check := range refused {
		if err := check(); err != nil {
			return nil, err
		}
	}
	for _, change := range loosen {
		change()
	}
	left := map[string]int{}
	tables := map[string]bool{}
	for at, what := range state {
		if what == out {
			left[at.table]++
			tables[at.table] = true
			if at.table == "chats" {
				dump.leaveTranscript(rowString(dump.Tables["chats"][at.i], "id"))
			}
		}
	}
	for table := range tables {
		stay := make([]map[string]any, 0, len(dump.Tables[table]))
		for i, row := range dump.Tables[table] {
			if state[bundleRow{table, i}] != out {
				stay = append(stay, row)
			}
		}
		dump.Tables[table] = stay
	}
	return left, nil
}

func (k *keptTrash) refuse(state map[bundleRow]int, at bundleRow, row map[string]any, table string, needs map[string]any) func() error {
	return func() error {
		if state[at] == 3 {
			return nil
		}
		child := &trashed{table: at.table, id: rowString(row, "id"), bundle: row}
		parent := &trashed{table: table, id: rowString(needs, "id"), bundle: needs}
		if t := k.thing(table, parent.id); t != nil && t.absent {
			return fmt.Errorf("backup: %s %s needs %s %s, which cannot return here (%s). Nothing was restored. %s", called(at.table, false), child, called(table, false), t, t.why, elsewhere)
		} else if t != nil {
			return fmt.Errorf("backup: %s %s needs %s %s, which stays in the trash here (%s). Nothing was restored. %s", called(at.table, false), child, called(table, false), t, t.why, elsewhere)
		}
		return fmt.Errorf("backup: %s %s needs %s %s, which belongs to something that stays in the trash here. Nothing was restored. %s", called(at.table, false), child, called(table, false), parent, elsewhere)
	}
}

// leaveTranscript takes the messages of a chat out. The section of the bundle
// still has them, so it has to know that they are left out on purpose.
func (d *DBDump) leaveTranscript(chat string) {
	for source, target := range d.AgentChatTranscripts {
		if target == chat {
			if d.transcriptsLeftOut == nil {
				d.transcriptsLeftOut = map[string]bool{}
			}
			d.transcriptsLeftOut[source] = true
			delete(d.AgentChatTranscripts, source)
		}
	}
}

// thingNames are the words for one and for several.
var thingNames = map[string][2]string{
	"agents": {"agent", "agents"}, "crews": {"crew", "crews"}, "pipelines": {"routine", "routines"}, "chats": {"chat", "chats"},
	"pages": {"artifact", "artifacts"}, "page_panels": {"artifact panel", "artifact panels"}, "page_folders": {"folder", "folders"},
	"missions": {"issue", "issues"}, "mission_tasks": {"task", "tasks"}, "pipeline_runs": {"routine run", "routine runs"},
	"pipeline_schedules": {"schedule", "schedules"}, "automations": {"automation", "automations"},
	"workspace_conversations": {"conversation", "conversations"}, "workspace_conversation_messages": {"message", "messages"},
	"workspace_mcp_servers": {"tool server", "tool servers"}, "crew_mcp_servers": {"tool server of a crew", "tool servers of a crew"},
	"provider_login_pools": {"shared provider sign-in", "shared provider sign-ins"}, "crew_file_trash": {"deleted file", "deleted files"},
	"agent_skills": {"assigned skill", "assigned skills"}, "memory_versions": {"memory version", "memory versions"},
	agentSlugReservations: {"reserved name", "reserved names"},
}

func called(table string, several bool) string {
	names, known := thingNames[table]
	switch {
	case !known:
		return strings.ReplaceAll(table, "_", " ")
	case several:
		return names[1]
	}
	return names[0]
}

func (k *keptTrash) report() {
	for _, table := range k.schema.replaces {
		names := called(table, true)
		names = strings.ToUpper(names[:1]) + names[1:]
		change := RestoreChange{What: names + " that stay in the trash", State: RestoredNot,
			Next: "Each stays as it is today, with everything that uses it. Create a new one if you need it."}
		taken := RestoreChange{What: names + " whose name or place is taken", State: RestoredNot, Next: "They are not added. They are still in the backup."}
		for _, id := range slices.Sorted(maps.Keys(k.things[table])) {
			t := k.things[table][id]
			if t.why == "" || t.silent() {
				continue
			}
			list := &change
			if t.absent {
				list = &taken
			}
			list.Count++
			list.Names = append(list.Names, t.String()+": "+t.why)
		}
		for _, list := range []RestoreChange{change, taken} {
			if list.Count > 0 {
				k.changes = append(k.changes, list)
			}
		}
	}
	if len(k.rows) == 0 {
		return
	}
	change := RestoreChange{What: "Parts of what does not return", State: RestoredNot, Next: "They are not added. They are still in the backup."}
	for _, table := range slices.Sorted(maps.Keys(k.rows)) {
		n := k.rows[table]
		change.Count += n
		change.Names = append(change.Names, fmt.Sprintf("%s: %d", called(table, true), n))
	}
	k.changes = append(k.changes, change)
}

// stillSo decides again in the transaction that writes, before anything is
// written, and remembers what must be here afterwards.
func (k *keptTrash) stillSo(ctx context.Context, tx *sql.Tx, dump *DBDump) error {
	if k == nil {
		return nil
	}
	before := k.things
	if err := k.decide(ctx, tx, dump); err != nil {
		return err
	}
	for _, table := range k.schema.replaces {
		same := len(before[table]) == len(k.things[table])
		for id, t := range before[table] {
			now := k.things[table][id]
			same = same && now != nil && (now.why == "") == (t.why == "")
		}
		if !same {
			return ErrTrashChanged
		}
	}
	if left, err := k.takeOut(ctx, tx, dump); err != nil {
		return err
	} else if len(left) > 0 {
		return ErrTrashChanged
	}
	return k.guard(ctx, tx)
}

// guard copies today's keys, and the links to what returns, of every table
// that could lose a row or a link. Only when something returns.
func (k *keptTrash) guard(ctx context.Context, tx *sql.Tx) error {
	links := map[string][]string{} // table → its columns that point at a table with something that returns
	var follow func(table string, direct bool)
	follow = func(table string, direct bool) {
		for _, link := range k.schema.links[table] {
			_, seen := links[link.table]
			if direct {
				links[link.table] = append(links[link.table], link.from...)
			} else if !seen {
				links[link.table] = nil
			}
			if !seen && link.action == "CASCADE" {
				follow(link.table, false)
			}
		}
	}
	for _, t := range k.sorted() {
		if t.why == "" {
			links[t.table] = append(links[t.table], "id")
		}
	}
	for _, table := range slices.Sorted(maps.Keys(links)) {
		follow(table, true)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE `+guardAddresses+`(agent_id TEXT,crew_id TEXT,slug TEXT)`); err != nil {
		return fmt.Errorf("backup: remember what is here: %w", err)
	}
	k.guardedAddresses = true
	for _, t := range k.things["agents"] {
		if t.why == "" && !t.silent() {
			if _, err := tx.ExecContext(ctx, `INSERT INTO temp.`+guardAddresses+` VALUES(?,?,?)`, t.id, rowString(t.bundle, "crew_id"), rowString(t.bundle, "slug")); err != nil {
				return fmt.Errorf("backup: remember what is here: %w", err)
			}
		}
	}
	for _, table := range slices.Sorted(maps.Keys(links)) {
		if len(k.schema.columns[table]) == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE `+guardTable(table)+` AS `+k.guardQuery(table, links[table])); err != nil {
			return fmt.Errorf("backup: remember what is here: %w", err)
		}
		k.guarded = append(k.guarded, table)
	}
	return nil
}

// guardAddresses holds the addresses that agents which return take back.
const guardAddresses = "restore_guard_addresses"

func guardTable(table string) string { return quoteIdent("restore_guard_" + table) }

func (k *keptTrash) guardQuery(table string, links []string) string {
	columns := slices.Concat(k.schema.keys[table], links)
	if len(k.schema.keys[table]) == 0 {
		columns = append(columns, "rowid")
	}
	slices.Sort(columns)
	columns = slices.Compact(columns)
	for i, column := range columns {
		columns[i] = quoteIdent(column) + " AS " + quoteIdent(fmt.Sprintf("%02d %s", i, column))
	}
	query := `SELECT ` + strings.Join(columns, ",") + ` FROM main.` + quoteIdent(table)
	// What returns is the bundle's row now, and an agent that returns has its
	// address itself again: unharmed looks for it there.
	if table == agentSlugReservations {
		return query + ` r WHERE NOT EXISTS(SELECT 1 FROM temp.` + guardAddresses + ` a WHERE a.agent_id=r.agent_id AND a.crew_id=r.crew_id AND a.slug=r.slug)`
	}
	var ids []string
	for id, t := range k.things[table] {
		if t.why == "" {
			ids = append(ids, "'"+strings.ReplaceAll(id, "'", "''")+"'")
		}
	}
	if len(ids) > 0 {
		slices.Sort(ids)
		query += ` WHERE id NOT IN (` + strings.Join(ids, ",") + `)`
	}
	return query
}

// unharmed runs after the last change to the database and before any file or
// service is touched: what was here is here, with the same links.
func (k *keptTrash) unharmed(ctx context.Context, tx *sql.Tx) error {
	if k == nil {
		return nil
	}
	for _, table := range k.guarded {
		rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, "restore_guard_"+table)
		if err != nil {
			return err
		}
		var columns []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				_ = rows.Close()
				return err
			}
			columns = append(columns, name[3:])
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for i, column := range columns {
			columns[i] = quoteIdent(column)
		}
		var lost int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT * FROM temp.`+guardTable(table)+` EXCEPT SELECT `+strings.Join(columns, ",")+` FROM main.`+quoteIdent(table)+`)`).Scan(&lost); err != nil {
			return fmt.Errorf("backup: check what is here: %w", err)
		}
		if lost > 0 {
			return fmt.Errorf("%w: %s: %d", errTrashLoss, called(table, true), lost)
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE temp.`+guardTable(table)); err != nil {
			return fmt.Errorf("backup: check what is here: %w", err)
		}
	}
	if k.guardedAddresses {
		var elsewhere int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM temp.`+guardAddresses+` a WHERE NOT EXISTS(SELECT 1 FROM agents g WHERE g.id=a.agent_id AND COALESCE(g.crew_id,'')=a.crew_id AND g.slug=a.slug AND COALESCE(g.deleted_at,'')='')`).Scan(&elsewhere); err != nil {
			return fmt.Errorf("backup: check what is here: %w", err)
		}
		if elsewhere > 0 {
			return fmt.Errorf("%w: %s: %d", errTrashLoss, called(agentSlugReservations, true), elsewhere)
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE temp.`+guardAddresses); err != nil {
			return fmt.Errorf("backup: check what is here: %w", err)
		}
	}
	keys := k.schema.keys
	for _, was := range k.again {
		where, args := make([]string, len(keys[was.table])), make([]any, len(keys[was.table]))
		for i, column := range keys[was.table] {
			where[i], args[i] = quoteIdent(column)+"=?", was.row[column]
		}
		now, err := readRowsTx(ctx, tx, was.table, strings.Join(where, " AND "), args...)
		if err != nil {
			return err
		}
		if len(now) != 1 || !reflect.DeepEqual(now[0], was.row) {
			return fmt.Errorf("%w: %s", errTrashLoss, called(was.table, false))
		}
	}
	return nil
}
