package backup

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/crewship-ai/crewship/internal/emailidentity"
)

// reconcile.go — pre-INSERT alignment of bundle identities with
// target identities when a UNIQUE-constrained column would otherwise
// collide.
//
// The canonical case: `users.email` is UNIQUE. If the bundle carries
// `u_admin_old (admin@e2e.test)` and the target already has
// `u_admin_new (admin@e2e.test)`, naive INSERT OR IGNORE drops the
// bundle row on the UNIQUE collision — leaving the bundle's
// `crew_members.user_id = u_admin_old` pointing at a row that does
// not (and will never) exist on the target. Restore aborts on the
// deferred FK check.
//
// ReconcileUsersByEmail solves this by:
//
//	1. Looking up each bundle user's email on the target.
//	2. When the target has the same email under a DIFFERENT id,
//	   record bundle_id → target_id and rewrite the bundle's user
//	   row to use target_id (so INSERT OR IGNORE no-ops cleanly).
//	3. Discover every FK column on every table that REFERENCES
//	   users.id, walk the dump, and rewrite each referenced bundle
//	   user_id to its mapped target_id.
//
// Runs INSIDE the restore transaction (via the PreInsert hook) so
// the email lookup sees the post-Replace target state.
//
// Runs unconditionally on every restore (--replace or not). The
// canonical "restore into a different instance" scenario benefits
// from the same alignment.

// ReconcileUsersByEmail rewrites bundle user IDs (and dependent FKs)
// to match any target user with the same email. Returns the
// bundle_id → target_id map for caller observability (logging,
// stats). A nil dump or absent users table is a no-op.
func ReconcileUsersByEmail(ctx context.Context, tx *sql.Tx, dump *DBDump) (map[string]string, error) {
	remap, _, err := reconcileUsersByEmail(ctx, tx, dump)
	return remap, err
}

// Count distinct existing accounts matched by email, including unchanged IDs.
// Only actual ID changes belong in the FK and transcript rewrite map.
func reconcileUsersByEmail(ctx context.Context, tx *sql.Tx, dump *DBDump) (map[string]string, int, error) {
	if dump == nil {
		return nil, 0, nil
	}
	users := dump.Tables["users"]
	if len(users) == 0 {
		return nil, 0, nil
	}
	exists, err := tableExistsTx(ctx, tx, "users")
	if err != nil {
		return nil, 0, fmt.Errorf("backup: probe users: %w", err)
	}
	if !exists {
		// Target lacks the users table (different schema variant).
		// Nothing to align against.
		return nil, 0, nil
	}

	remap := map[string]string{}
	matched := map[string]struct{}{}
	// claimedBy records which bundle account each target account was
	// matched to, so two bundle people never fold into one target account.
	type claim struct{ bundleID, email string }
	claimedBy := map[string]claim{}
	for _, u := range users {
		email, _ := u["email"].(string)
		bundleID, _ := u["id"].(string)
		if email == "" || bundleID == "" {
			continue
		}
		// The server's address rule (emailidentity.Lookup): the exact
		// spelling first, otherwise the one account that matches without
		// regard to ASCII case. Restoring "Alice@x" onto a target that
		// holds "alice@x" must remap to that account — inserting it would
		// violate idx_users_email_nocase, or, where the index is missing,
		// create a second account for the same address.
		targetID, res, err := emailidentity.LookupID(ctx, tx, email)
		if err != nil {
			return nil, 0, fmt.Errorf("backup: lookup target user by email: %w", err)
		}
		if res != emailidentity.Found {
			// Target has no user with this email — bundle row will
			// land cleanly with its original id. No remap needed. An
			// ambiguous address (older target accounts colliding by
			// case, so the index is missing) is not guessed at either.
			continue
		}
		// Two bundle accounts whose addresses differ only in case (the
		// source predates the case-insensitive index) can both resolve to
		// one target account. Merging two people into one account is not a
		// restore's decision: refuse and name both addresses.
		if prev, ok := claimedBy[targetID]; ok && prev.bundleID != bundleID {
			return nil, 0, fmt.Errorf("backup: bundle accounts %q and %q both match one existing account by email; merge or rename one of them in the source, then restore again", prev.email, email)
		}
		claimedBy[targetID] = claim{bundleID: bundleID, email: email}
		matched[targetID] = struct{}{}
		if targetID == bundleID {
			// Same id, same email — bundle and target already aligned
			// (e.g. restoring into the source instance). No-op.
			continue
		}
		// Different id, same email: the conflict scenario. Rewrite
		// the bundle's user row in-place so the upcoming INSERT OR
		// IGNORE sees a matching target id (no-ops correctly), and
		// record the remap for FK rewrites below.
		remap[bundleID] = targetID
		u["id"] = targetID
	}
	if len(remap) == 0 {
		return nil, len(matched), nil
	}

	// Find every FK column on every dumped table that REFERENCES
	// users.id, then rewrite. PRAGMA introspection inside the tx so
	// schema drift between source and target is handled: a column
	// the bundle has but the target dropped just won't appear in
	// foreign_key_list and gets left alone (the INSERT pass already
	// filters unknown columns via tableColumns).
	for table, rows := range dump.Tables {
		if len(rows) == 0 || table == "users" {
			continue
		}
		edges, err := tableFKEdges(ctx, tx, table)
		if err != nil {
			// Table doesn't exist on target — skip. Real driver
			// errors will surface on the INSERT pass.
			continue
		}
		var userColumns []string
		for _, e := range edges {
			if e.ToTable == "users" {
				userColumns = append(userColumns, e.FromColumn)
			}
		}
		// The retained privacy identity has no cascading user FK, but must
		// follow the same authenticated email reconciliation as chat custody.
		if table == "chats" {
			userColumns = append(userColumns, privateArtifactMarker)
		}
		// Also without a FK: an identity erasure finds a file's origin by this
		// id, and the row cannot be corrected once it is inserted.
		if table == "artifact_version_files" {
			userColumns = append(userColumns, "source_user_id")
		}
		if len(userColumns) == 0 {
			continue
		}
		for _, row := range rows {
			for _, col := range userColumns {
				oldVal, ok := row[col].(string)
				if !ok || oldVal == "" {
					continue
				}
				if newVal, hit := remap[oldVal]; hit {
					row[col] = newVal
				}
			}
		}
	}
	if err := canonicalizeDirectPairs(dump); err != nil {
		return nil, 0, err
	}
	if err := remapContinuationRequests(dump, map[string]map[string]string{"users": remap}); err != nil {
		return nil, 0, err
	}
	reconcileConversationInboxSources(dump)
	return remap, len(matched), nil
}
