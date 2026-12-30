package journal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// ErrInvalidCursor identifies malformed client pagination input, distinct from storage errors.
var ErrInvalidCursor = errors.New("journal: bad cursor")

// Query filters List and Stream reads. Zero fields are omitted from the
// resulting WHERE clause so "give me everything in workspace W" is just
// Query{WorkspaceID: "W"}. Limit defaults to 100 when zero; the handler
// validates against an upper bound (1000) before calling in.
type Query struct {
	WorkspaceID string
	// HTTP readers apply the current audience only to verified TEXT source projections.
	SourceAudienceSQL  string
	SourceAudienceArgs []any
	// WithheldTextSQL is true for entries the reader gets without the text
	// WithholdText removes. A search does not find them.
	WithheldTextSQL  string
	WithheldTextArgs []any
	CrewID           string
	AgentID          string
	MissionID        string
	// CrewIDs / AgentIDs are multi-valued counterparts to CrewID /
	// AgentID. When non-empty they take precedence — the SQL emits an
	// IN-clause covering every supplied id. Single-valued fields are
	// kept for backwards compatibility with existing call sites.
	CrewIDs  []string
	AgentIDs []string
	Types    []EntryType
	// ExcludeTypes filters out entries of the listed types. Useful for
	// "show me everything except container.metrics" without having to
	// maintain a 50-element inclusion list. Combines AND with Types
	// (the matching set is `Types` minus `ExcludeTypes`).
	ExcludeTypes []EntryType
	Severities   []Severity
	ActorTypes   []ActorType // empty → any actor; use to filter by user/agent/system/keeper
	Priorities   []Priority  // empty → any priority; use to surface only 'permanent'+'high'+'pin' etc.
	TraceID      string      // when set, narrows to a single run (run.* + every span sharing trace_id)
	// ActorID narrows to entries stamped with this actor_id. Ad-hoc
	// agent runs correlate via TraceID (== run.id); pipeline/routine
	// runs never set TraceID (internal/pipeline/journal.go stamps
	// ActorID: runID on every emit instead) — ActorID is the filter
	// that reaches those. Combines AND with every other filter.
	ActorID string
	// RunID answers "everything that happened during this run", whichever
	// engine ran it. A run id reaches the journal by three doors and which
	// one depends on the engine: ad-hoc agent runs stamp trace_id
	// (internal/api/assignments_run.go), routine runs stamp actor_id
	// (internal/pipeline/journal.go) AND payload.run_id, the latter surfaced
	// as the generated column run_id (v120, indexed idx_journal_ws_run).
	//
	// TraceID and ActorID already existed but they AND together, so a caller
	// setting both to the same run id got zero rows — the one shape that
	// looks most like the right question. RunID ORs the doors instead, which
	// is the rule internal/api/pipeline_runs.go:452 arrived at independently
	// for the run-log console. Combines AND with every other filter.
	RunID  string
	Since  time.Time
	Until  time.Time
	Cursor string // opaque — set from a prior page's last entry ID+TS
	Limit  int

	// FTSQuery is a free-text search applied via the journal_entries_fts
	// virtual table (migration 55). When non-empty, List joins the FTS5
	// shadow table and adds a MATCH predicate. The string is tokenised on
	// whitespace and the terms AND together — word order does not matter
	// and the last term prefix-matches, so a half-typed word still finds
	// rows. Every term is quoted, so FTS5 operators (NEAR, OR, NOT, *,
	// column filters) inside the input stay literal text. Empty string →
	// no FTS constraint, regular indexed lookup. See fts5Query.
	FTSQuery string
}

