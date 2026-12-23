package backup_test

// The broader question behind #2260: are OTHER tables in BackupTables silently
// in the same position as missions, and simply have not been hit yet because
// nobody's bundle happened to carry a row for them?
//
// The other fork tests each seed the handful of tables they care about, so
// "forked restore works" has only ever been asserted over the tables somebody
// wrote a fixture for. This one synthesises a row into EVERY BackupTables entry
// it can, forks the bundle back into the same instance, and then asserts two
// things about the result:
//
//	1. PRAGMA foreign_key_check is empty — no orphan survived the fork.
//	2. Every remappable table gained exactly as many rows as the bundle carried
//	   for it — i.e. no row was swallowed by RestoreDump's INSERT OR IGNORE.
//
// (2) is the assertion that would have caught #2260 directly: the missions row
// collided on UNIQUE(trace_id), OR IGNORE dropped it without a word, and only
// its orphaned mission_activity child made any noise.
//
// Tables the generator cannot synthesise a row for (exclusive-arc CHECKs,
// constraints it cannot infer) are reported by name rather than passed over in
// silence, so a shrinking coverage set is visible in the test output.

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/slides"
)

// forkExtraRows returns the rows a forked restore writes ON TOP of the ones the
// bundle carries, per table. Anything not returned here must match the bundle
// exactly.
//
// Computed from the bundle rather than hard-coded, because the one entry is
// conditional: ensureRestoringUserMembership (#1215) grants the admin who ran
// the restore membership on the brand-new workspace — without it the fork is
// unreachable to the person who just made it — but it no-ops when the bundle
// already carries that membership. Which of those two the row-per-table fixture
// produces depends on which user its generated workspace_members row happens to
// point at, so the expectation mirrors the production rule instead of guessing.
//
// journal_entries is deliberately NOT here. rechainForkedJournal (#2226)
// appends a chain re-sign notice, but only for a workspace whose chain it
// actually rewrote, and this fixture's entries are unchained (seq 0) so nothing
// is re-signed and no notice is written. TestJournalChain_SurvivesForkedRestore
// pins the notice against a real chain; if chained entries are ever added to
// this fixture, this is the comment that explains the off-by-one.
func forkExtraRows(dump *backup.DBDump, actorUserID string) map[string]int {
	out := map[string]int{}
	for _, r := range dump.Tables["workspace_members"] {
		if r["user_id"] == actorUserID {
			return out // already a member; the restore adds nothing
		}
	}
	out["workspace_members"] = 1
	return out
}

// forkDetachedSkillAssignments counts the bundle's agent_skills rows that
// a same-instance fork detaches on purpose: skill names are instance-wide,
// so a skill the source workspace owns stays the source's and the forked
// agents lose that assignment (reported by the restore, not swallowed).
func forkDetachedSkillAssignments(dump *backup.DBDump) int {
	owned := map[string]bool{}
	for _, r := range dump.Tables["skills"] {
		if r["workspace_id"] == nil || fmt.Sprint(r["workspace_id"]) == "" ||
			fmt.Sprint(r["source"]) == "BUNDLED" {
			continue
		}
		owned[fmt.Sprint(r["id"])] = true
	}
	n := 0
	for _, r := range dump.Tables["agent_skills"] {
		if owned[fmt.Sprint(r["skill_id"])] {
			n++
		}
	}
	return n
}

// knownForkDrops names tables whose rows a forked restore still SILENTLY
// LOSES, with the constraint that eats them. Every one is the #2260
// shape — a unique key the fork does not renegotiate, and INSERT OR
// IGNORE dropping the row rather than failing.
//
// The map is EMPTY as of #2274's fix and stays in place on purpose: it
// is the tripwire that makes the parity loop below fail the moment a
// future schema change reintroduces the shape. The two fix families it
// retired, and the regression tests that now pin them:
//
//   - capability tokens (workspace_invitations, port_exposures,
//     pipeline_webhooks, page_public_tokens, page_webhooks) are re-minted
//     together with their digest on every fork — a fork does not inherit
//     live capabilities — and reported through
//     RestoreResult.CapabilityTokensReminted. Pinned by
//     TestForkedRestore_CapabilityTokens.
//   - inbox_items UNIQUE(kind, source_id) and message_feedback
//     UNIQUE(message_id, user_id, signal) were re-scoped per workspace by
//     migration (the fork lands in a namespace of its own; the upserts'
//     ON CONFLICT targets moved with them). Pinned by
//     TestForkedRestore_InboxAndFeedback.
//
// When a new entry is needed, pin it here with the constraint that eats
// the rows and a comment naming the issue — and delete it the day the
// gap is fixed, exactly as the eight #2274 entries were.
var knownForkDrops = map[string]string{}

