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
	"unicode"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/database/accessreads"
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
	run, err := resolveCraftRun(ctx, q, p.a.RunID, p.a.AgentID, p.a.WorkspaceID)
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
// page, which now has it, has more readers than the chat. Administrators may,
// when the person confirmed exactly that question for this call.
func (p *craftRunPictures) allowed(ctx context.Context, tx *sql.Tx, b craftagent.Binding, page, request, callSHA256 string) error {
	if p == nil {
		return nil
	}
	ctx = p.confirmedRun(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, source := range p.used {
		if err := p.readable(ctx, tx, source); err != nil {
			return err
		}
	}
	question, err := p.question(ctx, tx, craftPictureTarget{page: page, copy: page != b.Document.PageID})
	if err != nil || question == "" {
		return err
	}
	var confirmed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM craft_agent_confirmations WHERE workspace_id=? AND page_id=? AND chat_id=? AND run_id=? AND user_id=? AND agent_id=?
 AND request_id=? AND call_sha256=? AND state='used' AND summary=?)`, b.WorkspaceID, b.Document.PageID, b.ChatID, b.RunID, b.UserID, b.AgentID, request, callSHA256, question).Scan(&confirmed); err != nil {
		return err
	}
	if !confirmed {
		r := craftMoreReaders("A workspace owner or administrator")
		r.Hint = "The file, the document or who can open it changed meanwhile. Send the call again with a new request_id: Crewship then asks the person."
		return r
	}
	return nil
}

// craftMoreReaders refuses a file of the chat in a document who can open.
func craftMoreReaders(who string) *craftagent.Refusal {
	r := craftagent.Refuse(craftagent.ReasonSource, map[string]string{"code": "document_has_more_readers",
		"message": who + " can open the document but not this chat, so a file attached to the chat can't go into it."})
	r.Message = "This picture can't be used; nothing was saved."
	r.Hint = "Tell the person why. If the crew and everyone who can open the document may see the file, the person copies it in Files with Copy to Crew shared; then use it from /crew/shared/. Never carry it over yourself, not through a file of your own either."
	return r
}

// confirmedRun is ctx for the run whose confirmed call the server is making.
func (p *craftRunPictures) confirmedRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, craftConfirmedRunKey{}, p.r.Context().Value(craftConfirmedRunKey{}))
}

// FileQuestion implements craftagent.FileQuestions, before anything is saved.
func (p *craftRunPictures) FileQuestion(ctx context.Context, b craftagent.Binding, copyAs string) (string, error) {
	tx, err := p.m.human.pages.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	defer accessreads.Bind(ctx, p.m.human.pages.db, tx)()
	p.mu.Lock()
	defer p.mu.Unlock()
	target := craftPictureTarget{page: b.Document.PageID}
	if copyAs != "" {
		target = craftPictureTarget{copy: true, name: craftCreateName(copyAs, b.Document.App)}
	}
	return p.question(p.confirmedRun(ctx), tx, target)
}

// craftPictureTarget is the document that gets the files: the original, or a
// new copy, which has no page before it is made and then goes by name.
type craftPictureTarget struct {
	page, name string
	copy       bool
}

// question names the files of the chat, the document and who else would see
// them, or is "" when nobody would. Only workspace owners and administrators
// can be asked about, and only for the person's own private document: anybody else refuses.
func (p *craftRunPictures) question(ctx context.Context, tx *sql.Tx, target craftPictureTarget) (string, error) {
	var files []string
	for _, source := range p.used {
		id, ok := strings.CutPrefix(source, craftAttachmentSource)
		if !ok {
			continue
		}
		var name string
		if err := tx.QueryRowContext(ctx, `SELECT filename FROM attachments WHERE id=? AND workspace_id=?`, id, p.a.WorkspaceID).Scan(&name); err != nil {
			return "", craftPictureRefusal("not_in_chat", "This chat has no such file.")
		}
		files = append(files, craftQuestionName(name))
	}
	if len(files) == 0 {
		return "", nil
	}
	rec, name := &pageRecord{OwnerUserID: p.a.HumanUserID, PrivateAudience: true}, target.name
	if target.page != "" {
		if err := tx.QueryRowContext(ctx, `SELECT id,name,COALESCE(owner_user_id,''),COALESCE(owner_crew_id,''),COALESCE(folder_id,''),private_audience FROM pages WHERE id=? AND workspace_id=?`,
			target.page, p.a.WorkspaceID).Scan(&rec.ID, &name, &rec.OwnerUserID, &rec.OwnerCrewID, &rec.FolderID, &rec.PrivateAudience); err != nil {
			return "", err
		}
	}
	who, admins, err := p.m.human.pages.craftWiderThanChat(ctx, tx, p.a.WorkspaceID, p.a.ChatID, rec)
	switch {
	case err != nil:
		return "", err
	case who != "":
		return "", craftMoreReaders(who)
	case !admins:
		return "", nil
	case !craftNativePersonalSpace(rec, p.a.HumanUserID):
		return "", craftMoreReaders("A workspace owner or administrator")
	}
	list := files[0]
	if n := len(files) - 1; n > 0 {
		list = strings.Join(files[:n], ", ") + " and " + files[n]
	}
	question := "Add " + list + " to the original " + craftQuestionName(name) + "?"
	if target.copy {
		question = "Create a new private copy " + craftQuestionName(name) + " with " + list + "?"
	}
	question += " Workspace owners and administrators can open it, but not this chat."
	if len(question) > craftagent.MaxSummaryBytes {
		// Never cut: the person must see every name they confirm.
		r := craftPictureRefusal("question_too_long", "The person must be asked about these files by name, and the names don't fit in one question. Use fewer files in one call, or ask the person to attach the file under a shorter name.").(*craftagent.Refusal)
		r.Hint = "Read detail.message."
		return "", r
	}
	return question, nil
}

// craftQuestionName is a whole name inside a question: on one line, in quotes
// it can't end itself, and with a mark for every character that would not show.
func craftQuestionName(name string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r == '“' || r == '”':
			return '"'
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsPrint(r):
			return unicode.ReplacementChar
		}
		return r
	}, name)
	return "“" + clean + "”"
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

// craftWiderThanChat says who can read the document but not the chat, or "";
// administrators are told apart. The document's readers are those of
// documentReader, and the chat's those of chataudience. A crew's document and
// one open by a public or client link are always wider. rec without an ID is a
// document still to be made.
func (h *PageHandler) craftWiderThanChat(ctx context.Context, tx *sql.Tx, workspace, chat string, rec *pageRecord) (who string, admins bool, err error) {
	if crew, err := pageIsCrewShared(ctx, tx, workspace, rec.ID); err != nil {
		return "", false, err
	} else if crew {
		return "The crew", false, nil
	}
	var linked bool
	if err := tx.QueryRowContext(ctx, `SELECT NOT ?2 AND (EXISTS(SELECT 1 FROM page_public_tokens WHERE page_id=?1 AND revoked_at IS NULL)
   OR EXISTS(SELECT 1 FROM artifact_client_releases WHERE page_id=?1 AND public_id IS NOT NULL)
   OR EXISTS(SELECT 1 FROM artifact_client_recipients WHERE page_id=?1 AND revoked_at IS NULL))`, rec.ID, rec.PrivateAudience).Scan(&linked); err != nil {
		return "", false, err
	}
	if linked {
		return "Anyone with its link", false, nil
	}
	audience, args := documentPeopleAudience(rec)
	rows, err := tx.QueryContext(ctx, `SELECT u.id,m.role FROM workspace_members m JOIN users u ON u.id=m.user_id AND u.suspended_at IS NULL
 WHERE m.workspace_id=?`+audience, append([]any{workspace}, args...)...)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	var people []pageViewer
	for rows.Next() {
		var person pageViewer
		if err := rows.Scan(&person.UserID, &person.Role); err != nil {
			return "", false, err
		}
		people = append(people, person)
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	if err := rows.Close(); err != nil {
		return "", false, err
	}
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	for _, person := range people {
		if inChat, err := chataudience.CanReadInWorkspaceQuery(ctx, tx, chat, person.UserID, workspace); err != nil {
			return "", false, err
		} else if inChat {
			continue
		}
		reads, err := h.documentReader(ctx, workspace, rec, person.UserID)
		if err != nil {
			return "", false, err
		}
		if reads && !workspaceArtifactReader(person.Role) {
			return "Somebody", false, nil
		}
		admins = admins || reads
	}
	return "", admins, nil
}