// fts5Query turns a user's free-text search into an FTS5 MATCH
// expression. Each whitespace-separated term becomes its own quoted
// phrase literal and the phrases are ANDed together, so `session morgan`
// finds exactly what `morgan session` finds. The final term also gets a
// trailing `*`, making it a prefix match: search is interactive and the
// last word is usually the one still being typed, so `morg` has to reach
// `morgan` rather than answering "no entries match" (#2206).
//
// Quoting every term is what preserves the operator-neutralisation
// guarantee the original phrase-only implementation bought: a term like
// AND / OR / NOT / NEAR(…) / `*` / `summary:x` / a stray `"` is inert
// inside a phrase literal, so nothing a user types can restructure the
// query or make SQLite raise a syntax error. Internal double quotes are
// doubled per the FTS5 grammar.
//
// Terms with no letter or digit in them (a lone `*`, `--`, `…`) are
// dropped: the tokenizer yields nothing for them, and an empty phrase
// ANDed into the expression matches zero rows — which would turn
// `morgan *` into a false empty result. Input consisting only of such
// terms keeps the pre-tokenisation behaviour and stays unmatchable (an
// empty phrase literal) rather than silently widening to "everything".
//
// Returns "" — meaning no FTS constraint at all — only for input that is
// empty or whitespace.
func fts5Query(s string) string {
	terms := strings.Fields(s)
	if len(terms) == 0 {
		return ""
	}
	phrases := make([]string, 0, len(terms))
	for _, term := range terms {
		if !hasTokenChar(term) {
			continue
		}
		// Replace each `"` with `""` to escape it inside the phrase literal.
		phrases = append(phrases, `"`+strings.ReplaceAll(term, `"`, `""`)+`"`)
	}
	if len(phrases) == 0 {
		return `""`
	}
	phrases[len(phrases)-1] += "*"
	return strings.Join(phrases, " AND ")
}