// checkInListRe pulls the first allowed literal out of a column-level
// `CHECK(col IN ('a','b'))`, which is how this schema spells its enums. Good
// enough to satisfy the constraint; not a SQL parser, and not trying to be.
var checkInListRe = regexp.MustCompile(`(?is)check\s*\(\s*"?([a-z_][a-z0-9_]*)"?\s+in\s*\(([^)]*)\)`)

type genColumn struct {
	name     string
	declType string
	notNull  bool
	hasDflt  bool
	pk       bool
}

// tableCreateSQL returns the CREATE TABLE text SQLite stored for table, or ""
// when the table does not exist.
func tableCreateSQL(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	var sqlText sql.NullString
	err := db.QueryRowContext(context.Background(),
		`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&sqlText)
	if err == sql.ErrNoRows {
		return ""
	}
	if err != nil {
		t.Fatalf("read schema of %s: %v", table, err)
	}
	return sqlText.String
}

func tableGenColumns(t *testing.T, db *sql.DB, table string) []genColumn {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `PRAGMA table_info(`+table+`)`)
	if err != nil {
		t.Fatalf("table_info(%s): %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	var out []genColumn
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info(%s): %v", table, err)
		}
		out = append(out, genColumn{
			name: name, declType: ctype,
			notNull: notnull == 1, hasDflt: dflt.Valid, pk: pk > 0,
		})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info(%s): %v", table, err)
	}
	return out
}

type genFK struct{ from, refTable, refColumn string }

func tableGenFKs(t *testing.T, db *sql.DB, table string) map[string]genFK {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `PRAGMA foreign_key_list(`+table+`)`)
	if err != nil {
		t.Fatalf("foreign_key_list(%s): %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]genFK{}
	for rows.Next() {
		var id, seq int
		var refTable, from, to, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &seq, &refTable, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			t.Fatalf("scan foreign_key_list(%s): %v", table, err)
		}
		if to == "" {
			to = "id"
		}
		out[from] = genFK{from: from, refTable: refTable, refColumn: to}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate foreign_key_list(%s): %v", table, err)
	}
	return out
}

// checkAllowedValues maps column → first literal permitted by a column-level
// CHECK(... IN (...)) in the table's DDL.
func checkAllowedValues(createSQL string) map[string]string {
	out := map[string]string{}
	for _, m := range checkInListRe.FindAllStringSubmatch(createSQL, -1) {
		col := strings.ToLower(m[1])
		first := strings.TrimSpace(strings.Split(m[2], ",")[0])
		first = strings.Trim(first, `'"`)
		if first != "" {
			if _, seen := out[col]; !seen {
				out[col] = first
			}
		}
	}
	return out
}

// resolveFKValue finds a value in the parent table that this workspace's bundle
// will also carry, so the synthesised child row is not an orphan the DUMP drops
// (which would make the row-count assertion below vacuous rather than wrong).
func resolveFKValue(t *testing.T, db *sql.DB, fk genFK, workspaceID string) (any, bool) {
	t.Helper()
	ctx := context.Background()
	queries := []struct {
		q    string
		args []any
	}{
		{fmt.Sprintf(`SELECT %s FROM %s WHERE workspace_id = ? LIMIT 1`, fk.refColumn, fk.refTable), []any{workspaceID}},
		{fmt.Sprintf(`SELECT %s FROM %s LIMIT 1`, fk.refColumn, fk.refTable), nil},
	}
	// Docs and Slides content types are exclusive. Legacy fixtures must not
	// attach panels/artifacts to either dedicated Page merely because
	// its ID happens to sort first in a parent lookup.
	if fk.refTable == "pages" {
		queries = append([]struct {
			q    string
			args []any
		}{
			{fmt.Sprintf(`SELECT %s FROM pages WHERE workspace_id=? AND NOT EXISTS(SELECT 1 FROM documents d WHERE d.page_id=pages.id) AND NOT EXISTS(SELECT 1 FROM slides_heads s WHERE s.page_id=pages.id) LIMIT 1`, fk.refColumn), []any{workspaceID}},
		}, queries...)
	}
	for _, cand := range queries {
		var v any
		if err := db.QueryRowContext(ctx, cand.q, cand.args...).Scan(&v); err == nil && v != nil {
			return v, true
		}
	}
	return nil, false
}

