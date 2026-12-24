package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// craftAttachmentSource names a chat attachment as the source of a picture.
const craftAttachmentSource = "attachment:"

// craftRunPictures reads the pictures a call puts into a document. There
// are two kinds: a file attached to the run's own chat, by the rule every read
// of an attachment has (chatqueue.RunFileAudience), and a file of the run's
// crew, by the rule craft_create has: the agent's output folder or
// /crew/shared/, where its person may read too, and no links. The right is checked before a file is read and again on the
// transaction that saves the document.
type craftRunPictures struct {
	m    *craftNativeAgentManager
	r    *http.Request
	a    *artifactRunAuthority
	mu   sync.Mutex
	used []string
}

// craftPictureRefusal has one answer for an attachment that does not exist and
// for one the run may not read.
func craftPictureRefusal(code, message string) error {
	r := craftagent.Refuse(craftagent.ReasonSource, map[string]string{"code": code, "message": message})
	r.Message = "This picture can't be used; nothing was saved."
	r.Hint = "Read detail.message. A picture is attachment:<id> of a file attached to this chat, or a file in your own output folder or /crew/shared/. Ask the person to attach any other one to this chat."
	return r
}

func (p *craftRunPictures) read(ctx context.Context, source string, limit int64) ([]byte, error) {
	// The request carries who asks; the call's own time runs out sooner.
	timed, cancel := context.WithCancel(p.r.Context())
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()

	var data []byte
	if id, ok := strings.CutPrefix(source, craftAttachmentSource); ok {
		sha, err := p.attachment(timed, p.m.human.pages.db, id)
		if err != nil {
			return nil, err
		}
		root := p.m.human.pages.storagePath
		if root == "" {
			return nil, craftPictureRefusal("source_unavailable", "Files can't be read on this server.")
		}
		if data, err = readAttachmentBlobUpTo(root, p.a.WorkspaceID, sha, limit); err != nil {
			return nil, craftPictureRefusal("source_unavailable", "The file could not be read. Try again.")
		}
		if int64(len(data)) > limit {
			return nil, craftPictureRefusal("too_large", "The picture is too large: 10 MB each and 24 MB in one call.")
		}
		if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != sha {
			return nil, craftPictureRefusal("source_unavailable", "The file could not be read. Try again.")
		}
	} else {
		var err error
		if data, err = p.m.craftCreateSource(p.r.WithContext(timed), p.a, source, limit); err != nil {
			return nil, craftPictureSourceError(err)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Contains(p.used, source) {
		p.used = append(p.used, source)
	}
	return data, nil
}

// craftPictureSourceError keeps why a file can't be read, in a picture's words.
func craftPictureSourceError(err error) error {
	r := craftagent.AsRefusal(err)
	if r == nil || r.Reason != craftagent.ReasonSource {
		return err
	}
	detail, _ := r.Detail.(map[string]string)
	return craftPictureRefusal(detail["code"], detail["message"])
}

// attachment is the digest of a picture the run may read in its chat.
func (p *craftRunPictures) attachment(ctx context.Context, q runauthority.Queryer, id string) (string, error) {
	missing := craftPictureRefusal("not_in_chat", "This chat has no such file.")
	if id == "" || len(id) > 128 {
		return "", missing
	}
	run, err := runauthority.Resolve(ctx, q, p.a.RunID, p.a.AgentID, p.a.WorkspaceID)
	if err != nil || run.ChatID == "" || run.HumanAuthority == nil {
		return "", missing
	}
	audience, args := chatAttachmentRunAudience(run)
	args = append([]any{id, p.a.WorkspaceID, string(attachmentOwnerChat), attachmentStorageBlob, attachmentStateStored}, args...)
	var sha string
	err = q.QueryRowContext(ctx, `SELECT a.sha256 FROM attachments a
 JOIN chats c ON c.id=a.chat_id AND c.workspace_id=a.workspace_id
 WHERE a.id=? AND a.workspace_id=? AND a.owner_type=? AND a.storage=? AND a.state=? AND `+audience, args...).Scan(&sha)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", missing
	case err != nil:
		return "", craftPictureRefusal("source_unavailable", "The file could not be read. Try again.")
	}
	return sha, nil
}

// allowed checks on the saving transaction that the run may still read every
// picture it used, and that nobody gets to see a file of the chat only because
// page, which now has it, has more readers than the chat.
func (p *craftRunPictures) allowed(ctx context.Context, tx *sql.Tx, page string) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	attached := false
	for _, source := range p.used {
		if err := p.readable(ctx, tx, source); err != nil {
			return err
		}
		attached = attached || strings.HasPrefix(source, craftAttachmentSource)
	}
	if !attached {
		return nil
	}
	who, err := p.m.human.pages.craftWiderThanChat(ctx, tx, p.a.WorkspaceID, page, p.a.ChatID)
	if err != nil || who == "" {
		return err
	}
	r := craftagent.Refuse(craftagent.ReasonSource, map[string]string{"code": "document_has_more_readers",
		"message": who + " can open the document but not this chat, so a file attached to the chat can't go into it."})
	r.Message = "This picture can't be used; nothing was saved."
	r.Hint = "Tell the person why. If the crew and everyone who can open the document may see the file, the person copies it in Files with Copy to Crew shared; then use it from /crew/shared/. Never carry it over yourself, not through a file of your own either."
	return r
}

