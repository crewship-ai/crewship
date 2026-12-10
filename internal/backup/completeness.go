package backup

// Completeness checking (#2009).
//
// Verify (runner.go) streams payload.age through HashingReader and compares
// the digest against manifest.Checksums.PayloadSHA256. That answers "are
// these the bytes we wrote" — integrity — and it is a good answer, but it is
// not "does this bundle contain what it claims to contain" — completeness.
// A bundle that dumped zero rows for a table because a scoping filter
// picked a nullable column that happened to be NULL everywhere reports
// ✓ VALID, because nothing about the checksum path even looks at row
// counts.
//
// This file gives Verify (and RestoreBackup's dump-extraction step, which
// gets it for free once the payload is decrypted) something to compare
// against: Manifest.Contents.TableRowCounts, recorded at create time. See
// that field's doc comment for exactly what this guarantees and — just as
// important — what it does not: a create-time scoping bug that undercounts
// still undercounts identically in both the payload and the recorded
// count, so this is "the bundle is intact", not "the bundle is everything".

import (
	"archive/tar"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

// TableRowCountMismatch is one table whose payload row count disagrees with
// what the manifest recorded at create time.
type TableRowCountMismatch struct {
	Table    string `json:"table"`
	Recorded int    `json:"recorded"`
	Actual   int    `json:"actual"`
}

// compareRowCounts reports every table in recorded whose count in actual
// differs. Only tables the manifest actually recorded are compared — a
// table present in actual but absent from recorded is not a completeness
// gap by this definition, since there is nothing to check it against
// (typically an older/partial manifest, or a bundle section this function's
// caller was not asked to reconcile).
//
// Deterministic order (sorted table name) so two comparisons of the same
// pair of maps produce an identical report — the same reasoning
// tallyDroppedColumns documents for its own ordering.
func compareRowCounts(recorded, actual map[string]int) []TableRowCountMismatch {
	if len(recorded) == 0 {
		return nil
	}
	tables := make([]string, 0, len(recorded))
	for t := range recorded {
		tables = append(tables, t)
	}
	sortStrings(tables)
	var out []TableRowCountMismatch
	for _, t := range tables {
		want := recorded[t]
		got := actual[t] // 0 when the table is absent from actual entirely
		if got != want {
			out = append(out, TableRowCountMismatch{Table: t, Recorded: want, Actual: got})
		}
	}
	return out
}

// expectedInsertCounts adapts manifest.Contents.TableRowCounts for the
// "rows inserted" comparison (see RestoreResult.RowsInsertedShortfalls's
// doc comment). Unlike the payload comparison — which asks whether the
// bundle IS what its manifest says — this one asks whether the insert
// pass actually landed what the payload carries, and two tables are
// designed to legitimately land fewer rows than the bundle carries, for
// reasons that have nothing to do with a problem on THIS restore:
//
//   - skills: nonRemappablePKTables keeps its rows' IDs stable across a
//     restore because skills.name/.slug are UNIQUE, and every instance
//     seeds the bundled skills (SeedBundledSkills) with those same
//     stable IDs on every boot, before any restore runs. A bundled
//     skill's row already exists on the target with the same ID before
//     the INSERT ever executes, so INSERT OR IGNORE no-ops by design —
//     on every restore that carries a bundled skill, which is all of
//     them. Excluded from the comparison outright, not floored to what
//     landed: a genuinely new (non-bundled) skill failing to land needs
//     a different diagnosis than "PK collision", and this aggregate
//     count can't tell the two apart on its own.
//   - users: reconciledUsers is exactly how many bundle user rows
//     ReconcileUsersByEmail rewrote onto a matching target id (by email)
//     before the insert pass — each of those now deliberately no-ops
//     against the row it was aligned to, a merge rather than a
//     collision. Subtracted from the recorded count (floored at 0) so
//     any OTHER users shortfall — one reconciliation didn't already
//     explain — still surfaces.
//   - issue_counters: issueCountersCollapsed (RestoreStats.
//     IssueCountersRowsCollapsed) is exactly how many pre-#1797 bundle
//     rows migrateIssueCounterRows folded into another row rather than
//     inserting standalone, because their crews shared an effective
//     (workspace, prefix) — a merge, not a loss (#2255). Subtracted from
//     the recorded count the same way reconciledUsers is: floored at 0,
//     not excluded outright, so a genuine issue_counters shortfall (an
//     unresolvable crew, a real PK collision) still surfaces.
func expectedInsertCounts(recorded map[string]int, reconciledUsers, issueCountersCollapsed int) map[string]int {
	return expectedInsertCountsKeeping(recorded, reconciledUsers, issueCountersCollapsed, nil)
}

// expectedInsertCountsKeeping is expectedInsertCounts that also discounts
// the bundle rows a restore deliberately did not land because the target
// holds a deleted (revoked) row with the same id (RestoreStats.
// RevokedRowsKept). Each of those is reported on its own, as a kept
// revocation; counting it a second time as an inserted shortfall would make
// every plain restore over a workspace with a deleted webhook or credential
// read as partial. Floored at 0 per table like the other discounts, so a
// shortfall the kept revocations do not explain still surfaces.
func expectedInsertCountsKeeping(recorded map[string]int, reconciledUsers, issueCountersCollapsed int, revokedKept map[string]int) map[string]int {
	if len(recorded) == 0 {
		return recorded
	}
	adjusted := make(map[string]int, len(recorded))
	for table, n := range recorded {
		if kept := revokedKept[table]; kept > 0 {
			n -= kept
			if n < 0 {
				n = 0
			}
		}
		switch table {
		case "skills":
			continue
		case "users":
			n -= reconciledUsers
			if n < 0 {
				n = 0
			}
		case "issue_counters":
			n -= issueCountersCollapsed
			if n < 0 {
				n = 0
			}
		}
		adjusted[table] = n
	}
	return adjusted
}

// scanDumpFromTarEntry reads r as a zstd-compressed tar (the shape of an
// unencrypted payload) looking only for db/dump.json, ignoring every other
// entry. Returns (nil, nil) when the archive has no db/dump.json entry at
// all — an instance-scope-only bundle, or a files-only resume payload, both
// of which legitimately carry no DB section.
//
// Deliberately lighter than ExtractPayload: that helper writes every
// section (workspace/, volumes/, memory/, system/) to temp files because
// restore needs to hand them to Docker afterward. Verify needs none of
// that — only the few KB of db/dump.json — so this reads the tar directly
// without touching disk.
//
// r must be read to completion by the CALLER after this returns, even on
// the (nil, nil) "not found" path: this function stops as soon as it has
// what it needs (or hits real EOF), and does not itself guarantee every
// byte of r was consumed — see Verify's drain step for why that matters
// when r sits underneath a running checksum.
func scanDumpFromTarEntry(r io.Reader, contexts ...context.Context) (*DBDump, error) {
	tr, err := NewTarZstReader(r, contexts...)
	if err != nil {
		// Not a readable zstd stream at all — most likely an encrypted
		// payload handed in by a caller that should have checked
		// Encryption.Enabled first. Not found, not a hard error: callers
		// that want a hard failure here already control when this is
		// invoked.
		if resourceFailure(err) {
			return nil, err
		}
		return nil, nil //nolint:nilerr // caller decides whether "not found" matters
	}
	defer func() { _ = tr.Close() }()
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("backup: scan payload for completeness: %w", err)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if name != "db/dump.json" || hdr.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(RestoreBufferedReader(tr.restoreContext(), tr), maxBackupDBDumpBytes))
		if err != nil {
			return nil, fmt.Errorf("backup: read db/dump.json from payload: %w", err)
		}
		return UnmarshalDump(data)
	}
}

