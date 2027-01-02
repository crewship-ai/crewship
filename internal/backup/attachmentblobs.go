package backup

// Attachment-blob collection + restore.
//
// `attachments` rides every workspace bundle (intent.go), but the row is
// metadata only: the file it describes is a content-addressed blob on the
// host at <root>/attachments/<workspace_id>/<sha[:2]>/<sha> (internal/api
// attachmentBlobPath). Nothing collected those files, so every restore landed
// attachment rows whose download 404s — the same silent-loss shape
// memoryblobs.go fixed for memory versions, and fixed here the same way: a
// dedicated section in the SAME payload tar (inside the same encryption
// boundary), streamed file by file, extracted by ExtractPayload and written
// back to the local filesystem on restore.
//
// Two differences from memory blobs:
//
//   - The on-disk key includes the WORKSPACE id, and a forked restore
//     (--as-workspace / --as-crew) regenerates that id. Downloads resolve the
//     blob from (row.workspace_id, row.sha256), never from storage_key (see
//     remap_attachments_test.go), so restore writes each blob under the
//     workspace id the row carries AFTER RemapIDs — the target id.
//   - A blob missing at create time is recorded in the manifest
//     (Contents.AttachmentsMissing + an Incomplete item), not only logged.
//
// Format version: the section is additive. ExtractPayload's default branch
// discards unknown top-level entries, so an older reader restores a bundle
// carrying this section exactly as before (rows, no files — what it always
// did), and a newer reader restores an older bundle with nothing to land.
// Per format.go's policy additive sections do not bump FormatVersion.

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/safepath"
)

// attachmentBlobsSectionPrefix is the top-level payload-tar prefix. Entries
// are attachment-blobs/<sha[:2]>/<sha> — no workspace segment, because the
// destination workspace is decided at restore time from the rows.
const attachmentBlobsSectionPrefix = "attachment-blobs/"

// attachmentBlobsSinkKey is the ExtractPayload sink bucket name.
const attachmentBlobsSinkKey = "attachment-blobs"

// AttachmentBlobsResult reports what WriteAttachmentBlobsSection did.
type AttachmentBlobsResult struct {
	// Included is the number of distinct blobs written into the bundle.
	Included int
	// Missing carries every referenced sha256 whose blob was not collected.
	Missing []string
	// RootUnset is true when rows referenced blobs but no attachment root
	// was configured, so nothing could be collected at all.
	RootUnset bool
	// MissingIDs are the ids of the attachment rows whose file was not
	// collected, sorted. Ids only: a file name is the uploader's label and
	// can be private, so it never goes into a manifest.
	MissingIDs []string
}

// attachmentRefs returns, per distinct valid sha256 referenced by the dump's
// attachments and artifact_file_blobs rows, the workspace ids whose rows
// reference it — first-seen
// order for both. Rows with an invalid sha or an unsafe workspace component
// are reported in invalid (they can never resolve to a file).
func attachmentRefs(dump *DBDump) (order []string, byWorkspace map[string][]string, invalid []string) {
	byWorkspace = map[string][]string{}
	if dump == nil {
		return nil, byWorkspace, nil
	}
	seenPair := map[string]bool{}
	note := func(row map[string]any) {
		sha, _ := row["sha256"].(string)
		ws, _ := row["workspace_id"].(string)
		if !validSha256Hex(sha) {
			invalid = append(invalid, sha)
			return
		}
		if _, err := safepath.ValidateComponent(ws); err != nil || ws == "" {
			invalid = append(invalid, sha)
			return
		}
		if _, ok := byWorkspace[sha]; !ok {
			order = append(order, sha)
		}
		if !seenPair[ws+"/"+sha] {
			seenPair[ws+"/"+sha] = true
			byWorkspace[sha] = append(byWorkspace[sha], ws)
		}
	}
	for _, row := range dump.Tables["attachments"] {
		// An output chat attachment is not content-addressed: the bytes
		// ride in the crew's /output section at storage_key (#5588). A
		// blob-stored chat attachment rides here like any other owner.
		if !isChatAttachmentRow(row) {
			note(row)
		}
	}
	for _, row := range dump.Tables["artifact_file_blobs"] {
		note(row)
	}
	return order, byWorkspace, invalid
}