// hasTokenChar reports whether s holds anything the FTS5 tokenizer would
// turn into a searchable token. Approximated as "contains a letter or a
// digit", which is what the `porter ascii` tokenizer indexes.
func hasTokenChar(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// buildJournalFilters translates q's filter fields into WHERE conditions
// and args, workspace scope first. Shared by List and Count so the two
// can never drift — a filtered "N events" badge must show the same total
// as the rows the user can actually paginate through.
func buildJournalFilters(q Query) (conds []string, args []any) {
	conds = append(conds, "workspace_id = ?")
	args = append(args, q.WorkspaceID)
	if q.SourceAudienceSQL != "" {
		conds = append(conds, q.SourceAudienceSQL)
		args = append(args, q.SourceAudienceArgs...)
	}

	if len(q.CrewIDs) > 0 {
		conds = append(conds, "crew_id IN ("+sqlInPlaceholders(len(q.CrewIDs))+")")
		for _, id := range q.CrewIDs {
			args = append(args, id)
		}
	} else if q.CrewID != "" {
		conds = append(conds, "crew_id = ?")
		args = append(args, q.CrewID)
	}
	if len(q.AgentIDs) > 0 {
		conds = append(conds, "agent_id IN ("+sqlInPlaceholders(len(q.AgentIDs))+")")
		for _, id := range q.AgentIDs {
			args = append(args, id)
		}
	} else if q.AgentID != "" {
		conds = append(conds, "agent_id = ?")
		args = append(args, q.AgentID)
	}
	if q.WithheldTextSQL != "" && (q.MissionID != "" || q.TraceID != "" || q.ActorID != "" || q.RunID != "") {
		// A command handed out as a summary does not say which run or work it
		// belongs to, so a filter on those must not say it either.
		conds = append(conds, "(entry_type <> 'exec.command' OR NOT "+q.WithheldTextSQL+")")
		args = append(args, q.WithheldTextArgs...)
	}
	if q.MissionID != "" {
		conds = append(conds, "mission_id = ?")
		args = append(args, q.MissionID)
	}
	if q.TraceID != "" {
		conds = append(conds, "trace_id = ?")
		args = append(args, q.TraceID)
	}
	if q.ActorID != "" {
		conds = append(conds, "actor_id = ?")
		args = append(args, q.ActorID)
	}
	if q.RunID != "" {
		// One parenthesised OR, appended as a single condition, so it ANDs
		// with its neighbours instead of leaking an OR into the WHERE chain
		// and quietly widening every other filter.
		conds = append(conds, "(trace_id = ? OR actor_id = ? OR run_id = ?)")
		args = append(args, q.RunID, q.RunID, q.RunID)
	}
	if len(q.Types) > 0 {
		conds = append(conds, "entry_type IN ("+sqlInPlaceholders(len(q.Types))+")")
		for _, t := range q.Types {
			args = append(args, string(t))
		}
	}
	if len(q.ExcludeTypes) > 0 {
		conds = append(conds, "entry_type NOT IN ("+sqlInPlaceholders(len(q.ExcludeTypes))+")")
		for _, t := range q.ExcludeTypes {
			args = append(args, string(t))
		}
	}
	if len(q.Severities) > 0 {
		conds = append(conds, "severity IN ("+sqlInPlaceholders(len(q.Severities))+")")
		for _, s := range q.Severities {
			args = append(args, string(s))
		}
	}
	if len(q.ActorTypes) > 0 {
		conds = append(conds, "actor_type IN ("+sqlInPlaceholders(len(q.ActorTypes))+")")
		for _, a := range q.ActorTypes {
			args = append(args, string(a))
		}
	}
	if len(q.Priorities) > 0 {
		conds = append(conds, "priority IN ("+sqlInPlaceholders(len(q.Priorities))+")")
		for _, p := range q.Priorities {
			args = append(args, string(p))
		}
	}
	if !q.Since.IsZero() {
		conds = append(conds, "ts >= ?")
		args = append(args, formatSinceBound(q.Since))
	}
	if !q.Until.IsZero() {
		conds = append(conds, "ts <= ?")
		args = append(args, formatUntilBound(q.Until))
	}
	return conds, args
}

// applyFTS appends the FTS5 free-text predicate when q.FTSQuery is set
// and returns the FROM clause to use. We JOIN the shadow table on rowid
// (external-content FTS5 — see migration 55) and add a MATCH predicate.
// The per-term phrase quoting in fts5Query neutralises special operators
// so an end-user typing `db OR foo*` doesn't unexpectedly broaden the
// search, while still ANDing the terms so word order doesn't matter.
//
// Column references in the callers' SELECTs must be table-qualified
// because the FTS shadow table also has `summary` and `payload`
// columns; everything the WHERE clause touches (workspace_id, crew_id,
// ts, …) lives only on the base table so bare references stay
// unambiguous.
func applyFTS(q Query, conds []string, args []any) ([]string, []any, string) {
	from := "FROM journal_entries"
	if match := fts5Query(q.FTSQuery); match != "" {
		conds = append(conds, publicFolderSearchSQL)
		if q.WithheldTextSQL != "" {
			conds = append(conds, "NOT "+q.WithheldTextSQL)
			args = append(args, q.WithheldTextArgs...)
		}
		// Entries of the Keeper are found by the summary they show, see KeeperFacts,
		// and so are the ones that quote somebody, see ReadableEntry.
		// Protected authorization events contain canonical-only snapshots.
		// Search their summary only, including historical public payload fields.
		// Keep MATCH in separate SELECTs: FTS5 cannot safely plan it under OR.
		workspace := ""
		if q.WorkspaceID != "" {
			workspace = "j.workspace_id=? AND "
		}
		// Generic audit events hide metadata only for these security actions.
		// Invalid historical JSON and absent/null actions remain ordinary search;
		// the predicate must be non-NULL in both the positive and NOT branch.
		protected := `j.entry_type IN ('keeper.request','keeper.decision') OR ` + quotingEntrySQL + ` OR j.entry_type IN (?,?,?,?,?,?,?,?,?,?,?,?) OR
 (j.entry_type IN (?,?,?,?) AND
 CASE WHEN json_valid(j.payload) THEN COALESCE(json_extract(j.payload,'$.action'),'') ELSE '' END IN (?,?,?))`
		conds = append(conds, `journal_entries.rowid IN (
 SELECT j.rowid FROM journal_entries j JOIN journal_entries_fts ON journal_entries_fts.rowid=j.rowid
 WHERE `+workspace+`(`+protected+`) AND `+approvalSummaryShownSQL+` AND (j.entry_type NOT IN ('keeper.request','keeper.decision') OR `+keeperSummaryShownSQL+`) AND journal_entries_fts.summary MATCH ?
 UNION ALL
 SELECT j.rowid FROM journal_entries j JOIN journal_entries_fts ON journal_entries_fts.rowid=j.rowid
 WHERE `+workspace+`NOT (`+protected+`) AND `+approvalSummaryShownSQL+` AND journal_entries_fts MATCH ?)`)
		for range 2 {
			if q.WorkspaceID != "" {
				args = append(args, q.WorkspaceID)
			}
			args = append(args, string(EntryMemberCapabilitiesChanged), string(EntryPageGrantAdded),
				string(EntryPageGrantRemoved), "page.folder_acl_changed", string(EntryMemberAdded),
				string(EntryMemberAccessChanged), string(EntryMemberOwnerCreated),
				string(EntryMemberRemoved), string(EntryInvitationCreated), string(EntryInvitationReissued),
				string(EntryInvitationRevoked), string(EntryInvitationAccepted),
				string(EntryAuditEntityCreated), string(EntryAuditEntityUpdated), string(EntryAuditEntityDeleted), string(EntryAuditEntityRestored),
				"user.session_revoked", "user.sessions_revoked", "user.unlocked", match)
		}
	}
	return conds, args, from
}

// List returns a page of entries matching q, newest first. Pagination is
// keyset: the caller passes the last page's final (ts, id) back as Cursor
// and gets rows strictly older. Offset-based paging is avoided so deep
// pagination stays O(log n).
func List(ctx context.Context, db *sql.DB, q Query) ([]Entry, string, error) {
	if q.WorkspaceID == "" {
		return nil, "", fmt.Errorf("journal: List requires workspace_id")
	}
	if q.Limit <= 0 {
		q.Limit = 100
	}

	conds, args := buildJournalFilters(q)
	if q.Cursor != "" {
		cTS, cID, err := decodeCursor(q.Cursor)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrInvalidCursor, err)
		}
		// Strict < on (ts, id) keeps pagination monotonic when many entries
		// share a millisecond timestamp.
		conds = append(conds, "(ts < ? OR (ts = ? AND id < ?))")
		args = append(args, cTS, cTS, cID)
	}
	conds, args, from := applyFTS(q, conds, args)

	withheld, withheldArgs := q.withheldColumn()
	args = append(withheldArgs, args...)
	query := `SELECT journal_entries.id, journal_entries.workspace_id, journal_entries.crew_id,
		journal_entries.agent_id, journal_entries.mission_id, journal_entries.ts, journal_entries.entry_type,
		journal_entries.severity, journal_entries.priority, journal_entries.actor_type, journal_entries.actor_id,
		journal_entries.summary, journal_entries.payload, journal_entries.refs,
		journal_entries.trace_id, journal_entries.span_id, journal_entries.expires_at, ` + withheld + `
		` + from + `
		WHERE ` + strings.Join(conds, " AND ") + `
		ORDER BY journal_entries.ts DESC, journal_entries.id DESC
		LIMIT ?`
	args = append(args, q.Limit)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("journal: list: %w", err)
	}
	defer rows.Close()

	out := make([]Entry, 0, q.Limit)
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, "", fmt.Errorf("journal: scan: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	var nextCursor string
	if len(out) == q.Limit {
		last := out[len(out)-1]
		nextCursor = encodeCursor(last.TS, last.ID)
	}
	return out, nextCursor, nil
}