// synthValue invents a value for a NOT NULL column with no default and no
// foreign key. The shapes are deliberately boring — the point is a row that
// satisfies the constraints, not a realistic one.
func synthValue(table string, c genColumn, allowed map[string]string, createSQL string) any {
	if v, ok := allowed[strings.ToLower(c.name)]; ok {
		return v
	}
	dt := strings.ToUpper(c.declType)
	switch {
	case strings.Contains(dt, "INT"):
		return int64(1)
	case strings.Contains(dt, "REAL"), strings.Contains(dt, "FLOA"), strings.Contains(dt, "DOUB"), strings.Contains(dt, "NUM"):
		return 1.0
	case strings.Contains(dt, "BLOB"):
		return []byte("x")
	}
	lower := strings.ToLower(c.name)
	// json_valid() guards are common on the payload-ish columns; an empty
	// object satisfies every one of them.
	if strings.Contains(strings.ToLower(createSQL), "json_valid("+lower+")") ||
		strings.Contains(strings.ToLower(createSQL), `json_valid("`+lower+`")`) {
		return "{}"
	}
	switch {
	case strings.HasSuffix(lower, "_at"), lower == "ts":
		return time.Now().UTC().Format(time.RFC3339)
	case strings.Contains(lower, "json"), strings.Contains(lower, "payload"),
		strings.Contains(lower, "config"), strings.Contains(lower, "refs"),
		strings.Contains(lower, "details"), strings.Contains(lower, "metadata"):
		return "{}"
	}
	return "gen-" + table + "-" + lower
}

// genColumnOverrides pins `table.column` values the generator cannot infer from
// the schema alone. Two kinds live here, and nothing else belongs:
//
//   - a nil value means "leave this column out of the INSERT". Needed for the
//     exclusive-arc CHECKs, where the schema permits exactly one of a group of
//     nullable FKs to be set and the generator would happily set them all.
//   - a non-nil value pins content whose SHAPE is not expressible as a
//     constraint — `{}` satisfies json_valid() but not the Go type a reader
//     unmarshals the column into.
//
// Each entry is a place the generator gave up, so keep the list readable: a
// growing one is a signal, not an inconvenience.
var genColumnOverrides = map[string]any{
	"pipeline_waitpoints.token": "wp_fixture_gate", // The waitpoint primary key is named token, rather than id.
	// Resource grants have exactly one typed resource FK, so forks can remap it.
	"access_grants.resource_kind": "agent",
	"access_grants.project_id":    nil,
	"access_grants.operation":     "chat",
	// removed_json is unmarshalled into []journal.RemovedEntry, so the
	// generic json_valid-satisfying "{}" makes rechainForkedJournal fail.
	"journal_chain_checkpoints.removed_json": "[]",
	// pages: CHECK((owner_user_id IS NOT NULL) <> (owner_crew_id IS NOT NULL)).
	"pages.owner_crew_id": nil,
	// page_rule_authors: a rule has a person or an agent as its author, never both.
	"page_rule_authors.set_by_agent_id": nil,
	// attachments: exactly one of mission_id / comment_id / chat_id, and
	// CHECK(length(sha256) = 64).
	"attachments.comment_id": nil,
	"attachments.chat_id":    nil,
	"attachments.sha256":     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	// credential_bindings: scope decides which of crew_id / agent_id may be set.
	"credential_bindings.scope":    "WORKSPACE",
	"credential_bindings.crew_id":  nil,
	"credential_bindings.agent_id": nil,
	// credential_fields: is_secret picks which of value / encrypted_value is set.
	"credential_fields.is_secret":       int64(0),
	"credential_fields.value":           "gen-plaintext",
	"credential_fields.encrypted_value": nil,
	// onboarding_proposals: PENDING requires every applied_* column to be NULL.
	"onboarding_proposals.status":          "PENDING",
	"onboarding_proposals.applied_crew_id": nil,
	// artifact_addresses: a name is small letters, digits and hyphens.
	"artifact_addresses.name": "gen-artifact-address",
}