// warnRowCountMismatches emits the operator-facing note for a non-empty
// []TableRowCountMismatch, shared by every caller of compareRowCounts
// (restore's payload check and its post-insert shortfall check) so the same
// shape of report reads the same way everywhere it appears. what names
// which comparison this is ("payload row counts", "rows inserted") since
// the two mean different things — see PayloadRowCountMismatches's and
// RowsInsertedShortfalls's doc comments on RestoreResult, and see
// rowCountVerdict for how the closing sentence follows what.
//
// Each table's detail names which direction it went (Actual can be either
// side of Recorded: a table can legitimately land MORE rows than recorded,
// not just fewer — a forked restore's own journal re-sign notice or
// restoring-admin membership row, for instance) so the report never claims
// a shortfall for a table that actually came up with extra rows.
func warnRowCountMismatches(logger func(string), what string, mismatches []TableRowCountMismatch) {
	if len(mismatches) == 0 || logger == nil {
		return
	}
	details := make([]string, 0, len(mismatches))
	for _, m := range mismatches {
		word, delta := "fewer", m.Recorded-m.Actual
		if m.Actual > m.Recorded {
			word, delta = "more", m.Actual-m.Recorded
		}
		details = append(details, fmt.Sprintf("%s (recorded %d, actual %d — %d %s)", m.Table, m.Recorded, m.Actual, delta, word))
	}
	logger(fmt.Sprintf(
		"WARNING: %s do not match what the manifest recorded for %d table(s): %s. %s",
		what, len(mismatches), strings.Join(details, "; "), rowCountVerdict(what)))
}