// scanEntry decodes the 17-column journal_entries projection shared by List,
// Get and Read, and whether its text is withheld, into an Entry: NULL columns map to zero values, enum
// strings are cast, payload/refs JSON is best-effort unmarshalled and
// timestamps go through parseJournalTS. Both *sql.Row and *sql.Rows
// satisfy the scanner parameter. Scan errors are returned unwrapped so
// callers keep their own context (and Get can spot sql.ErrNoRows).
func scanEntry(s interface{ Scan(...any) error }) (Entry, error) {
	var (
		e                                                  Entry
		crewID, agentID, missionID, actorID                sql.NullString
		traceID, spanID, expires                           sql.NullString
		payloadStr, refsStr, tsStr, sev, prio, actor, kind string
		withheld                                           bool
	)
	if err := s.Scan(
		&e.ID, &e.WorkspaceID, &crewID, &agentID, &missionID, &tsStr,
		&kind, &sev, &prio, &actor, &actorID, &e.Summary, &payloadStr, &refsStr,
		&traceID, &spanID, &expires, &withheld,
	); err != nil {
		return Entry{}, err
	}
	e.CrewID = crewID.String
	e.AgentID = agentID.String
	e.MissionID = missionID.String
	e.ActorID = actorID.String
	e.TraceID = traceID.String
	e.SpanID = spanID.String
	e.Type = EntryType(kind)
	e.Severity = Severity(sev)
	e.Priority = Priority(prio)
	e.ActorType = ActorType(actor)
	if ts, err := parseJournalTS(tsStr); err == nil {
		e.TS = ts
	}
	if expires.Valid {
		if t, err := parseJournalTS(expires.String); err == nil {
			e.ExpiresAt = &t
		}
	}
	if payloadStr != "" && payloadStr != "{}" {
		_ = json.Unmarshal([]byte(payloadStr), &e.Payload)
	}
	if refsStr != "" && refsStr != "{}" {
		_ = json.Unmarshal([]byte(refsStr), &e.Refs)
	}
	if withheld {
		e = WithholdText(e)
	}
	return ReadableEntry(e), nil
}