// seedOneBackupTable attempts to synthesise a single row into table. Reports
// why it could not, so the caller can retry (a parent may be seeded later in
// BackupTables order) and ultimately report the shortfall.
func seedOneBackupTable(t *testing.T, db *sql.DB, table, workspaceID string) error {
	t.Helper()
	if table == "slides_heads" {
		// Adapt the frozen fixture's separate typed Slides Page using the
		// pure storage model, without its deferred runtime. Keep all four durable
		// tables populated so fork row-parity assertions exercise their FKs.
		if _, err := db.ExecContext(t.Context(), `INSERT OR IGNORE INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) SELECT 'gen_slides_page',?,'gen-slides-page','Generated Slides',owner_user_id,'{}' FROM pages WHERE workspace_id=? AND owner_user_id IS NOT NULL AND owner_crew_id IS NULL LIMIT 1`, workspaceID, workspaceID); err != nil {
			return err
		}
		deck := slides.Deck{SchemaVersion: 1, DeckID: "gen_slides_page", Width: 960, Height: 540, Theme: slides.Theme{Background: "#ffffff", Color: "#000000", FontFamily: "Arial", FontSize: 24}, SlideOrder: []string{"slide_one"}, Slides: []slides.Slide{{ID: "slide_one", Notes: "Retained fixture", Elements: []slides.Element{}}}}
		content, err := slides.Canonical(deck)
		if err != nil {
			return err
		}
		hash, err := slides.DeckHash(deck)
		if err != nil {
			return err
		}
		for _, row := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO slides_heads(workspace_id,page_id,schema_version,head_rev,order_version,canonical_json,content_hash) VALUES(?,'gen_slides_page',1,1,1,?,?)`, []any{workspaceID, content, hash}},
			{`INSERT INTO slides_revisions(workspace_id,page_id,rev,parent_rev,order_version,schema_version,canonical_json,content_hash,actor,kind,mutation_id) VALUES(?,'gen_slides_page',1,0,1,1,?,?,'human','initialize','original_initialize')`, []any{workspaceID, content, hash}},
			{`INSERT INTO slides_receipts(workspace_id,page_id,mutation_id,request_hash,actor,rev,order_version,kind,content_hash) VALUES(?,'gen_slides_page','original_initialize',?,'human',1,1,'initialize',?)`, []any{workspaceID, hash, hash}},
			{`INSERT INTO slides_object_ids(workspace_id,page_id,object_id,object_kind) VALUES(?,'gen_slides_page','slide_one','slide')`, []any{workspaceID}},
		} {
			if _, err := db.ExecContext(t.Context(), row.query, row.args...); err != nil {
				return err
			}
		}
		return nil
	}
	if table == "slides_revisions" || table == "slides_receipts" || table == "slides_object_ids" {
		var count int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table+` WHERE workspace_id=?`, workspaceID).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("Slides parent not seeded")
		}
		return nil
	}
	if table == "documents" {
		// A single synthetic Page cannot host Docs and legacy panels together.
		// Keep a separate, explicitly human-owned Page so both families and
		// dependent webhooks are actually exercised by the every-table suite.
		if _, err := db.ExecContext(context.Background(), `INSERT OR IGNORE INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) SELECT 'gen_documents_page',?,'gen-documents-page','Generated document',owner_user_id,'{}' FROM pages WHERE workspace_id=? AND owner_user_id IS NOT NULL AND owner_crew_id IS NULL LIMIT 1`, workspaceID, workspaceID); err != nil {
			return err
		}
		_, err := db.ExecContext(context.Background(), `INSERT INTO documents(workspace_id,page_id,schema_version,snapshot,projection) VALUES(?,'gen_documents_page',1,?,?)`, workspaceID, []byte("generated-document-snapshot"), []byte(`[]`))
		return err
	}
	createSQL := tableCreateSQL(t, db, table)
	if createSQL == "" {
		return fmt.Errorf("absent from schema")
	}
	cols := tableGenColumns(t, db, table)
	fks := tableGenFKs(t, db, table)
	allowed := checkAllowedValues(createSQL)

	var names []string
	var args []any
	for _, c := range cols {
		lower := strings.ToLower(c.name)
		if override, ok := genColumnOverrides[table+"."+strings.ToLower(c.name)]; ok {
			if override == nil {
				continue
			}
			names = append(names, c.name)
			args = append(args, override)
			continue
		}
		switch {
		case lower == "id" && c.pk:
			names = append(names, c.name)
			args = append(args, "gen_"+table)
		case lower == "workspace_id":
			names = append(names, c.name)
			args = append(args, workspaceID)
		default:
			if fk, ok := fks[c.name]; ok {
				v, found := resolveFKValue(t, db, fk, workspaceID)
				if !found {
					if c.notNull && !c.hasDflt {
						return fmt.Errorf("%s → %s.%s has no candidate row",
							c.name, fk.refTable, fk.refColumn)
					}
					continue // nullable FK: leave it NULL
				}
				names = append(names, c.name)
				args = append(args, v)
				continue
			}
			if c.notNull && !c.hasDflt {
				names = append(names, c.name)
				args = append(args, synthValue(table, c, allowed, createSQL))
			}
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("no columns to write")
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
	stmt := fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`,
		table, strings.Join(names, ","), placeholders)
	if _, err := db.ExecContext(context.Background(), stmt, args...); err != nil {
		return err
	}
	return nil
}