// attachmentOwnerChat is attachments.owner_type for a chat upload. A chat
// attachment uploaded before the blob store took over (attachments.storage =
// 'output') is the one kind that is NOT content-addressed: its bytes are in the
// agent's output tree at storage_key
// (<crew>/<agent>/attachments/<chat>/<id>/<file>), and they travel with the
// crew's /output section, never under attachments/<workspace>/<sha>. A chat
// attachment with storage = 'blob' is content-addressed like every other
// owner and travels in the attachment-blobs section. The readers in
// internal/api/attachments.go make the same split.
const attachmentOwnerChat = "chat"

// attachmentStorageBlob is attachments.storage for a chat attachment in the
// content-addressed tree.
const attachmentStorageBlob = "blob"

// isChatAttachmentRow reports whether a dumped row is a chat attachment whose
// bytes are in the output tree. A row without a storage value (a bundle
// written before the column existed) is one: that is what every chat row was.
func isChatAttachmentRow(row map[string]any) bool {
	owner, _ := row["owner_type"].(string)
	storage, _ := row["storage"].(string)
	return owner == attachmentOwnerChat && storage != attachmentStorageBlob
}

// outputChatAttachmentSQL is the SQL twin of isChatAttachmentRow, for the
// instance checks that read a database directly. hasStorage says whether the
// attachments table has the storage column; a database from before it has
// only output chat rows.
func outputChatAttachmentSQL(hasStorage bool) string {
	if !hasStorage {
		return "owner_type = '" + attachmentOwnerChat + "'"
	}
	return "(owner_type = '" + attachmentOwnerChat + "' AND storage <> '" + attachmentStorageBlob + "')"
}

// blobReferencesSQL selects every blob reference of an instance database as
// (attachment id, workspace, chat id, sha256, output key). Files attached to
// artifact versions have no attachment id, so a gap counts them unnamed.
// hasStorage and hasArtifactFiles describe the database being read, which may
// predate either.
func blobReferencesSQL(hasStorage, hasArtifactFiles bool) string {
	q := `SELECT COALESCE(id, '') AS id, workspace_id, COALESCE(chat_id, '') AS chat_id, sha256,
		CASE WHEN ` + outputChatAttachmentSQL(hasStorage) + ` THEN COALESCE(storage_key, '') ELSE '' END
		FROM attachments`
	if hasArtifactFiles {
		q += ` UNION ALL SELECT DISTINCT '', workspace_id, '', sha256, '' FROM artifact_file_blobs`
	}
	return q + ` ORDER BY workspace_id, id`
}

// hasArtifactFileBlobs reports whether db has files attached to artifact
// versions (migration 20261222020000).
func hasArtifactFileBlobs(ctx context.Context, db *sql.DB) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='artifact_file_blobs'`).Scan(&n)
	return n > 0, err
}

// attachmentsHaveStorageColumn reports whether db's attachments table has the
// storage column (migration 20261208160057).
func attachmentsHaveStorageColumn(ctx context.Context, db *sql.DB) (bool, error) {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('attachments') WHERE name = 'storage'`).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// validChatAttachmentKey reports whether a chat attachment's storage_key is
// a relative path that cannot leave the store it is resolved under: every
// slash separated component must be a plain path component.
func validChatAttachmentKey(key string) bool {
	if key == "" {
		return false
	}
	for _, c := range strings.Split(key, "/") {
		if _, err := safepath.ValidateComponent(c); err != nil {
			return false
		}
	}
	return true
}

// chatAttachmentKeyPath resolves a chat attachment's storage_key under the
// output store root, refusing any key validChatAttachmentKey rejects.
func chatAttachmentKeyPath(outputRoot, key string) (string, bool) {
	if outputRoot == "" || !validChatAttachmentKey(key) {
		return "", false
	}
	p, err := safepath.JoinUnder(outputRoot, strings.Split(key, "/")...)
	if err != nil {
		return "", false
	}
	return p, true
}

// crewOutputCaptured reports whether a crew's /output tree made it into the
// bundle: at least one file was copied and the section did not fail.
func crewOutputCaptured(c CrewCapture) bool {
	if c.OutputFiles == 0 {
		return false
	}
	for _, failed := range c.FailedSections {
		if strings.HasPrefix(failed, ContainerOutputPath+":") {
			return false
		}
	}
	return true
}