func (q Query) withheldColumn() (string, []any) {
	if q.WithheldTextSQL == "" {
		return "0", nil
	}
	return q.WithheldTextSQL, append([]any{}, q.WithheldTextArgs...)
}

// Read is Get for a reader: one statement decides whether the entry in q's
// workspace may be read and whether its text may, and returns it. Only the
// audience fields of q apply.
func Read(ctx context.Context, db *sql.DB, q Query, id string) (*Entry, error) {
	withheld, args := q.withheldColumn()
	query := `SELECT id, workspace_id, crew_id, agent_id, mission_id, ts,
		entry_type, severity, priority, actor_type, actor_id, summary, payload, refs, trace_id, span_id, expires_at, ` + withheld + `
		FROM journal_entries WHERE workspace_id = ? AND id = ?`
	args = append(args, q.WorkspaceID, id)
	if q.SourceAudienceSQL != "" {
		query += " AND (" + q.SourceAudienceSQL + ")"
		args = append(args, q.SourceAudienceArgs...)
	}
	e, err := scanEntry(db.QueryRowContext(ctx, query, args...))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("journal: read: %w", err)
	}
	return &e, nil
}

// Get fetches a single entry by ID scoped to a workspace. The workspace
// scope is enforced here rather than at the handler so no cross-tenant
// leaks are possible from an API bug upstream.
func Get(ctx context.Context, db *sql.DB, workspaceID, id string) (*Entry, error) {
	// Direct indexed lookup by (workspace_id, id). A prior version ran
	// a List(Limit:1) first as a "fast path" but that list has no ID
	// filter, so it returns the most recent row in the workspace, not
	// the requested one — which means the fallback below always ran,
	// the List call was pure waste, and CodeRabbit flagged it.
	row := db.QueryRowContext(ctx, `SELECT id, workspace_id, crew_id, agent_id, mission_id, ts,
		entry_type, severity, priority, actor_type, actor_id, summary, payload, refs, trace_id, span_id, expires_at, 0
		FROM journal_entries WHERE workspace_id = ? AND id = ?`, workspaceID, id)
	e, err := scanEntry(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("journal: get: %w", err)
	}
	return &e, nil
}

// CountLimit is how far Count counts. Who may read an entry is decided per
// entry, and nobody acts on the difference between ten thousand and more.
const CountLimit = 10_000

