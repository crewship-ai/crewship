package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The extracted entries contain the digest and length of the bytes actually
// written. A matching file inherited from the target is not bundle evidence.
//
// Superseded persona versions are kept as references without content (see
// rebaseForceMemoryVersionsCounted); every other row either names an
// evidenced object or fails the recovery.
func rebaseForceMemoryVersions(ctx context.Context, db *sql.DB, stageDir, finalMemory string, stores map[string]map[string]IndexEntry, verified map[string]int64) error {
	_, err := rebaseForceMemoryVersionsCounted(ctx, db, stageDir, finalMemory, stores, verified)
	return err
}

// rebaseForceMemoryVersionsCounted is rebaseForceMemoryVersions with the
// count of persona versions it kept without content, for a caller that
// reports them.
//
// The persona editor records one memory_versions row per save against the
// live PERSONA.md and writes no version-store object. Only the newest save
// can match the bundled file; every superseded save has no bytes anywhere.
// Such a row (tier 'persona', no object, bytes not in the bundled
// PERSONA.md) is kept unchanged as a reference without content rather
// than failing the whole recovery. Its payload_ref is not rewritten into
// the version store, where nothing would ever exist under it, and
// memory.ReadVersion refuses it unless the referenced file still hashes
// to the row's digest.
func rebaseForceMemoryVersionsCounted(ctx context.Context, db *sql.DB, stageDir, finalMemory string, stores map[string]map[string]IndexEntry, verified map[string]int64) (int, error) {
	rows, err := db.QueryContext(ctx, `SELECT workspace_id,tier,path,sha256,bytes,payload_ref=path,
		typeof(sha256)='text' AND typeof(bytes)='integer' FROM memory_versions`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	// Pre-v91 databases gain an empty table in the foreground migration.
	// A missing table at this point is a broken migrated schema.
	personas := map[string]string{}
	crewOwners := map[string]string{}
	personaShas := map[string]bool{}
	referenceOnly := map[string]bool{}
	for rows.Next() {
		var workspace, tier, sourcePath, sha string
		var size int64
		var personaRef, typed bool
		if err := rows.Scan(&workspace, &tier, &sourcePath, &sha, &size, &personaRef, &typed); err != nil {
			return 0, err
		}
		if !typed || !validSha256Hex(sha) || size < 0 {
			return 0, errors.New("invalid memory version digest or byte count")
		}
		if tier == memoryVersionTierPersona {
			personaShas[sha] = true
		}
		rel := "versions/" + sha[:2] + "/" + sha
		if entry, ok := stores[StoreMemory][rel]; ok {
			if entry.SHA256 != sha || entry.Size != size {
				return 0, fmt.Errorf("memory object %s differs from its digest or byte count", sha)
			}
			verified[sha] = size
			continue
		}
		if tier != memoryVersionTierPersona {
			return 0, fmt.Errorf("no verified memory object for %s", sha)
		}
		// Persona writers historically recorded the mutable PERSONA.md path.
		// Recover a version's bytes only when the bundled persona still has
		// them; otherwise the row stays a reference without content.
		// Only a row shaped like the persona editor's (payload_ref equal
		// to a PERSONA.md path) may stay a reference: any other
		// payload_ref without an object would keep a bundle-chosen file
		// path in SQLite.
		outputRel := legacyPersonaEntry(sourcePath, workspace)
		if !personaRef || outputRel == "" {
			return 0, fmt.Errorf("no verified memory object for %s", sha)
		}
		entry, ok := stores[StoreOutput][outputRel]
		if !ok || entry.SHA256 != sha || entry.Size != size {
			referenceOnly[sha] = true
			continue
		}
		verified[sha] = size
		if crewPath, crewScoped := strings.CutPrefix(outputRel, "crews/"); crewScoped {
			crew, _, _ := strings.Cut(crewPath, "/")
			if other, seen := crewOwners[crew]; seen && other != workspace {
				return 0, errors.New("inconsistent workspace for legacy persona")
			}
			crewOwners[crew] = workspace
		}
		personas[sha] = entry.Path
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	for crew, workspace := range crewOwners {
		var owner string
		if err := db.QueryRowContext(ctx, `SELECT workspace_id FROM crews WHERE id=?`, crew).Scan(&owner); err != nil {
			return 0, fmt.Errorf("verify legacy persona crew: %w", err)
		}
		if owner != workspace {
			return 0, errors.New("legacy persona belongs to a different workspace")
		}
	}
	for sha, rel := range personas {
		source, err := os.OpenInRoot(RecoveredStoreDir(stageDir, StoreOutput), filepath.FromSlash(rel))
		if err != nil {
			return 0, err
		}
		dst := filepath.Join(RecoveredStoreDir(stageDir, StoreMemory), "versions", sha[:2], sha)
		if err = refuseLinkedPath(stageDir, dst); err == nil {
			err = writeBlobDurable(ctx, dst, decodedRecoveryReader(ctx, source), sha)
		}
		source.Close()
		if err != nil {
			return 0, err
		}
	}
	// A digest another row evidenced has an object after all; only the
	// rest stay references without content.
	for sha := range referenceOnly {
		if _, ok := verified[sha]; ok {
			delete(referenceOnly, sha)
		}
	}
	// Every non-persona row and every persona row with a verified digest
	// now names an evidenced content-addressed object. Use the final
	// published root for references persisted in SQLite.
	var personaVerified []string
	for sha := range personaShas {
		if _, ok := verified[sha]; ok {
			personaVerified = append(personaVerified, sha)
		}
	}
	keep, err := json.Marshal(personaVerified)
	if err != nil {
		return 0, err
	}
	_, err = db.ExecContext(ctx, `UPDATE memory_versions SET payload_ref = ? || '/' || substr(sha256,1,2) || '/' || sha256
		WHERE tier IS NOT ? OR sha256 IN (SELECT value FROM json_each(?))`,
		filepath.Join(finalMemory, "versions"), memoryVersionTierPersona, string(keep))
	if err != nil {
		return 0, err
	}
	return len(referenceOnly), nil
}

func verifyForceMemoryVersions(ctx context.Context, db *sql.DB, stageDir, finalMemory string, verified map[string]int64) error {
	// Check the final staged files too, once per distinct object. The index
	// proves bundle provenance; the disk read proves what the published
	// reference will actually serve.
	if len(verified) > 0 {
		root, err := os.OpenRoot(RecoveredStoreDir(stageDir, StoreMemory))
		if err != nil {
			return err
		}
		defer root.Close()
		for sha, size := range verified {
			if err := verifyStagedMemoryObject(ctx, root, sha, size); err != nil {
				return err
			}
		}
	}
	refs, err := db.QueryContext(ctx, `SELECT DISTINCT sha256, bytes, payload_ref,
		typeof(sha256)='text' AND typeof(bytes)='integer' AND typeof(payload_ref)='text',
		COALESCE(tier = ?, 0) FROM memory_versions`, memoryVersionTierPersona)
	if err != nil {
		return err
	}
	defer refs.Close()
	// Keyed by digest: the persona flag is part of the DISTINCT row, so one
	// verified object can come back once per tier kind.
	referenced := map[string]bool{}
	for refs.Next() {
		var sha, ref string
		var size int64
		var typed, persona bool
		if err := refs.Scan(&sha, &size, &ref, &typed, &persona); err != nil {
			return err
		}
		n, ok := verified[sha]
		if persona && !ok && typed && validSha256Hex(sha) {
			// A superseded persona save kept as a reference without
			// content by rebaseForceMemoryVersions. Its payload_ref was
			// deliberately not pointed into the version store.
			continue
		}
		if !typed || !ok || n != size || ref != filepath.Join(finalMemory, "versions", sha[:2], sha) {
			return errors.New("unverified memory version reference after rewrite")
		}
		referenced[sha] = true
	}
	if err := refs.Err(); err != nil {
		return err
	}
	if len(referenced) != len(verified) {
		return errors.New("verified memory version reference missing after report insertion")
	}
	return nil
}

func verifyStagedMemoryObject(ctx context.Context, root *os.Root, sha string, size int64) error {
	f, err := root.Open(filepath.Join("versions", sha[:2], sha))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return fmt.Errorf("invalid staged memory object %s", sha)
	}
	h := sha256.New()
	n, err := io.Copy(h, &restoreReadGuard{ctx: ctx, r: f, b: readBudget(ctx), decoded: true})
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != sha {
		return fmt.Errorf("staged memory object %s differs from its digest or byte count", sha)
	}
	return nil
}

// Resolve only recorded persona layouts, using their suffix as a lookup in
// the extracted output index. The source host's absolute path is never opened.
func legacyPersonaEntry(path, workspace string) string {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(path), "/")
	n := len(parts)
	if n < 5 || parts[n-2] != ".memory" || parts[n-1] != "PERSONA.md" {
		return ""
	}
	if parts[n-5] == "crews" && parts[n-3] == "shared" {
		return strings.Join(parts[n-5:], "/")
	}
	if n >= 6 && parts[n-4] == "agents" && (parts[n-6] == "crews" || parts[n-6] == "solo" && parts[n-5] == workspace) {
		return strings.Join(parts[n-6:], "/")
	}
	return ""
}
