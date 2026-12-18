package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

var errChatDocumentBinding = errors.New("backup: inconsistent chat attachment document")

// A missing latest version would silently change downloads back to the upload.
func chatDocumentVersions(d *DBDump) map[string]map[string]any {
	latest := map[string]int64{}
	for _, h := range d.Tables["artifact_version_heads"] {
		if n, err := rowInt64(h, "latest_version"); err == nil && n > 0 {
			latest[rowString(h, "page_id")] = n
		}
	}
	versions := map[string]map[string]any{}
	for _, v := range d.Tables["artifact_versions"] {
		page := rowString(v, "page_id")
		if n, err := rowInt64(v, "version"); err == nil && n > 0 && n == latest[page] {
			versions[page] = v
		}
	}
	return versions
}

// A ready binding changes which bytes a chat download returns. Validate the
// complete source graph before a fork can rewrite any of its identifiers.
func validateChatDocuments(d *DBDump) error {
	if d == nil || len(d.Tables["chat_attachment_documents"]) == 0 {
		return nil
	}
	index := func(table, key string) map[string]map[string]any {
		rows := make(map[string]map[string]any)
		for _, row := range d.Tables[table] {
			rows[rowString(row, key)] = row
		}
		return rows
	}
	chats, files, pages := index("chats", "id"), index("attachments", "id"), index("pages", "id")
	profiles, heads := index("craft_native_documents", "page_id"), index("artifact_version_heads", "page_id")
	versions := chatDocumentVersions(d)
	type blobKey struct{ page, hash string }
	blobs := map[blobKey]map[string]any{}
	for _, b := range d.Tables["artifact_version_blobs"] {
		blobs[blobKey{rowString(b, "page_id"), rowString(b, "hash")}] = b
	}
	seenFiles, seenPages := map[string]bool{}, map[string]bool{}
	for _, doc := range d.Tables["chat_attachment_documents"] {
		ws, chat, file, page := rowString(doc, "workspace_id"), rowString(doc, "chat_id"), rowString(doc, "attachment_id"), rowString(doc, "page_id")
		owner, app, digest := rowString(doc, "created_by"), rowString(doc, "application"), rowString(doc, "source_sha256")
		if ws == "" || chat == "" || file == "" || page == "" || owner == "" || seenFiles[file] || seenPages[page] || rowString(doc, "state") != "ready" {
			return errChatDocumentBinding
		}
		seenFiles[file], seenPages[page] = true, true
		for _, row := range []map[string]any{chats[chat], files[file], pages[page], profiles[page], heads[page], versions[page]} {
			if rowString(row, "workspace_id") != ws {
				return fmt.Errorf("%w: missing or mismatched workspace parent", errChatDocumentBinding)
			}
		}
		var manifest struct {
			Entry string `json:"entry_point"`
			Files map[string]struct {
				Hash string `json:"hash"`
			} `json:"files"`
		}
		if json.Unmarshal([]byte(rowString(versions[page], "manifest_json")), &manifest) != nil || manifest.Entry == "" || len(manifest.Files) != 1 {
			return fmt.Errorf("%w: malformed version", errChatDocumentBinding)
		}
		hash := manifest.Files[manifest.Entry].Hash
		blob := blobs[blobKey{page, hash}]
		content, err := restoreDocumentBinary(blob["content"])
		if err != nil || rowString(blob, "workspace_id") != ws || fmt.Sprintf("%x", sha256.Sum256(content)) != hash {
			return fmt.Errorf("%w: missing or invalid document content", errChatDocumentBinding)
		}
		a, p, c := files[file], pages[page], chats[chat]
		if _, err := hex.DecodeString(digest); err != nil || len(digest) != 64 || rowString(a, "sha256") != digest || rowString(a, "owner_type") != "chat" || rowString(a, "chat_id") != chat || rowString(a, "state") != "stored" ||
			app == "" || craftapps.ChatFileApplication(rowString(a, "filename")) != app || rowString(profiles[page], "application_id") != app || rowString(heads[page], "content_type") != app {
			return fmt.Errorf("%w: attachment or application mismatch", errChatDocumentBinding)
		}
		private, err := rowInt64(p, "private_audience")
		visibility := rowString(c, "visibility")
		// Adding a participant changes the chat to a group without widening
		// any private pages already created in it.
		personal := private == 1 && p["folder_id"] == nil && p["owner_crew_id"] == nil
		validAudience := visibility == "private" && personal || visibility == "group" && (personal || private == 0)
		if err != nil || p["private_audience"] == nil || !validAudience || rowString(p, "owner_user_id") != owner || rowString(c, "created_by") != owner {
			return fmt.Errorf("%w: audience mismatch", errChatDocumentBinding)
		}
		hidden, err := rowInt64(p, "chat_document_hidden")
		if err != nil || p["chat_document_hidden"] == nil || hidden < 0 || hidden > 1 || (hidden == 1) != (doc["shared_at"] == nil) || doc["shared_at"] != nil && rowString(doc, "shared_at") == "" {
			return fmt.Errorf("%w: sharing state mismatch", errChatDocumentBinding)
		}
	}
	return nil
}