// Count returns the number of entries matching q, or CountLimit+1 when there are
// more than CountLimit. The handler uses it to render "N events" badges without
// paging the full result set.
func Count(ctx context.Context, db *sql.DB, q Query) (int64, error) {
	return countUpTo(ctx, db, q, CountLimit+1)
}

func countUpTo(ctx context.Context, db *sql.DB, q Query, most int64) (int64, error) {
	if q.WorkspaceID == "" {
		return 0, fmt.Errorf("journal: Count requires workspace_id")
	}
	// Same filter + FTS5 join builders as List, so Count returns the
	// same N as the paginated list — otherwise the badge contradicts
	// what the user can scroll through.
	conds, args := buildJournalFilters(q)
	conds, args, from := applyFTS(q, conds, args)
	query := `SELECT COUNT(*) FROM (SELECT 1 ` + from + ` WHERE ` + strings.Join(conds, " AND ") + ` LIMIT ?)`
	var n int64
	if err := db.QueryRowContext(ctx, query, append(args, most)...).Scan(&n); err != nil {
		return 0, fmt.Errorf("journal: count: %w", err)
	}
	return n, nil
}

// encodeCursor packs (ts, id) into an opaque string the caller echoes
// back. Format intentionally opaque so we can migrate to a different
// pagination scheme without breaking API consumers.
func encodeCursor(ts time.Time, id string) string {
	return ts.UTC().Format("2006-01-02T15:04:05.000Z") + "|" + id
}

func decodeCursor(s string) (string, string, error) {
	i := strings.IndexByte(s, '|')
	if i < 0 {
		return "", "", fmt.Errorf("missing separator")
	}
	return s[:i], s[i+1:], nil
}

// boundLayout is the canonical milli-precision layout `emit.go` uses
// for stored entries. Both bound formatters target this layout so
// SQLite's lexicographic comparison stays consistent with stored
// rows — a prior bug formatted Since/Until as RFC3339Nano (which
// strips trailing zeros) and the literal ".000Z" sort produced
// off-by-one inclusion at whole-second timestamps.
const boundLayout = "2006-01-02T15:04:05.000Z"

// formatSinceBound formats a lower-bound timestamp at millisecond
// precision matching the storage format. Sub-millisecond fractions on
// the caller's side are rounded UP — Since is "include rows from this
// instant onward", so a stored row at the same milli that's actually
// before the caller's sub-ms instant must NOT be included. Rounding up
// to the next milli is the conservative direction for a lower bound.
//
// Worked example: caller passes 10:00:00.000500Z. A naive truncation
// would lower the bound to 10:00:00.000Z, which would then INCLUDE a
// row stored as 10:00:00.000Z even though that row is technically
// older than the caller's intent. Ceil to 10:00:00.001Z keeps the
// bound honest at the storage's milli grid.
func formatSinceBound(t time.Time) string {
	t = t.UTC()
	if t.Nanosecond()%int(time.Millisecond) != 0 {
		// Bump the bound up by one full ms minus the existing
		// fractional remainder, then truncate. time.Truncate alone
		// always floors; we want ceil for sub-ms inputs.
		t = t.Truncate(time.Millisecond).Add(time.Millisecond)
	}
	return t.Format(boundLayout)
}

// formatUntilBound formats an upper-bound timestamp at millisecond
// precision matching the storage format. Sub-millisecond fractions are
// rounded DOWN (the natural floor of Truncate) — Until is "no later
// than this instant", so a stored row at the same milli that's
// actually after the caller's sub-ms instant must NOT be included.
// Floor is the conservative direction for an upper bound.
func formatUntilBound(t time.Time) string {
	return t.UTC().Truncate(time.Millisecond).Format(boundLayout)
}

// parseJournalTS accepts both the milli-precision format we write and the
// second-precision format SQLite's built-in datetime('now') produces, so
// rows inserted by migration backfill code still parse cleanly.
func parseJournalTS(s string) (time.Time, error) {
	for _, layout := range []string{
		"2006-01-02T15:04:05.000Z",
		"2006-01-02T15:04:05Z",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("journal: unparseable timestamp %q", s)
}