// chatAttachmentsNotCarried returns the sha256 of every chat attachment row
// whose crew (the first storage_key component) is not in outputCaptured, or
// whose key is unusable. Those bytes are not in a logical bundle.
func chatAttachmentsNotCarried(dump *DBDump, outputCaptured map[string]bool) []string {
	if dump == nil {
		return nil
	}
	// Distinct sha256 values, as Contents.AttachmentsMissing documents.
	var out []string
	seen := map[string]bool{}
	for _, row := range dump.Tables["attachments"] {
		if !isChatAttachmentRow(row) {
			continue
		}
		key := rowString(row, "storage_key")
		sha := rowString(row, "sha256")
		if seen[sha] {
			continue
		}
		if !validChatAttachmentKey(key) || !outputCaptured[strings.SplitN(key, "/", 2)[0]] {
			seen[sha] = true
			out = append(out, sha)
		}
	}
	return out
}

// WriteAttachmentBlobsSection copies every blob the dump's attachments rows
// reference into dst under attachment-blobs/<sha[:2]>/<sha>, streaming each
// file. root is the SOURCE instance's storage root. A referenced blob that is
// not on disk is not a create failure — the rows still ride — but it is
// returned in Missing so the caller records it in the manifest.
func WriteAttachmentBlobsSection(dst *TarZstWriter, root string, dump *DBDump, now time.Time) (*AttachmentBlobsResult, error) {
	res := &AttachmentBlobsResult{}
	order, byWorkspace, invalid := attachmentRefs(dump)
	res.Missing = append(res.Missing, invalid...)
	notFound := map[string]bool{}
	defer func() {
		res.MissingIDs = missingAttachmentRowIDs(dump, func(_, sha string) bool { return notFound[sha] })
	}()
	if len(order) == 0 {
		return res, nil
	}
	if root == "" {
		res.RootUnset = true
		res.Missing = append(res.Missing, order...)
		for _, sha := range order {
			notFound[sha] = true
		}
		return res, nil
	}
	for _, sha := range order {
		var found string
		var size int64
		for _, ws := range byWorkspace[sha] {
			p, err := safepath.JoinUnder(root, "attachments", ws, sha[:2], sha)
			if err != nil {
				continue
			}
			info, err := os.Stat(p)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return res, fmt.Errorf("backup: stat attachment blob %s: %w", sha, err)
			}
			if info.IsDir() {
				continue
			}
			found, size = p, info.Size()
			break
		}
		if found == "" {
			res.Missing = append(res.Missing, sha)
			notFound[sha] = true
			continue
		}
		if err := writeAttachmentBlobEntry(dst, found, sha, size, now); err != nil {
			return res, err
		}
		res.Included++
	}
	return res, nil
}

func writeAttachmentBlobEntry(dst *TarZstWriter, blobPath, sha string, size int64, now time.Time) error {
	f, err := os.Open(blobPath)
	if err != nil {
		return fmt.Errorf("backup: open attachment blob %s: %w", sha, err)
	}
	defer func() { _ = f.Close() }()
	if err := dst.WriteStream(attachmentBlobsSectionPrefix+sha[:2]+"/"+sha, 0o600, now, size, f); err != nil {
		return fmt.Errorf("backup: write attachment blob %s: %w", sha, err)
	}
	return nil
}

// attachmentIncomplete turns a create-time result into the manifest's
// Incomplete item (nil when nothing is missing).
func attachmentIncomplete(res *AttachmentBlobsResult, workspaceID string) *IncompleteItem {
	if res == nil || len(res.Missing) == 0 {
		return nil
	}
	detail := fmt.Sprintf("%d attached file(s) were not on disk when the backup ran; their rows are in the bundle and their downloads will fail after a restore", len(res.Missing))
	if res.RootUnset {
		detail = fmt.Sprintf("attachment storage was not configured for this backup, so none of the %d attached file(s) were collected", len(res.Missing))
	}
	detail += namedAttachmentIDs(res.MissingIDs)
	return &IncompleteItem{Kind: IncompleteAttachmentMissing, Detail: detail, Count: len(res.Missing), Workspace: workspaceID}
}

