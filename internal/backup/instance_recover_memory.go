package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// keyDependentMigrations are the migrations that read the vault key from the
// process environment (v140 seals webhook secrets, v152 and v167 key the
// journal hash chain). All of them predate instance bundles (2026-09-30); no
// timestamped migration reads a key. Recover defers migrations only when one
// of these is pending and no key is available.
var keyDependentMigrations = []int{140, 152, 167}

// pendingKeyDependentMigrations lists the key-dependent migrations the
// applied ledger lacks.
func pendingKeyDependentMigrations(applied []int) []int {
	var out []int
	for _, v := range keyDependentMigrations {
		if !slices.Contains(applied, v) {
			out = append(out, v)
		}
	}
	return out
}

// personaReferenceSQL selects memory_versions rows shaped like the persona
// editor's: tier persona, payload_ref equal to the absolute path of a
// .memory/PERSONA.md. The editor never writes a version-store object for
// them (see isPersonaReferencePath and personaOnlyMemoryVersionShas).
const personaReferenceSQL = `tier IS 'persona' AND payload_ref = path AND path LIKE '/%/.memory/PERSONA.md'`

// rebaseMemoryVersions points every memory_versions row at the recovered
// version store, except a persona history row whose digest only persona rows
// use and for which the bundle carried no object: such a row is a reference
// to the live PERSONA.md and stays one, instead of naming a version-store
// file that never existed. It returns how many such digests were kept.
func rebaseMemoryVersions(ctx context.Context, db *sql.DB, dataDir, finalMemory string) (int, error) {
	rows, err := db.QueryContext(ctx, `SELECT sha256 FROM memory_versions
		WHERE length(sha256) = 64 GROUP BY sha256
		HAVING SUM(COALESCE(tier, '') != 'persona') = 0 AND SUM(`+personaReferenceSQL+`) > 0`)
	if err != nil {
		msg := strings.ToLower(err.Error())
		switch {
		case strings.Contains(msg, "no such table"):
			return 0, nil
		case strings.Contains(msg, "no such column"):
			// A schema without tiers has no persona rows.
			_, err = db.ExecContext(ctx, `UPDATE memory_versions SET payload_ref = ? || '/versions/' || substr(sha256, 1, 2) || '/' || sha256 WHERE length(sha256) = 64`, finalMemory)
			return 0, err
		}
		return 0, err
	}
	var keep []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if !validSha256Hex(sha) {
			continue
		}
		info, err := os.Lstat(filepath.Join(RecoveredStoreDir(dataDir, StoreMemory), "versions", sha[:2], sha))
		if err == nil && info.Mode().IsRegular() {
			continue // the bundle carried its content: rebase it like any other
		}
		keep = append(keep, sha)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	kept, err := json.Marshal(keep)
	if err != nil {
		return 0, err
	}
	if keep == nil {
		kept = []byte("[]")
	}
	if _, err := db.ExecContext(ctx, `UPDATE memory_versions SET payload_ref = ? || '/versions/' || substr(sha256, 1, 2) || '/' || sha256
		WHERE length(sha256) = 64 AND NOT (`+personaReferenceSQL+` AND sha256 IN (SELECT value FROM json_each(?)))`, finalMemory, string(kept)); err != nil {
		return 0, err
	}
	return len(keep), nil
}

// settleRecoveredMemoryIntents makes the memory mutation ledger's unsettled
// intents usable from the recovered storage root. Their canonical_path is
// absolute on the source; boot recovery resolves it under the configured
// storage root and refuses to start on a path outside it. A path whose tail
// names a file (or, for a file not yet written, a directory) in the recovered
// output store is rebased there; any other intent is settled as conflicted,
// which leaves the file untouched and makes the next write of that key
// conflict until someone imports it.
func settleRecoveredMemoryIntents(ctx context.Context, rep *RecoverReport, db *sql.DB, stagedOutput, finalOutput string) error {
	rows, err := db.QueryContext(ctx, `SELECT id, canonical_path FROM memory_mutations WHERE state IN ('intent','renamed')`)
	if err != nil {
		if msg := strings.ToLower(err.Error()); strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column") {
			return nil
		}
		return fmt.Errorf("backup: list pending memory mutations: %w", err)
	}
	type intent struct{ id, path string }
	var pending []intent
	for rows.Next() {
		var it intent
		if err := rows.Scan(&it.id, &it.path); err != nil {
			_ = rows.Close()
			return fmt.Errorf("backup: list pending memory mutations: %w", err)
		}
		pending = append(pending, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	rebased, conflicted := 0, 0
	now := tsformat.Format(time.Now())
	for _, it := range pending {
		if rel, err := filepath.Rel(finalOutput, it.path); err == nil && filepath.IsLocal(rel) {
			if recoveredMemoryTarget(stagedOutput, rel) {
				continue // already under the recovered storage root
			}
			// Same root, but the bundle has neither the file nor its
			// directory: boot recovery would refuse to start on it.
		} else if rel := recoveredOutputTail(stagedOutput, it.path); rel != "" {
			if _, err := db.ExecContext(ctx, `UPDATE memory_mutations SET canonical_path = ? WHERE id = ?`, filepath.Join(finalOutput, rel), it.id); err != nil {
				return fmt.Errorf("backup: rebase pending memory mutation: %w", err)
			}
			rebased++
			continue
		}
		if _, err := db.ExecContext(ctx, `UPDATE memory_mutations SET state = 'conflicted', confirmed_at = ? WHERE id = ?`, now, it.id); err != nil {
			return fmt.Errorf("backup: settle pending memory mutation: %w", err)
		}
		conflicted++
	}
	if rebased > 0 {
		rep.RuntimeReset = append(rep.RuntimeReset, fmt.Sprintf("pending memory writes moved to the recovered storage root (%d)", rebased))
	}
	if conflicted > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%d unfinished memory write(s) from the source name a file that cannot be placed in the recovered storage root for certain; they are recorded as conflicted, the file is left as the bundle had it, and the next write of each such memory file reports a conflict until it is imported", conflicted))
	}
	return nil
}

// recoveredOutputTail returns the path of the source file p relative to the
// recovered output store, or empty when it cannot be told for sure. Memory
// lives under crews/<crew>/agents/<slug>/.memory or crews/<crew>/shared/.memory,
// so the relative path starts at that crews element and keeps the crew and
// agent identity whole. It must name a regular file, or for a file not yet
// written its directory, in the recovered store; when more than one reading
// of p does, it is ambiguous and none is used.
func recoveredOutputTail(stagedOutput, p string) string {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(p), "/")
	found := ""
	for i := 1; i+3 < len(parts); i++ {
		if parts[i] != "crews" || parts[i+1] == "" || (parts[i+2] != "agents" && parts[i+2] != "shared") {
			continue
		}
		rel := filepath.FromSlash(strings.Join(parts[i:], "/"))
		if !filepath.IsLocal(rel) || !recoveredMemoryTarget(stagedOutput, rel) {
			continue
		}
		if found != "" {
			return ""
		}
		found = rel
	}
	return found
}

// recoveredMemoryTarget reports whether rel names a regular file, or a missing
// file in an existing directory, in the recovered output store.
func recoveredMemoryTarget(stagedOutput, rel string) bool {
	if info, err := os.Lstat(filepath.Join(stagedOutput, rel)); err == nil {
		return info.Mode().IsRegular()
	} else if !os.IsNotExist(err) {
		return false
	}
	info, err := os.Lstat(filepath.Join(stagedOutput, filepath.Dir(rel)))
	return err == nil && info.IsDir()
}