// seedRowPerBackupTable synthesises one row into every BackupTables entry it
// can. Returns the tables it seeded and the ones it could not, so the caller
// can report coverage.
//
// Runs repeatedly until a pass seeds nothing new: BackupTables is ordered for
// FK-safe RESTORE, which is not the same as an order in which every parent
// happens to precede every child of a synthetic fixture (milestones is listed
// before projects, for one). A fixed point is simpler and more robust than
// hand-maintaining a second ordering.
func seedRowPerBackupTable(t *testing.T, db *sql.DB, workspaceID string) (seeded, skipped []string) {
	t.Helper()

	done := map[string]bool{}
	failures := map[string]string{}
	for {
		progress := false
		for _, table := range backup.BackupTables {
			// Scope-bound operation fingerprints cannot be silently re-keyed for a
			// fork. Dedicated exact-ID/refusal regressions cover these durable tables:
			// TestMooringCollaborationBackupPreservesLedgerCheckpointTaskAudit and
			// TestMooringCollaborationRestoreRefusesRemapAndCollisionBeforeWrites.
			if strings.HasPrefix(table, "mooring_collab_") {
				failures[table] = "qualified clone/remap unavailable; dedicated exact-ID/refusal tests"
				continue
			}
			if done[table] {
				continue
			}
			if err := seedOneBackupTable(t, db, table, workspaceID); err != nil {
				failures[table] = err.Error()
				continue
			}
			done[table] = true
			delete(failures, table)
			seeded = append(seeded, table)
			progress = true
		}
		if !progress {
			break
		}
	}
	for _, table := range backup.BackupTables {
		if reason, ok := failures[table]; ok {
			skipped = append(skipped, fmt.Sprintf("%s (%s)", table, reason))
		}
	}
	return seeded, skipped
}

// countRows returns the current row count of every table in BackupTables that
// exists in the schema.
func countBackupTableRows(t *testing.T, db *sql.DB) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, table := range backup.BackupTables {
		if tableCreateSQL(t, db, table) == "" {
			continue
		}
		var n int
		if err := db.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		out[table] = n
	}
	return out
}

