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
// picture it used.
func (p *craftRunPictures) allowed(ctx context.Context, tx *sql.Tx) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, source := range p.used {
		if id, ok := strings.CutPrefix(source, craftAttachmentSource); ok {
			if _, err := p.attachment(ctx, tx, id); err != nil {
				return err
			}
			continue
		}
		asked := context.WithValue(p.r.Context(), ctxWorkspaceID, p.a.WorkspaceID)
		if _, err := p.m.human.pages.artifactSourceResolver(p.r.WithContext(asked), tx).resolveForRun(p.a, artifactFileSource{Path: source}); err != nil {
			return craftPictureRefusal("source_forbidden", "You may no longer read this file.")
		}
	}
	return nil
}
