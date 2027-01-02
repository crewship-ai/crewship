package backup

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
)

// replace.go — implementation of `--replace` restore mode.
//
// Replace is the canonical disaster-recovery path: an admin has a
// bundle and wants the target instance to look EXACTLY like the
// source did at backup time, including the original workspace ID.
//
// The previous strict-ID gate in the API handler rejected this
// scenario because a post-`dev.sh nuke` bootstrap generates a fresh
// workspace CUID that never matches the bundle's. The fix here is
// twofold:
//
//   1. The API gate (bundleBelongsToWorkspace) is dropped for
//      restore — admin role is the only authorisation needed.
//   2. Before INSERT, ReplaceWorkspaceContents walks the FK-discovered
//      table set and DELETEs every row belonging to the target
//      workspace by either id or slug match. The bundle then lands
//      its rows preserving the original IDs.
//
// The "by slug" matching is what makes the post-nuke flow work: even
// though the fresh-bootstrap workspace has a new id, its slug matches
// (e.g. "uo-outlands") and gets cleared so the bundle's row with
// the original id can land without UNIQUE-slug collision.
//
// Implementation notes:
//
//   - Discovery + IntentMap is the authoritative table set. New
//     migrations that add workspace-scoped tables are auto-included
//     once their intent is declared.
//   - DELETE order is REVERSE FK dependency: children before parents
//     so FK constraints don't fire. resolveDeletionOrder uses the
//     same JoinPath introspection the dump uses.
//   - All inside the caller-supplied transaction so a failure rolls
//     back cleanly.

// ReplaceWorkspaceContents deletes every workspace-scoped row that
// either has the bundle workspace's id OR shares its slug. After
// this returns, RestoreDumpTx can INSERT the bundle's rows preserving
// the original IDs without UNIQUE / PK conflicts.
//
// Returns the count of rows deleted per table — useful for logging
// what the operator just wiped.
//
// bundleWorkspaceID and bundleWorkspaceSlug come from the bundle's
// dump (NOT from the target — the whole point is that they may
// disagree with whatever the target had under that slug).
func ReplaceWorkspaceContents(ctx context.Context, tx *sql.Tx, bundleWorkspaceID, bundleWorkspaceSlug string) (map[string]int, error) {
	return ReplaceWorkspaceContentsWithOptions(ctx, tx, bundleWorkspaceID, bundleWorkspaceSlug, ReplaceOptions{})
}

// ReplaceOptions are explicit acknowledgements a replacement may need.
type ReplaceOptions struct {
	// DiscardWorkbooks permits destroying target workbook history that may be
	// absent from the bundle. The zero value refuses (ErrWorkbookTargetReplacement).
	DiscardWorkbooks bool
	credentialHosts  map[string]string // approved hosts by incoming credential ID
}

// ReplaceWorkspaceContentsWithOptions is ReplaceWorkspaceContents with
// explicit acknowledgements. The result counts deleted rows by table.
func ReplaceWorkspaceContentsWithOptions(ctx context.Context, tx *sql.Tx, bundleWorkspaceID, bundleWorkspaceSlug string, opts ReplaceOptions) (map[string]int, error) {
	if bundleWorkspaceID == "" {
		return nil, fmt.Errorf("backup: ReplaceWorkspaceContents requires bundleWorkspaceID")
	}
	// Resolve the target's workspace id under the same SLUG as the
	// bundle. The slug is the durable user-visible identifier; if a
	// fresh bootstrap workspace exists under the same slug we need
	// to clear it under THAT id, not the bundle's id.
	if err := rejectRunAdmissionReplaceIn(ctx, tx, bundleWorkspaceID, bundleWorkspaceSlug); err != nil {
		return nil, err
	}
	targetIDs, err := resolveTargetWorkspaceIDs(ctx, tx, bundleWorkspaceID, bundleWorkspaceSlug)
	if err != nil {
		return nil, err
	}
	if len(targetIDs) == 0 {
		// No matching workspace on the target — nothing to wipe. This
		// is the "restore into completely fresh instance" path and
		// the bundle's INSERT can land with original IDs without
		// any pre-clear.
		return map[string]int{}, nil
	}

	if err := rejectPrivateArtifactTargetReplacement(ctx, tx, targetIDs); err != nil {
		return nil, err
	}
	workbooks, err := targetWorkbookPages(ctx, tx, targetIDs)
	if err != nil {
		return nil, err
	}
	if len(workbooks) > 0 && !opts.DiscardWorkbooks {
		return nil, workbookReplacementError(workbooks)
	}

	// Discover the FK-scoped table set and apply intent.
	scoped, err := discoverScopedTablesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := rejectRevokedTargetReplacement(ctx, tx, scoped, targetIDs, opts.credentialHosts); err != nil {
		return nil, err
	}
	include, _, err := CategoriseScopedTables(scoped, BackupTableIntent)
	if err != nil {
		return nil, err
	}
	// DELETE in FK-safe topological order: children before parents
	// so PK-cascade rules don't fire. Heuristic depth-sort was a
	// crutch — defer_foreign_keys hid the ordering bug. Real
	// topological sort means we can drop defer_foreign_keys later.
	order, err := resolveDeletionOrder(ctx, tx, include)
	if err != nil {
		return nil, err
	}

	deleted := map[string]int{}
	for _, st := range order {
		expr, args := st.WorkspaceScopeFilterIDs(targetIDs)
		query := fmt.Sprintf("DELETE FROM %s WHERE %s", quoteIdent(st.Name), expr)
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("backup: replace delete from %s: %w", st.Name, err)
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			deleted[st.Name] = int(n)
		}
	}

	// Finally, delete the workspace row itself. Done last because
	// every scoped table FKs into it (CASCADE or NO ACTION) and a
	// workspaces DELETE before children would violate FKs.
	//
	// Uses equalityOrIN (discovery.go) so the predicate stays
	// indexable on the single-id case and matches the pattern every
	// other DELETE in the loop above uses via WorkspaceScopeFilterIDs.
	// Inlining the placeholder build here drifted from that
	// canonical shape — CodeRabbit flagged the inconsistency as a
	// maintenance hazard.
	args := make([]any, len(targetIDs))
	for i, id := range targetIDs {
		args[i] = id
	}
	res, err := tx.ExecContext(ctx,
		"DELETE FROM workspaces WHERE "+equalityOrIN(quoteIdent("id"), len(targetIDs)),
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("backup: replace delete workspaces: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		deleted["workspaces"] = int(n)
	}
	return deleted, nil
}