// Forks clear replay capabilities but preserve canonical history and the
// revision mutation IDs that prevent those mutations being applied anew.
func assertForkedSlidesFixture(t *testing.T, db *sql.DB, sourceWorkspace, forkWorkspace string) {
	t.Helper()
	for _, table := range []string{"slides_heads", "slides_revisions", "slides_receipts", "slides_object_ids"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE workspace_id=?`, sourceWorkspace).Scan(&count); err != nil || count != 1 {
			t.Fatalf("source %s coverage=%d err=%v", table, count, err)
		}
	}
	for _, table := range []string{"slides_heads", "slides_revisions"} {
		var pageID, canonical, hash string
		if err := db.QueryRow(`SELECT page_id,canonical_json,content_hash FROM `+table+` WHERE workspace_id=?`, forkWorkspace).Scan(&pageID, &canonical, &hash); err != nil {
			t.Fatal(err)
		}
		deck, err := slides.Decode([]byte(canonical))
		if err != nil || pageID == "gen_slides_page" || deck.DeckID != pageID {
			t.Fatalf("fork %s canonical Page identity: page=%q deck=%q err=%v", table, pageID, deck.DeckID, err)
		}
		if got, err := slides.DeckHash(deck); err != nil || got != hash {
			t.Fatalf("fork %s canonical hash=%q want=%q err=%v", table, got, hash, err)
		}
	}
	for _, check := range []struct {
		query string
		want  int
	}{
		{`SELECT COUNT(*) FROM slides_receipts WHERE workspace_id=?`, 0},
		{`SELECT COUNT(*) FROM slides_revisions WHERE workspace_id=? AND rev=1 AND mutation_id='original_initialize'`, 1},
		{`SELECT COUNT(*) FROM slides_object_ids WHERE workspace_id=? AND object_id='slide_one' AND object_kind='slide'`, 1},
	} {
		var count int
		if err := db.QueryRow(check.query, forkWorkspace).Scan(&count); err != nil || count != check.want {
			t.Fatalf("fork history/replay policy: %s count=%d want=%d err=%v", check.query, count, check.want, err)
		}
	}
}

// TestForkedRestore_EveryBackupTable answers #2260's "worth answering while
// investigating": fork a bundle carrying at least one row for as much of
// BackupTables as can be synthesised, into the same instance, and require both
// referential integrity and row-count parity afterwards.
func TestForkedRestore_EveryBackupTable(t *testing.T) {
	ctx := context.Background()

	source := openMigratedDB(t)
	workspaceID := seedWorkspace(t, source)
	seedLiveMission(t, source, workspaceID)
	seeded, skipped := seedRowPerBackupTable(t, source, workspaceID)

	// Coverage is part of the result: a future schema change that makes the
	// generator give up on a table should be visible, not silent.
	sort.Strings(skipped)
	t.Logf("row-per-table fixture: seeded %d table(s); could not seed %d:\n  %s",
		len(seeded), len(skipped), strings.Join(skipped, "\n  "))
	// Pinned to the coverage the fixture achieves today (102 of 104; the five
	// #2274 dead names never counted, they only inflated the denominator), not a
	// token floor: a schema change that halves real coverage must fail here,
	// not pass while the doc comment above still claims "every table". Lower
	// it only with a reason written next to the new number.
	const minSeeded = 100
	if len(seeded) < minSeeded {
		t.Fatalf("only %d of %d BackupTables entries got a row (floor %d) — the "+
			"generator has stopped covering enough of the schema for this test "+
			"to mean anything", len(seeded), len(backup.BackupTables), minSeeded)
	}

	// What the bundle actually carries, per table. Taken from the same public
	// dump the backup uses, so the expectation below is the bundle's own truth
	// rather than a guess about the fixture.
	dump, err := backup.DumpWorkspace(ctx, source, workspaceID)
	if err != nil {
		t.Fatalf("DumpWorkspace: %v", err)
	}

	// A table the generator seeded but whose row never reached the dump is
	// coverage lost in silence: it is reported as seeded above, and the
	// parity loop below skips it as want == 0. Name those, so a synthesised
	// row that landed outside the workspace scope (an FK resolved to a
	// parent the dump does not own) is visible rather than counted.
	var seededButAbsent []string
	for _, table := range seeded {
		if len(dump.Tables[table]) == 0 {
			seededButAbsent = append(seededButAbsent, table)
		}
	}
	if len(seededButAbsent) > 0 {
		sort.Strings(seededButAbsent)
		t.Logf("seeded but absent from the workspace dump (%d), so exempt from "+
			"parity:\n  %s", len(seededButAbsent), strings.Join(seededButAbsent, "\n  "))
	}

	before := countBackupTableRows(t, source)
	sourceOwnedBefore := workspaceOwnedRowCounts(t, source, workspaceID)

	const passphrase = "fork-every-table-pass-123"
	actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
	created, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
		Scope:       backup.ScopeWorkspace,
		WorkspaceID: workspaceID,
		OutputDir:   t.TempDir(),
		Actor:       actor,
		Passphrase:  passphrase,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}

	res, err := backup.RestoreBackup(ctx, source, backup.RestoreOptions{
		Path:        created.Path,
		Passphrase:  passphrase,
		Actor:       actor,
		AsWorkspace: "e2e-ws-every-table-fork",
	})
	if err != nil {
		t.Fatalf("RestoreBackup --as-workspace: %v", err)
	}
	if res.RestoredWorkspaceID == "" || res.RestoredWorkspaceID == workspaceID {
		t.Fatalf("--as-workspace did not fork the workspace (got %q, source %q)",
			res.RestoredWorkspaceID, workspaceID)
	}

	assertNoFKViolations(t, source, "after every-table --as-workspace fork")
	// Integrity and row counts cannot tell which workspace a new row landed
	// in (#5575); ownership is its own assertion.
	assertSourceUntouched(t, sourceOwnedBefore, workspaceOwnedRowCounts(t, source, workspaceID))
	assertForkedSlidesFixture(t, source, workspaceID, res.RestoredWorkspaceID)

	after := countBackupTableRows(t, source)
	extra := forkExtraRows(dump, actor.UserID)
	extra["agent_skills"] -= forkDetachedSkillAssignments(dump)
	var lost []string
	for _, table := range backup.BackupTables {
		want := len(dump.Tables[table])
		if want == 0 {
			continue
		}
		if backup.NonRemappablePKTablesForTest[table] {
			// Globally namespaced: the bundle rows are meant to collide
			// with the target's own and be ignored. Assert THAT, so a
			// change of policy here fails loudly too.
			if got := after[table] - before[table]; got != 0 {
				t.Errorf("%s is non-remappable but the fork added %d row(s); "+
					"a globally namespaced table must pass through", table, got)
			}
			continue
		}
		if reason, known := knownForkDrops[table]; known {
			// A pinned gap: the bundle rows are known to be eaten today.
			// Assert the count that documents it, so fixing one of these
			// fails here and the entry can be removed.
			if got := after[table] - before[table]; got != 0 {
				t.Errorf("%s is listed in knownForkDrops (%s) but the fork added %d row(s) — "+
					"if that gap is fixed, delete the knownForkDrops entry", table, reason, got)
			}
			continue
		}
		if table == "artifact_addresses" {
			// An address belongs to one workspace of the installation. A copy
			// takes none and the restore names them
			// (TestArtifactAddressesReturnOnlyToTheirWorkspace).
			if got := after[table] - before[table]; got != 0 {
				t.Errorf("fork took %d short address(es)", got)
			}
			continue
		}
		if table == "slides_receipts" {
			// Frozen source fork security policy: replay capabilities are
			// cleared; the canonical history and mutation tombstone are
			// asserted above, with explicit populated source coverage.
			if got := after[table] - before[table]; got != 0 {
				t.Errorf("fork revived %d Slides receipts", got)
			}
			continue
		}
		want += extra[table]
		if got := after[table] - before[table]; got != want {
			lost = append(lost, fmt.Sprintf(
				"%s: bundle carried %d row(s), fork added %d", table, len(dump.Tables[table]), got))
		}
	}
	if len(lost) > 0 {
		t.Errorf("a forked restore silently dropped rows (INSERT OR IGNORE swallowed a "+
			"non-PK UNIQUE collision — the #2260 class of bug):\n  %s",
			strings.Join(lost, "\n  "))
	}
}