// An ignored parent insert must never attach an existing target page to an
// incoming chat or put an incoming page behind a different audience.
func checkChatDocumentTargets(ctx context.Context, tx *sql.Tx, d *DBDump, after bool) error {
	if len(d.Tables["chat_attachment_documents"]) == 0 {
		return nil
	}
	versions := chatDocumentVersions(d)
	audiences := map[string]any{}
	for _, p := range d.Tables["pages"] {
		audiences[rowString(p, "id")] = p["private_audience"]
	}
	chats := map[string]string{}
	for _, c := range d.Tables["chats"] {
		chats[rowString(c, "id")] = rowString(c, "visibility")
	}
	for _, doc := range d.Tables["chat_attachment_documents"] {
		var ok bool
		query := `SELECT NOT EXISTS(SELECT 1 FROM pages WHERE id=?1) AND NOT EXISTS(SELECT 1 FROM attachments WHERE id=?2)
    OR EXISTS(SELECT 1 FROM chat_attachment_documents WHERE page_id=?1 AND attachment_id=?2 AND chat_id=?3 AND workspace_id=?4 AND shared_at IS ?5)`
		args := []any{doc["page_id"], doc["attachment_id"], doc["chat_id"], doc["workspace_id"], doc["shared_at"]}
		if after {
			query = `SELECT EXISTS(SELECT 1 FROM chat_attachment_documents d
    JOIN chats c ON c.id=d.chat_id AND c.workspace_id=d.workspace_id AND c.created_by=d.created_by
    JOIN attachments a ON a.id=d.attachment_id AND a.chat_id=c.id AND a.workspace_id=d.workspace_id
      AND a.owner_type='chat' AND a.state='stored' AND a.sha256=d.source_sha256
    JOIN pages p ON p.id=d.page_id AND p.workspace_id=d.workspace_id AND p.owner_user_id=d.created_by
      AND p.private_audience=?12 AND (p.private_audience=0 OR (p.folder_id IS NULL AND p.owner_crew_id IS NULL))
      AND p.chat_document_hidden=(d.shared_at IS NULL)
    JOIN craft_native_documents n ON n.page_id=p.id AND n.workspace_id=p.workspace_id AND n.application_id=d.application
    JOIN artifact_version_heads h ON h.page_id=p.id AND h.workspace_id=p.workspace_id AND h.content_type=d.application
    JOIN artifact_versions v ON v.page_id=p.id AND v.workspace_id=p.workspace_id AND v.version=h.latest_version
    WHERE d.page_id=?1 AND d.attachment_id=?2 AND d.chat_id=?3 AND d.workspace_id=?4 AND d.shared_at IS ?5
      AND d.source_sha256=?6 AND d.application=?7 AND d.created_by=?8 AND d.state='ready'
      AND c.visibility=?9 AND v.version=?10 AND v.manifest_json=?11)`
			version := versions[rowString(doc, "page_id")]
			args = append(args, doc["source_sha256"], doc["application"], doc["created_by"], chats[rowString(doc, "chat_id")], version["version"], version["manifest_json"], audiences[rowString(doc, "page_id")])
		}
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&ok); err != nil {
			return fmt.Errorf("backup: check chat document: %w", err)
		}
		if !ok {
			return fmt.Errorf("%w: target conflict", errChatDocumentBinding)
		}
	}
	return nil
}