// resolveTargetWorkspaceIDs returns the workspace IDs that
// ReplaceWorkspaceContents must clear. Matches:
//
//   - Direct ID match: target.workspaces.id = bundle.workspace_id
//     (re-restoring into the same instance)
//   - Slug match: target.workspaces.slug = bundle.workspace_slug
//     (post-nuke, fresh bootstrap took the same slug with a new id)
//
// Both lookups are deduplicated. An empty slug skips the slug
// branch (defensive — shouldn't happen for a real bundle but a
// custom-constructed dump might lack one).
//
// The two rules can land on two different workspaces: the bundle's
// workspace was renamed here and a new workspace then took its old name.
// Wiping both would delete a workspace nobody asked to replace, so when
// both are live the replace is refused, naming both. A deleted
// workspace on either side is what the replace brings back, and is wiped.
func resolveTargetWorkspaceIDs(ctx context.Context, tx *sql.Tx, bundleID, bundleSlug string) ([]string, error) {
	seen := map[string]bool{}
	out := []string{}

	// Branch 1: direct id match.
	var direct sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT id FROM workspaces WHERE id = ?`, bundleID).Scan(&direct); err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("backup: lookup target by id: %w", err)
	}
	if direct.Valid && direct.String != "" {
		seen[direct.String] = true
		out = append(out, direct.String)
	}

	// Branch 2: slug match (post-nuke DR scenario).
	var bySlug []string
	if bundleSlug != "" {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM workspaces WHERE slug = ?`, bundleSlug)
		if err != nil {
			return nil, fmt.Errorf("backup: lookup target by slug: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			bySlug = append(bySlug, id)
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		_ = rows.Close()
	}
	if direct.Valid && direct.String != "" {
		if err := refuseReplaceIDSlugSplit(ctx, tx, direct.String, bundleSlug, bySlug); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// refuseReplaceIDSlugSplit refuses a replace whose id match is a workspace
// that no longer carries the bundle's name while that name belongs to a
// different live workspace. With workspaces.slug UNIQUE, an id match that
// still carries the name is the only workspace the name can match.
func refuseReplaceIDSlugSplit(ctx context.Context, tx *sql.Tx, idMatch, bundleSlug string, slugMatches []string) error {
	if bundleSlug == "" {
		return nil
	}
	var other string
	for _, id := range slugMatches {
		if id != idMatch {
			other = id
			break
		}
	}
	if other == "" {
		return nil
	}
	byID, err := replaceMatchTx(ctx, tx, idMatch)
	if err != nil {
		return err
	}
	if byID.Slug == bundleSlug {
		return nil
	}
	bySlug, err := replaceMatchTx(ctx, tx, other)
	if err != nil {
		return err
	}
	return refuseAmbiguousReplace(bundleSlug, &byID, &bySlug)
}

func replaceMatchTx(ctx context.Context, tx *sql.Tx, id string) (replaceMatch, error) {
	m := replaceMatch{ID: id}
	hasDeleted, err := tableHasColumn(ctx, tx, "workspaces", "deleted_at")
	if err != nil {
		return m, err
	}
	q := `SELECT COALESCE(slug, ''), 0 FROM workspaces WHERE id = ?`
	if hasDeleted {
		q = `SELECT COALESCE(slug, ''), deleted_at IS NOT NULL FROM workspaces WHERE id = ?`
	}
	if err := tx.QueryRowContext(ctx, q, id).Scan(&m.Slug, &m.Deleted); err != nil {
		return m, fmt.Errorf("backup: look up workspace %s for --replace: %w", id, err)
	}
	return m, nil
}

// discoverScopedTablesTx is the tx-bound twin of DiscoverScopedTables.
// Used inside RestoreDumpTx so the discovery sees the same schema
// the impending INSERTs will see (matters for in-flight migrations).
//
// It is a thin alias rather than a copy on purpose: this is the call
// that decides which rows a `--replace` restore DELETES, and while it
// was a copy it silently missed every fix the exported walk received.
func discoverScopedTablesTx(ctx context.Context, tx *sql.Tx) ([]ScopedTable, error) {
	return discoverScopedTables(ctx, tx)
}

// resolveDeletionOrder returns the input tables in a topological
// order suitable for DELETE: every child appears BEFORE every table
// it FKs into. Implemented as Kahn's algorithm against the FK edges
// of the supplied tables (probed via PRAGMA on tx so a schema-skewed
// target gets the order it actually has).
//
// Ordering matters even with defer_foreign_keys=ON for two reasons:
//
//  1. CASCADE DELETE rules fire IMMEDIATELY regardless of
//     defer_foreign_keys (per SQLite docs). A parent DELETE before
//     children cascades through the whole subtree, often beyond what
//     the bundle declared — we want explicit, bounded deletes.
//  2. RESTRICT/NO ACTION constraints still fail mid-statement even
//     under deferred mode if the violating row exists at statement
//     end. Children-first ordering avoids that.
//
// Cycles in the FK graph are tolerated: any unordered tables get
// appended at the end (the assertNoFKViolations check after INSERT
// will catch any actual issue), with a warning in the error path
// caller can choose to surface.
func resolveDeletionOrder(ctx context.Context, tx *sql.Tx, in []ScopedTable) ([]ScopedTable, error) {
	if len(in) == 0 {
		return in, nil
	}
	inSet := make(map[string]ScopedTable, len(in))
	for _, st := range in {
		inSet[st.Name] = st
	}
	// inDegree[T] = number of tables IN in-set that FK TO T (i.e. T
	// is a PARENT of those tables, so T must be deleted LAST among
	// them). parents[T] = set of in-set tables T FKs to (T is their
	// child).
	//
	// Delete-safe ordering: tables with zero in-degree are "leaves"
	// (nothing in the set points to them) → safe to delete first.
	// Emitting one of those then decrements the in-degree of every
	// table IT points to (its parents) — once any parent's in-degree
	// hits zero, it joins the queue.
	//
	// A previous version of this function used outDegree and emitted
	// parents-first; that was INSERT order, not DELETE order, and was
	// only masked by defer_foreign_keys + CASCADE rules. Local unit
	// test TestResolveDeletionOrder_TopologicalOnFKEdges caught it.
	inDegree := make(map[string]int, len(in))
	parents := make(map[string][]string, len(in))
	for _, st := range in {
		edges, err := tableFKEdges(ctx, tx, st.Name)
		if err != nil {
			// Table missing on target / introspection failed —
			// treat as zero in-degree; the DELETE itself will
			// either no-op or surface the real error.
			continue
		}
		for _, e := range edges {
			if _, ok := inSet[e.ToTable]; !ok {
				continue
			}
			if e.ToTable == st.Name {
				continue // self-FK; ignore for ordering
			}
			inDegree[e.ToTable]++
			parents[st.Name] = append(parents[st.Name], e.ToTable)
		}
	}

	// Queue = tables with no incoming edges from the in-set (nothing
	// we still need to delete points to them → safe to delete first).
	// Sort for determinism.
	var queue []string
	for _, st := range in {
		if inDegree[st.Name] == 0 {
			queue = append(queue, st.Name)
		}
	}
	sort.Strings(queue)

	out := make([]ScopedTable, 0, len(in))
	seen := make(map[string]bool, len(in))
	for len(queue) > 0 {
		head := queue[0]
		queue = queue[1:]
		if seen[head] {
			continue
		}
		seen[head] = true
		out = append(out, inSet[head])
		// Now that head is deleted, every PARENT of head has one
		// fewer in-bound reference. Drop their in-degree.
		nextBatch := parents[head]
		sort.Strings(nextBatch)
		for _, parent := range nextBatch {
			inDegree[parent]--
			if inDegree[parent] <= 0 && !seen[parent] {
				queue = append(queue, parent)
			}
		}
	}

	// Any unvisited table indicates a cycle. Append in name order so
	// the result is still deterministic; defer_foreign_keys covers
	// the remaining safety.
	if len(out) < len(in) {
		var leftover []string
		for _, st := range in {
			if !seen[st.Name] {
				leftover = append(leftover, st.Name)
			}
		}
		sort.Strings(leftover)
		for _, name := range leftover {
			out = append(out, inSet[name])
		}
	}
	return out, nil
}
