package backup

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// ErrPayloadWorkspaceMismatch is the refusal for a bundle whose payload does
// not belong to the workspace its manifest names. It wraps ErrInvalidManifest,
// so the HTTP layer answers it like any other bundle that is not what it
// claims to be.
var ErrPayloadWorkspaceMismatch = fmt.Errorf("%w: the payload belongs to a different workspace than the manifest names", ErrInvalidManifest)

// checkPayloadWorkspaceAnchor requires the decrypted payload to belong to the
// workspace the manifest names: the dump's scope anchor, its workspace
// row (id and name), and every row's workspace_id.
//
// Who may restore a bundle is decided from the manifest, but --replace and
// the inserts act on the payload. The manifest is plain JSON beside the
// payload, covered by neither the payload checksum nor the encryption, so a
// bundle whose manifest names workspace A can carry workspace B's rows: an
// admin of A could then wipe or overwrite B. Every release writes the anchor
// from the same transaction as the dump (DumpWorkspace and DumpCrew scope
// every row to it), so an intact bundle always passes.
//
// A manifest with no workspace anchor (a hand-built or pre-anchor bundle) is
// not checked here: there is nothing to compare against, and the restore's
// authorization is what refuses such a bundle to anyone but an instance
// administrator.
func checkPayloadWorkspaceAnchor(m *Manifest, dump *DBDump) error {
	if m == nil || dump == nil || m.Contents.Workspace == nil || m.Contents.Workspace.ID == "" {
		return nil
	}
	anchor := m.Contents.Workspace
	fail := func(detail string) error {
		name := anchor.Slug
		if name == "" {
			name = "(no name)"
		}
		return fmt.Errorf("%w: the manifest names workspace %s (id %s), but %s. "+
			"The manifest is not covered by the payload checksum or the encryption, so this bundle was put together from two sources or changed after it was written. "+
			"Nothing was restored. Restore an unmodified copy of the bundle",
			ErrPayloadWorkspaceMismatch, name, anchor.ID, detail)
	}
	if dump.WorkspaceID != "" && dump.WorkspaceID != anchor.ID {
		return fail(fmt.Sprintf("its payload was taken from workspace id %s", dump.WorkspaceID))
	}
	workspaces := dump.Tables["workspaces"]
	if len(workspaces) > 1 {
		ids := make([]string, 0, len(workspaces))
		for _, r := range workspaces {
			ids = append(ids, rowString(r, "id"))
		}
		return fail(fmt.Sprintf("its payload carries %d workspaces (%s)", len(workspaces), strings.Join(ids, ", ")))
	}
	for _, r := range workspaces {
		if id := rowString(r, "id"); id != anchor.ID {
			return fail(fmt.Sprintf("its payload carries workspace id %s", id))
		}
		if slug := rowString(r, "slug"); anchor.Slug != "" && slug != anchor.Slug {
			return fail(fmt.Sprintf("its payload carries the workspace under the name %s", slug))
		}
	}
	tables := make([]string, 0, len(dump.Tables))
	for table := range dump.Tables {
		if table != "workspaces" {
			tables = append(tables, table)
		}
	}
	sort.Strings(tables)
	var foreign []string
	for _, table := range tables {
		n, example := 0, ""
		for _, r := range dump.Tables[table] {
			v, ok := r["workspace_id"]
			if !ok || v == nil {
				continue
			}
			s, isString := v.(string)
			if isString && (s == "" || s == anchor.ID) {
				continue
			}
			if !isString {
				s = fmt.Sprint(v)
			}
			if n == 0 {
				example = s
			}
			n++
		}
		if n > 0 {
			foreign = append(foreign, fmt.Sprintf("%s: %d row(s), e.g. workspace id %s", table, n, example))
		}
	}
	if len(foreign) > 0 {
		const shown = 5
		more := ""
		if len(foreign) > shown {
			more = fmt.Sprintf("; +%d more table(s)", len(foreign)-shown)
			foreign = foreign[:shown]
		}
		return fail("its payload holds rows of another workspace (" + strings.Join(foreign, "; ") + more + ")")
	}
	return nil
}