// readable: the run may read this source now.
func (p *craftRunPictures) readable(ctx context.Context, tx *sql.Tx, source string) error {
	if id, ok := strings.CutPrefix(source, craftAttachmentSource); ok {
		_, err := p.attachment(ctx, tx, id)
		return err
	}
	asked := context.WithValue(p.r.Context(), ctxWorkspaceID, p.a.WorkspaceID)
	if _, err := p.m.human.pages.artifactSourceResolver(p.r.WithContext(asked), tx).resolveForRun(p.a, artifactFileSource{Path: source}); err != nil {
		return craftPictureRefusal("source_forbidden", "You may no longer read this file.")
	}
	return nil
}

// repeated is a stored answer without the names of files the run may no longer
// read; a warning can name one too.
func (p *craftRunPictures) repeated(ctx context.Context, tx *sql.Tx, out *craftagent.Outcome) {
	may := slices.DeleteFunc(slices.Clone(out.Files), func(source string) bool {
		return p == nil || p.readable(ctx, tx, source) != nil
	})
	if len(may) < len(out.Files) {
		out.Files, out.Warnings = may, nil
	}
}

// craftWiderThanChat says who can read the document but not the chat, or "".
// The document's readers are those of documentReader, and the chat's those of
// chataudience. A crew's document and one open by a public or client link are
// always wider. A chat where an agent made something is closed to an ADMIN,
// who still reads the private documents made in it: those, and only those, are
// not wider for that, or no picture could go into them.
func (h *PageHandler) craftWiderThanChat(ctx context.Context, tx *sql.Tx, workspace, page, chat string) (string, error) {
	if crew, err := pageIsCrewShared(ctx, tx, workspace, page); err != nil {
		return "", err
	} else if crew {
		return "The crew", nil
	}
	rec := &pageRecord{ID: page}
	var linked, madeHere bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(owner_user_id,''),COALESCE(owner_crew_id,''),COALESCE(folder_id,''),private_audience,
  private_audience=0 AND (EXISTS(SELECT 1 FROM page_public_tokens t WHERE t.page_id=pages.id AND t.revoked_at IS NULL)
   OR EXISTS(SELECT 1 FROM artifact_client_releases r WHERE r.page_id=pages.id AND r.public_id IS NOT NULL)
   OR EXISTS(SELECT 1 FROM artifact_client_recipients c WHERE c.page_id=pages.id AND c.revoked_at IS NULL)),
  private_audience=1 AND folder_id IS NULL AND owner_crew_id IS NULL
   AND EXISTS(SELECT 1 FROM artifact_project_origins o WHERE o.page_id=pages.id AND o.workspace_id=pages.workspace_id AND o.chat_id=? AND o.human_user_id=pages.owner_user_id)
 FROM pages WHERE id=? AND workspace_id=?`, chat, page, workspace).Scan(&rec.OwnerUserID, &rec.OwnerCrewID, &rec.FolderID, &rec.PrivateAudience, &linked, &madeHere); err != nil {
		return "", err
	}
	if linked {
		return "Anyone with its link", nil
	}
	audience, args := documentPeopleAudience(rec)
	rows, err := tx.QueryContext(ctx, `SELECT u.id,m.role FROM workspace_members m JOIN users u ON u.id=m.user_id AND u.suspended_at IS NULL
 WHERE m.workspace_id=?`+audience, append([]any{workspace}, args...)...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var people []pageViewer
	for rows.Next() {
		var person pageViewer
		if err := rows.Scan(&person.UserID, &person.Role); err != nil {
			return "", err
		}
		people = append(people, person)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if err := rows.Close(); err != nil {
		return "", err
	}
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	for _, person := range people {
		admin := workspaceArtifactReader(person.Role)
		if admin && madeHere {
			continue
		}
		if inChat, err := chataudience.CanReadInWorkspaceQuery(ctx, tx, chat, person.UserID, workspace); err != nil {
			return "", err
		} else if inChat {
			continue
		}
		reads, err := h.documentReader(ctx, workspace, rec, person.UserID)
		switch {
		case err != nil:
			return "", err
		case reads && admin:
			return "A workspace administrator", nil
		case reads:
			return "Somebody", nil
		}
	}
	return "", nil
}
