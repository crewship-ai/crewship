package runauthority

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// While an agent answers a question about a page, the page is not written, and
// neither is it by work that came from the answer (docs/specs/pages.md). An
// origin names one message, but a routine run has two sources: what started it
// and what its recipe was saved from. An origin with the recipe prefix is a copy
// of the first, with the same person and rights, whose root lists the ids of all
// of them, the first one first. Everything that inherits the run's origin
// inherits the list.
//
// An origin with the saved prefix is a copy of the one a routine is bound to,
// made when somebody saved the routine again outside the question. It keeps the
// person and the rights and is no longer a question.
const (
	recipeRootPrefix = "routine-recipe:"
	savedRootPrefix  = "routine-saved:"
)

// OriginSourcesJoinSQL joins to origin o each origin q whose message it came
// from.
const OriginSourcesJoinSQL = ` CROSS JOIN json_each(CASE WHEN substr(o.root_run_id,1,15)='` + recipeRootPrefix + `' THEN substr(o.root_run_id,16) ELSE json_array(o.id) END) source
 CROSS JOIN execution_origins q ON q.id=source.value AND q.workspace_id=o.workspace_id AND substr(q.root_run_id,1,14)<>'` + savedRootPrefix + `'`

// PageQuestionSource is craft_agent_message_documents.source of a message that
// asks about an open page.
const PageQuestionSource = "open_document"