// anchorParentTables are the workspace-owned tables a dumped row can point
// into through a parent id (crew_id, agent_id, chat_id, ...) instead of a
// workspace_id of its own. They are the parents the dumper's scope clauses
// (workspaceFilterSQL) reach a workspace through, so every legitimate row of
// a workspace or crew bundle references one of them only inside its own
// workspace.
var anchorParentTables = []string{
	"crews",
	"agents",
	"chats",
	"projects",
	"pipelines",
	"pipeline_runs",
	"pages",
	"missions",
	"inbox_items",
	"agent_operations",
	"artifact_versions",
	"artifact_project_comments",
	"crew_network_requests",
	"workspace_conversations",
}

// anchorNamedParents maps the bare parent-id columns the schema does not
// always declare a REFERENCES clause for to the table they name.
var anchorNamedParents = map[string]string{
	"crew_id":  "crews",
	"agent_id": "agents",
	"chat_id":  "chats",
}

// checkPayloadParentAnchor extends checkPayloadWorkspaceAnchor to rows that
// are scoped to a workspace only through a parent: a crew_members or
// crew_mcp_servers row names a crew, not a workspace. Every such parent id
// in the dump must name a row the same dump carries (and which is therefore
// anchored itself) or a target row of the anchor workspace. An id that names
// a target row of any other workspace is refused before anything is
// written: INSERT OR IGNORE would otherwise attach the bundle's row to that
// other workspace's crew, agent or chat.
//
// forked is true for --as-workspace / --as-crew, where RemapIDs gives every
// carried row a fresh id: a carried id then never reaches a target row, so
// only the ids the dump does not carry are looked up. On an ordinary
// restore a carried id is looked up too, because the target row under that
// id is the one the bundle's children would land on.
//
// An id that names no target row is left to the foreign-key check: nothing
// of another workspace can be reached through it.
func checkPayloadParentAnchor(ctx context.Context, db *sql.DB, m *Manifest, dump *DBDump, forked bool) error {
	if db == nil || m == nil || dump == nil || m.Contents.Workspace == nil || m.Contents.Workspace.ID == "" {
		return nil
	}
	anchor := m.Contents.Workspace
	parents := make(map[string]bool, len(anchorParentTables))
	for _, p := range anchorParentTables {
		parents[p] = true
	}

	// refs[parent][column] is the set of ids the dump points at.
	refs := map[string]map[string]map[string]bool{}
	add := func(parent, column, id string) {
		if refs[parent] == nil {
			refs[parent] = map[string]map[string]bool{}
		}
		if refs[parent][column] == nil {
			refs[parent][column] = map[string]bool{}
		}
		refs[parent][column][id] = true
	}
	tables := make([]string, 0, len(dump.Tables))
	for table := range dump.Tables {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	for _, table := range tables {
		rows := dump.Tables[table]
		if len(rows) == 0 || !sqlIdentifierRe.MatchString(table) {
			continue
		}
		edges, err := introspectForeignKeys(ctx, db, table)
		if err != nil {
			return err
		}
		edges = append(edges, virtualForeignKeys[table]...)
		declared := map[string]bool{}
		for _, e := range edges {
			declared[e.column] = true
		}
		for column, parent := range anchorNamedParents {
			if !declared[column] {
				edges = append(edges, foreignKeyEdge{column: column, refTable: parent, refColumn: "id"})
			}
		}
		for _, e := range edges {
			if !parents[e.refTable] || !sqlIdentifierRe.MatchString(e.refColumn) {
				continue
			}
			for _, r := range rows {
				if id, ok := r[e.column].(string); ok && id != "" {
					add(e.refTable, e.refColumn, id)
				}
			}
		}
	}

	var foreign []string
	for _, parent := range anchorParentTables {
		byColumn := refs[parent]
		if len(byColumn) == 0 {
			continue
		}
		cols, err := anchorTableColumns(ctx, db, parent)
		if err != nil {
			return err
		}
		if len(cols) == 0 {
			continue // not in the target schema: nothing there to reach
		}
		outside, args, ok := anchorOutsideClause(parent, cols, anchor.ID)
		if !ok {
			continue
		}
		columns := make([]string, 0, len(byColumn))
		for c := range byColumn {
			columns = append(columns, c)
		}
		sort.Strings(columns)
		for _, column := range columns {
			if !cols[column] {
				continue
			}
			carried := map[string]bool{}
			if forked {
				for _, r := range dump.Tables[parent] {
					if id, ok := r[column].(string); ok && id != "" {
						carried[id] = true
					}
				}
			}
			ids := make([]string, 0, len(byColumn[column]))
			for id := range byColumn[column] {
				if !carried[id] {
					ids = append(ids, id)
				}
			}
			sort.Strings(ids)
			hits, err := anchorForeignIDs(ctx, db, parent, column, outside, args, ids)
			if err != nil {
				return err
			}
			if len(hits) > 0 {
				foreign = append(foreign, fmt.Sprintf("%s: %d id(s), e.g. %s", parent, len(hits), hits[0]))
			}
		}
	}
	if len(foreign) == 0 {
		return nil
	}
	name := anchor.Slug
	if name == "" {
		name = "(no name)"
	}
	return fmt.Errorf("%w: the manifest names workspace %s (id %s), but its payload points at rows another workspace on this instance owns (%s). "+
		"A bundle of one workspace never references another workspace's crews, agents or chats, so this bundle was changed after it was written. "+
		"Nothing was restored. Restore an unmodified copy of the bundle",
		ErrPayloadWorkspaceMismatch, name, anchor.ID, strings.Join(foreign, "; "))
}

// anchorOutsideClause is the condition a target row of parent meets when it
// belongs to a workspace other than workspaceID. A row with no workspace
// (NULL or empty) is not counted: it belongs to no other workspace either.
func anchorOutsideClause(parent string, cols map[string]bool, workspaceID string) (string, []any, bool) {
	if cols["workspace_id"] {
		return "workspace_id IS NOT NULL AND workspace_id != '' AND workspace_id != ?", []any{workspaceID}, true
	}
	if where, args, custom := workspaceFilterSQL(parent, workspaceID); custom {
		// NOT over a NULL comparison stays NULL, so a row whose scope
		// column is NULL is not counted.
		return "NOT (" + where + ")", args, true
	}
	return "", nil, false
}

// anchorForeignIDs returns the ids among ids that name a target row of
// parent matching outside.
func anchorForeignIDs(ctx context.Context, db *sql.DB, parent, column, outside string, outsideArgs []any, ids []string) ([]string, error) {
	const chunkSize = 500
	var hits []string
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		args := make([]any, 0, end-start+len(outsideArgs))
		for _, id := range ids[start:end] {
			args = append(args, id)
		}
		args = append(args, outsideArgs...)
		query := fmt.Sprintf("SELECT %s FROM %s WHERE %s IN (%s) AND (%s)",
			quoteIdent(column), quoteIdent(parent), quoteIdent(column),
			strings.TrimSuffix(strings.Repeat("?,", end-start), ","), outside)
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("backup: check payload parents in %s: %w", parent, err)
		}
		for rows.Next() {
			var id sql.NullString
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("backup: check payload parents in %s: %w", parent, err)
			}
			hits = append(hits, id.String)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("backup: check payload parents in %s: %w", parent, err)
		}
	}
	sort.Strings(hits)
	return hits, nil
}

// anchorTableColumns lists the target table's columns; empty when the
// table does not exist.
func anchorTableColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+quoteIdent(table)+`)`)
	if err != nil {
		return nil, fmt.Errorf("backup: columns of %s: %w", table, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("backup: columns of %s: %w", table, err)
		}
		out[name] = true
	}
	return out, rows.Err()
}