// rowCountVerdict picks the operator-facing conclusion for a row-count
// mismatch, keyed on what — warnRowCountMismatches' two callers mean
// different things by "mismatch":
//
//   - "payload row counts" compares the decrypted payload against its OWN
//     manifest (RestoreResult.PayloadRowCountMismatches): a divergence
//     here means the bundle itself is not what it claims to be.
//   - "rows inserted" compares what actually landed on the TARGET against
//     the manifest (RestoreResult.RowsInsertedShortfalls): its own doc
//     comment says this is about the target, not the bundle — a schema-
//     skew column drop, a PK collision, or a row the restore itself added
//     (a forked restore's journal re-sign notice, a restoring-admin
//     membership row) can all produce a divergence here with the bundle
//     entirely intact. Asserting "this bundle is suspect" for that case is
//     the exact defect this function exists to avoid repeating.
func rowCountVerdict(what string) string {
	switch what {
	case "payload row counts":
		return "This bundle's payload does not match its own manifest — treat it as suspect before relying on it for disaster recovery."
	case "rows inserted":
		return "This is about what landed on the TARGET, not a problem with the bundle: check ColumnsDropped and the tables above for a schema-skew cause, a primary-key collision, or — on a forked restore — a row the restore added on its own, before treating anything here as suspect."
	default:
		return "Investigate before relying on this bundle for disaster recovery."
	}
}

// completenessSkipReason explains why Verify could not check completeness,
// given what it found (or didn't). Exactly one of encrypted / dumpFound /
// hasCounts should drive the branch taken; see Verify's call site for how
// they're derived.
func completenessSkipReason(encrypted bool, dumpFound bool, hasRecordedCounts bool) string {
	switch {
	case encrypted:
		return "bundle is encrypted; verify does not decrypt the payload, so row counts cannot be inspected — run `crewship backup restore <file> --dry-run` with the passphrase for a completeness check"
	case !dumpFound:
		return "bundle payload carries no db/dump.json section to check (or its db section could not be parsed)"
	case !hasRecordedCounts:
		return "bundle predates row-count recording (#2009); no baseline to compare the payload against"
	default:
		return ""
	}
}

// Memory gaps recorded by older releases.
//
// Releases up to and including rc.4 counted every memory_versions digest
// without a version-store object as a memory_blob_missing gap, persona
// history rows included. The persona editor never writes such an object, so
// every bundle of a workspace with an edited persona recorded a gap that is
// not one. Create no longer records them (personaOnlyMemoryVersionShas,
// checkStagedMemoryBlobs). Restore, recover and drill recount the gap from
// what the bundle actually carries, by the rule create applies today, and
// never report more than that recount: a bundle written today keeps its
// count, an older one loses only the persona part.

// memoryBlobGapDetail is the Detail of a memory_blob_missing item.
func memoryBlobGapDetail(n int) string {
	return fmt.Sprintf("%d memory version(s) had no content file in the version store; their history rows are in the bundle without content", n)
}

// hasMemoryBlobGap reports whether items record any memory_blob_missing gap.
func hasMemoryBlobGap(items []IncompleteItem) bool {
	for _, it := range items {
		if it.Kind == IncompleteMemoryBlobMissing && it.Count > 0 {
			return true
		}
	}
	return false
}

// capMemoryBlobGaps lowers every memory_blob_missing item to the recount
// limit gives for its workspace, dropping an item that falls to zero. limit
// reporting false leaves the item as recorded. It returns the new list and
// how many recorded gaps were persona history references, not lost content.
func capMemoryBlobGaps(items []IncompleteItem, limit func(workspace string) (int, bool)) ([]IncompleteItem, int) {
	out := make([]IncompleteItem, 0, len(items))
	removed := 0
	for _, it := range items {
		if it.Kind != IncompleteMemoryBlobMissing {
			out = append(out, it)
			continue
		}
		capN, ok := limit(it.Workspace)
		if !ok || it.Count <= capN {
			out = append(out, it)
			continue
		}
		if capN < 0 {
			capN = 0
		}
		removed += it.Count - capN
		if capN == 0 {
			continue
		}
		it.Count = capN
		it.Detail = memoryBlobGapDetail(capN)
		out = append(out, it)
	}
	return out, removed
}