// AttachmentRestoreStats reports what RestoreAttachmentBlobs did, counted per
// (workspace, blob) destination.
type AttachmentRestoreStats struct {
	Restored       int
	AlreadyPresent int
	Missing        int
	Conflicts      int
	// RootUnset: the target has no attachment root, so nothing could land.
	RootUnset bool
	// MissingIDs are the ids (after any remap: the restored rows' ids) of
	// the attachment rows whose file did not land, sorted. Ids only, never
	// file names.
	MissingIDs []string

	// missing holds the (workspace, sha256) destinations counted in Missing.
	missing map[[2]string]bool
	// landed holds the (workspace, sha256) destinations whose file is in
	// place: written by this restore, or already there with the same bytes.
	landed [][2]string
}

// noteMissing counts one destination that did not get its file.
func (s *AttachmentRestoreStats) noteMissing(ws, sha string) {
	s.Missing++
	if s.missing == nil {
		s.missing = map[[2]string]bool{}
	}
	s.missing[[2]string{ws, sha}] = true
}

// Incomplete returns the restore-side gap items for these stats.
func (s AttachmentRestoreStats) Incomplete(workspaceID string) []IncompleteItem {
	var out []IncompleteItem
	if s.Missing > 0 {
		detail := fmt.Sprintf("%d attached file(s) are not in this bundle; their rows restored and their downloads will fail", s.Missing)
		if s.RootUnset {
			detail = fmt.Sprintf("this instance has no attachment storage configured, so %d attached file(s) were not written", s.Missing)
		}
		detail += namedAttachmentIDs(s.MissingIDs)
		out = append(out, IncompleteItem{Kind: IncompleteAttachmentMissing, Detail: detail, Count: s.Missing, Workspace: workspaceID})
	}
	if s.Conflicts > 0 {
		out = append(out, IncompleteItem{Kind: IncompleteAttachmentConflict,
			Detail: fmt.Sprintf("%d attached file(s) already existed on this instance with different content and were left as they were", s.Conflicts),
			Count:  s.Conflicts, Workspace: workspaceID})
	}
	return out
}

// RestoreAttachmentBlobs writes the blobs carried in payload's
// attachment-blobs section back under root/attachments/<ws>/<sha[:2]>/<sha>,
// for every (ws, sha) the dump's attachments rows name. dump must be the
// dump THIS restore lands, after RemapIDs, so ws is the target id.
//
// The write destination is derived from the dump, never from the archive
// entry's name (which is only a lookup key), and every written blob is
// verified against its sha256 before it is renamed into place. An existing
// file is never overwritten: identical bytes count as AlreadyPresent,
// different bytes as a Conflict. With dryRun nothing is written; the stats
// say what would happen.
func RestoreAttachmentBlobs(ctx context.Context, root string, payload *ExtractedPayload, dump *DBDump, dryRun bool) (AttachmentRestoreStats, error) {
	var st AttachmentRestoreStats
	order, byWorkspace, invalid := attachmentRefs(dump)
	st.Missing += len(invalid)
	if len(order) == 0 {
		st.MissingIDs = missingAttachmentRowIDs(dump, func(string, string) bool { return false })
		return st, nil
	}
	pending := make(map[string]pendingBlob, len(byWorkspace))
	for sha, wss := range byWorkspace {
		pending[sha] = pendingBlob{sha: sha, workspaces: wss}
	}
	if root == "" && !dryRun {
		st.RootUnset = true
	} else if err := walkAttachmentBlobs(ctx, root, payload, pending, dryRun, &st); err != nil {
		return st, err
	}
	// Whatever no bundle entry matched is missing.
	for _, pb := range pending {
		for _, ws := range pb.workspaces {
			st.noteMissing(ws, pb.sha)
		}
	}
	st.MissingIDs = missingAttachmentRowIDs(dump, func(ws, sha string) bool { return st.missing[[2]string{ws, sha}] })
	return st, nil
}

// verifyLanded checks that every file these stats count as in place still is.
// The error names the affected attachment rows by id, never by file name.
func (s AttachmentRestoreStats) verifyLanded(root string, dump *DBDump) error {
	gone := map[[2]string]bool{}
	for _, dst := range s.landed {
		p, err := safepath.JoinUnder(root, "attachments", dst[0], dst[1][:2], dst[1])
		if err != nil {
			return fmt.Errorf("backup: check restored attachment blob %s: %w", dst[1], err)
		}
		info, err := os.Stat(p)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("backup: check restored attachment blob %s: %w", dst[1], err)
		}
		if err != nil || !info.Mode().IsRegular() {
			gone[dst] = true
		}
	}
	if len(gone) == 0 {
		return nil
	}
	ids := missingAttachmentRowIDs(dump, func(ws, sha string) bool { return gone[[2]string{ws, sha}] })
	return fmt.Errorf("%w: %d file(s)%s", ErrRestoredFilesMissing, len(gone), namedAttachmentIDs(ids))
}