// OriginWriter is a transaction or a database.
type OriginWriter interface {
	Queryer
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// IsPageQuestion reports whether origin id carries a question about a page.
func IsPageQuestion(ctx context.Context, q Queryer, id, workspace string) (asked bool, err error) {
	if id == "" {
		return false, nil
	}
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM execution_origins o`+OriginSourcesJoinSQL+`
 WHERE o.id=? AND o.workspace_id=? AND q.trigger_message_id<>'' AND (
  EXISTS(SELECT 1 FROM craft_agent_message_documents d WHERE d.message_id=q.trigger_message_id AND d.workspace_id=q.workspace_id AND d.source=?)
  OR EXISTS(SELECT 1 FROM page_question_holds d WHERE d.message_id=q.trigger_message_id AND d.workspace_id=q.workspace_id AND d.source=?)))`,
		id, workspace, PageQuestionSource, PageQuestionSource).Scan(&asked)
	return asked, err
}

// KeepPageQuestions returns the origin for work that has the rights of origin
// id and also comes from the others: id itself, unless one of them is a question
// about a page that id does not carry yet.
func KeepPageQuestions(ctx context.Context, db OriginWriter, id, workspace string, others ...string) (string, error) {
	if id == "" {
		return "", nil
	}
	sources, err := originSources(ctx, db, id, workspace)
	if err != nil {
		return "", err
	}
	known := len(sources)
	for _, other := range others {
		if other == "" || slices.Contains(sources, other) {
			continue
		}
		asked, err := IsPageQuestion(ctx, db, other, workspace)
		if err != nil {
			return "", err
		}
		if !asked {
			continue
		}
		from, err := originSources(ctx, db, other, workspace)
		if err != nil {
			return "", err
		}
		for _, source := range from {
			if source != "" && !slices.Contains(sources, source) {
				sources = append(sources, source)
			}
		}
	}
	if len(sources) == known {
		return id, nil
	}
	// The first one is whose rights the copy has, so it stays first.
	slices.Sort(sources[1:])
	list, err := json.Marshal(sources)
	if err != nil {
		return "", err
	}
	return copyOrigin(ctx, db, id, workspace, recipeRootPrefix+string(list))
}

// DropPageQuestions returns the origin for a routine bound to origin id that
// somebody saved again outside the question: id itself, unless it is one.
func DropPageQuestions(ctx context.Context, db OriginWriter, id, workspace string) (string, error) {
	if id == "" {
		return "", nil
	}
	asked, err := IsPageQuestion(ctx, db, id, workspace)
	if err != nil || !asked {
		return id, err
	}
	return copyOrigin(ctx, db, id, workspace, savedRootPrefix+id)
}

// KeepIssueQuestion: an agent wrote text into the issue in work with this
// origin, and the text reaches whoever works on the issue next. When the origin
// is a question about a page, the issue carries that question too. Its own
// rights stay. An issue without an origin gets no rights from it: its next work
// waits until a person starts it.
func KeepIssueQuestion(ctx context.Context, db OriginWriter, issue, workspace, origin string) error {
	asked, err := IsPageQuestion(ctx, db, origin, workspace)
	if err != nil || !asked {
		return err
	}
	var bound string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM missions WHERE id=? AND workspace_id=?`, issue, workspace).Scan(&bound); err != nil {
		return err
	}
	var next string
	if bound == "" {
		next, err = questionWithoutPerson(ctx, db, workspace, origin)
	} else {
		next, err = KeepPageQuestions(ctx, db, bound, workspace, origin)
	}
	if err != nil || next == bound {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE missions SET chat_origin_id=? WHERE id=? AND workspace_id=?`, next, issue, workspace)
	return err
}

// ErrStartByPerson: the origin is a question about a page and nobody's rights.
// It is an ErrUnavailable to everyone who does not show the text.
var ErrStartByPerson = fmt.Errorf("%w: an agent wrote into this issue while it answered a question about a page, and nobody has started the issue since. A person can start it, or hand it to an agent", ErrUnavailable)

// questionWithoutPerson stores the questions of an origin with nobody's rights.
// The empty first source stands for the missing person.
func questionWithoutPerson(ctx context.Context, db OriginWriter, workspace, origin string) (string, error) {
	sources, err := originSources(ctx, db, origin, workspace)
	if err != nil {
		return "", err
	}
	slices.Sort(sources)
	list, err := json.Marshal(append([]string{""}, sources...))
	if err != nil {
		return "", err
	}
	return storeOrigin(ctx, db, origin, workspace, recipeRootPrefix+string(list), `'','','{}'`)
}

// withoutPerson: the origin was stored by questionWithoutPerson.
func (o Origin) withoutPerson() bool {
	return strings.HasPrefix(o.RootRunID, recipeRootPrefix+`[""`) && o.HumanAuthority != nil && *o.HumanAuthority == chataudience.Receipt{}
}

func originSources(ctx context.Context, q Queryer, id, workspace string) ([]string, error) {
	var root string
	if err := q.QueryRowContext(ctx, `SELECT root_run_id FROM execution_origins WHERE id=? AND workspace_id=?`, id, workspace).Scan(&root); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnavailable
	} else if err != nil {
		return nil, err
	}
	list, ok := strings.CutPrefix(root, recipeRootPrefix)
	if !ok {
		return []string{id}, nil
	}
	var sources []string
	if json.Unmarshal([]byte(list), &sources) != nil || len(sources) == 0 {
		return nil, ErrUnavailable
	}
	return sources, nil
}

// copyOrigin stores origin id under another root. The person, the rights and
// their date stay, so the copy ends when the original does.
func copyOrigin(ctx context.Context, db OriginWriter, id, workspace, root string) (string, error) {
	return storeOrigin(ctx, db, id, workspace, root, `chat_id,trigger_message_id,human_authority`)
}

// storeOrigin copies origin id under another root, with these columns for the
// message and the person.
func storeOrigin(ctx context.Context, db OriginWriter, id, workspace, root, person string) (string, error) {
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at)
 SELECT ?,workspace_id,?,`+person+`,created_at FROM execution_origins WHERE id=? AND workspace_id=?
 ON CONFLICT(workspace_id,root_run_id) DO NOTHING`, "c"+hex.EncodeToString(entropy[:]), root, id, workspace); err != nil {
		return "", err
	}
	var copied string
	err := db.QueryRowContext(ctx, `SELECT id FROM execution_origins WHERE workspace_id=? AND root_run_id=?`, workspace, root).Scan(&copied)
	return copied, err
}

// RemapOriginRoot follows origins that got new ids, in a copy of a workspace.
func RemapOriginRoot(root string, ids map[string]string) string {
	list, ok := strings.CutPrefix(root, recipeRootPrefix)
	var sources []string
	if !ok || json.Unmarshal([]byte(list), &sources) != nil {
		return root
	}
	for i, id := range sources {
		if renamed := ids[id]; renamed != "" {
			sources[i] = renamed
		}
	}
	raw, err := json.Marshal(sources)
	if err != nil {
		return root
	}
	return recipeRootPrefix + string(raw)
}