// personaReferenceNote is the note a restore or recover adds when it dropped
// gaps an older release recorded for persona history.
func personaReferenceNote(n int) string {
	return fmt.Sprintf("the bundle recorded %d memory version(s) without content that are persona history references: the persona editor never stores a copy of earlier PERSONA.md versions, so they are not counted as missing", n)
}

// recountDumpMemoryBlobGaps counts the memory versions of a workspace
// bundle's dump that have no content in the bundle, by the rule
// WriteMemoryBlobsSection applies: a malformed digest is missing, a carried
// one is not, and a digest only persona rows use is a reference. ok is false
// when the dump has no memory_versions table, so there is nothing to recount.
func recountDumpMemoryBlobGaps(dump *DBDump, carried map[string]bool) (missing int, ok bool) {
	if dump == nil {
		return 0, false
	}
	if _, has := dump.Tables["memory_versions"]; !has {
		return 0, false
	}
	personaOnly := personaOnlyMemoryVersionShas(dump)
	for _, sha := range distinctMemoryVersionShas(dump) {
		switch {
		case !validSha256Hex(sha):
			missing++
		case carried[sha]:
		case personaOnly[sha]:
		default:
			missing++
		}
	}
	return missing, true
}

// carriedMemoryBlobs lists the digests the payload's memory-blobs section
// holds.
func carriedMemoryBlobs(ctx context.Context, payload *ExtractedPayload) (map[string]bool, error) {
	out := map[string]bool{}
	if payload == nil {
		return out, nil
	}
	r, ok, err := payload.OpenMemoryBlobs(ctx)
	if err != nil || !ok {
		return out, err
	}
	defer func() { _ = r.Close() }()
	tr := newRestoreTarReader(ctx, r)
	defer tr.Close()
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("backup: list memory blob section: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if sha := path.Base(hdr.Name); validSha256Hex(sha) {
			out[sha] = true
		}
	}
}

// reconcileDumpMemoryGaps applies the recount to the gaps a workspace or
// crew bundle's manifest recorded. Nothing is read when the manifest records
// no memory gap or the dump has no persona-only digest.
func reconcileDumpMemoryGaps(ctx context.Context, items []IncompleteItem, payload *ExtractedPayload) ([]IncompleteItem, int, error) {
	if payload == nil || !hasMemoryBlobGap(items) || len(personaOnlyMemoryVersionShas(payload.DBDump)) == 0 {
		return items, 0, nil
	}
	carried, err := carriedMemoryBlobs(ctx, payload)
	if err != nil {
		return nil, 0, err
	}
	missing, ok := recountDumpMemoryBlobGaps(payload.DBDump, carried)
	if !ok {
		return items, 0, nil
	}
	out, removed := capMemoryBlobGaps(items, func(string) (int, bool) { return missing, true })
	return out, removed, nil
}

// recountDatabaseMemoryBlobGaps counts, per workspace, the memory versions of
// a recovered instance database that have no content, by the rule
// checkStagedMemoryBlobs applies at create: hasObject decides what the
// recovered version store holds, and a digest only persona rows use is a
// reference. A missing digest is counted under every workspace that uses it,
// so the count is never below what create attributed to one of them. ok is
// false when the schema has no memory_versions tiers to judge by.
func recountDatabaseMemoryBlobGaps(ctx context.Context, db *sql.DB, hasObject func(sha string) bool) (map[string]int, bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT COALESCE(workspace_id,''), sha256, MIN(COALESCE(tier,'') = 'persona')
		FROM memory_versions WHERE sha256 IS NOT NULL AND sha256 != '' GROUP BY COALESCE(workspace_id,''), sha256`)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column") {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("backup: recount memory versions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	persona := map[string]bool{}
	users := map[string][]string{}
	var order []string
	for rows.Next() {
		var ws, sha string
		var personaRow bool
		if err := rows.Scan(&ws, &sha, &personaRow); err != nil {
			return nil, false, err
		}
		p, seen := persona[sha]
		if !seen {
			p = true
			order = append(order, sha)
		}
		// Persona-only across every workspace that uses the digest.
		persona[sha] = p && personaRow
		users[sha] = append(users[sha], ws)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	missing := map[string]int{}
	for _, sha := range order {
		valid := validSha256Hex(sha)
		if valid && (hasObject(sha) || persona[sha]) {
			continue
		}
		for _, ws := range users[sha] {
			missing[ws]++
		}
	}
	return missing, true, nil
}