// pendingBlob is one blob the dump references. sha is the dump's own copy
// of the digest: the archive entry's name only finds the entry, it never
// reaches a path.
type pendingBlob struct {
	sha        string
	workspaces []string
}

// walkAttachmentBlobs streams the section, landing every entry pending names
// and removing it from pending.
func walkAttachmentBlobs(ctx context.Context, root string, payload *ExtractedPayload, pending map[string]pendingBlob, dryRun bool, st *AttachmentRestoreStats) error {
	if payload == nil {
		return nil
	}
	r, ok, err := payload.OpenAttachmentBlobs(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	defer func() { _ = r.Close() }()
	tr := newRestoreTarReader(ctx, r)
	defer tr.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("backup: read attachment blob section: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		// hdr.Name is archive-controlled and used only as a lookup key; the
		// destination comes from the dump's rows (see attachmentRefs).
		pb, known := pending[path.Base(hdr.Name)]
		if !known {
			continue
		}
		delete(pending, pb.sha)
		if err := restoreOneAttachmentBlob(ctx, root, pb.sha, pb.workspaces, tr, dryRun, st); err != nil {
			return err
		}
	}
}

// restoreOneAttachmentBlob lands one bundle entry at every destination that
// needs it. The first destination written streams from the archive; any
// further one is copied from that file (and verified again).
func restoreOneAttachmentBlob(ctx context.Context, root, sha string, wss []string, body io.Reader, dryRun bool, st *AttachmentRestoreStats) error {
	var written string
	for i, ws := range wss {
		var dst string
		if root != "" {
			p, err := safepath.JoinUnder(root, "attachments", ws, sha[:2], sha)
			if err != nil {
				st.noteMissing(ws, sha)
				continue
			}
			dst = p
			if same, exists, err := fileHasDigest(ctx, dst, sha); err != nil {
				return fmt.Errorf("backup: check existing attachment blob %s: %w", sha, err)
			} else if exists {
				if same {
					st.AlreadyPresent++
					st.landed = append(st.landed, [2]string{ws, sha})
				} else {
					st.Conflicts++
					slog.Warn("backup restore: attachment blob path already holds different content; left untouched", "sha256", sha, "workspace_id", ws)
				}
				continue
			}
		}
		if dryRun {
			st.Restored++
			continue
		}
		var src io.Reader = body
		var closeSrc func()
		if written != "" {
			f, err := os.Open(written)
			if err != nil {
				return fmt.Errorf("backup: reopen attachment blob %s: %w", sha, err)
			}
			src, closeSrc = f, func() { _ = f.Close() }
		}
		err := writeBlobDurable(ctx, dst, decodedRecoveryReader(ctx, src), sha)
		if closeSrc != nil {
			closeSrc()
		}
		if errors.Is(err, errBlobDigestMismatch) {
			// The bundle carried bytes that do not match the row's digest.
			// Refuse to plant them under a name that lies; report the file
			// as missing instead.
			slog.Warn("backup restore: attachment blob in bundle does not match its sha256; not restored", "sha256", sha)
			for _, rest := range wss[i:] {
				st.noteMissing(rest, sha)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("backup: restore attachment blob %s: %w", sha, err)
		}
		written = dst
		st.Restored++
		st.landed = append(st.landed, [2]string{ws, sha})
	}
	// An unread remainder of the entry is skipped by the next tr.Next().
	return nil
}

// fileHasDigest reports whether p exists and, if so, whether its content
// hashes to sha.
func fileHasDigest(ctx context.Context, p, sha string) (same, exists bool, err error) {
	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return false, false, nil
		}
		return false, false, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, true, err
	}
	if info.IsDir() {
		return false, true, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, &restoreReadGuard{ctx: ctx, r: f, b: readBudget(ctx), decoded: true}); err != nil {
		return false, true, err
	}
	return hex.EncodeToString(h.Sum(nil)) == sha, true, nil
}
