package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// The card in the chat that asks a person to let an agent add content to one
// of their pages. Its texts and the list of pages come from here, never from
// the agent, and only the person it asks can see or answer it.

// ContentFollowuper starts the agent's next turn after the person allowed what
// it asked for. The turn is a row of chat_ask_followups, committed with the
// permission itself and delivered exactly once, now or after a restart. The
// chat bridge implements it.
type ContentFollowuper interface {
	// ContentAuthority is the person's authority the turn will run on; empty
	// when it could not start by itself.
	ContentAuthority(ctx context.Context, chatID, userID string, credential *auth.OriginalCredential) string
	// ContentAllowed delivers the committed follow-up without waiting for the
	// next sweep.
	ContentAllowed(ctx context.Context, followup chatqueue.AskFollowup)
}

type artifactContentRequestView struct {
	ID string `json:"id"`
	// State is pending, allowed or declined.
	State     string `json:"state"`
	AgentName string `json:"agent_name"`
	Title     string `json:"title"`
	Text      string `json:"text"`
	// Blocked says why the card cannot be allowed; empty when it can.
	Blocked string `json:"blocked"`
	// Pages are the person's own that have a list the agent may not add to yet.
	Pages []artifactContentRequestChoice `json:"pages"`
	// Page is the one that was chosen.
	Page *artifactContentRequestPage `json:"page"`
	// Active: the agent may add to the chosen page now. A permission that was
	// allowed here can have ended since.
	Active bool `json:"active"`
	// Continues: the agent finishes the work without another message.
	Continues bool `json:"continues"`
}

type artifactContentRequestPage struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type artifactContentRequestChoice struct {
	artifactContentRequestPage
	// Collections are all that Allow covers, named as the page shows them.
	Collections []artifactContentRequestCollection `json:"collections"`
}

type artifactContentRequestCollection struct {
	Collection string `json:"collection"`
	Label      string `json:"label"`
}

type artifactContentRequestAnswer struct {
	// Decision is "allow", with page_id and collections, or "decline".
	Decision string `json:"decision"`
	PageID   string `json:"page_id,omitempty"`
	// Collections are those the person saw; when the page has others by now,
	// nothing is allowed and the card shows them.
	Collections []string `json:"collections,omitempty"`
}

var (
	errArtifactContentAnswered = errors.New("already answered")
	errArtifactContentChoice   = errors.New("choose a page of the list")
)

// ArtifactContentRequest answers GET and POST
// .../chats/{chatId}/content-requests/{requestId}.
func (h *PageHandler) ArtifactContentRequest(w http.ResponseWriter, r *http.Request) {
	artifactCommentHeaders(w)
	var answer artifactContentRequestAnswer
	if r.Method == http.MethodPost {
		if !decodeArtifactProjectToolJSON(w, r, &answer, 16<<10) {
			return
		}
		if answer.Decision != "allow" && answer.Decision != "decline" || (answer.Decision == "allow") != (answer.PageID != "") || (answer.Decision == "allow") != (len(answer.Collections) > 0) {
			replyError(w, http.StatusBadRequest, `decision must be "allow" with page_id and collections, or "decline"`)
			return
		}
	}
	workspace, chat, id := WorkspaceIDFromContext(r.Context()), r.PathValue("chatId"), r.PathValue("requestId")
	var out artifactContentRequestView
	// Asked before the transaction, because the bridge reads the chat itself.
	next, authority := h.contentFollowup.Load(), ""
	if user := UserFromContext(r.Context()); next != nil && user != nil && answer.Decision == "allow" && AuthKindFromContext(r.Context()) == AuthKindSession {
		authority = (*next).ContentAuthority(r.Context(), chat, user.ID, auth.OriginalCredentialFromContext(r.Context()))
	}
	var followup *chatqueue.AskFollowup
	var notes auditNotes
	err := func() error {
		tx, err := h.db.BeginTx(r.Context(), nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
		user := UserFromContext(ctx)
		agent, _ := pageGrantCallerIsAgent(r)
		if user == nil || agent || projectAgentFrom(ctx) != nil || !h.artifactContentOpen(ctx, workspace) {
			return errArtifactRefNotFound
		}
		// The run it came from is over; what matters is that this is still the
		// person's own chat with that agent.
		a := &artifactRunAuthority{WorkspaceID: workspace, ChatID: chat, AgentID: r.PathValue("agentId"), HumanUserID: user.ID}
		var chosen sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT q.id,q.state,q.page_id,g.name,COALESCE(g.crew_id,'') FROM artifact_content_requests q JOIN agents g ON g.id=q.agent_id AND g.workspace_id=q.workspace_id AND g.deleted_at IS NULL
			WHERE q.id=? AND q.workspace_id=? AND q.chat_id=? AND q.agent_id=? AND q.human_user_id=?`, id, workspace, chat, a.AgentID, user.ID).Scan(&out.ID, &out.State, &chosen, &out.AgentName, &a.CrewID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !h.artifactRunInOwnPrivateChat(ctx, a) {
			return errArtifactRefNotFound
		}
		if err != nil {
			return err
		}
		if _, err := h.liveContentHumanRole(ctx, workspace, user.ID); err != nil {
			return errArtifactRefNotFound
		}
		scope := "pages:read"
		if answer.Decision != "" {
			scope = "pages:write"
			// As for every permission: a token may be in an agent's hands.
			if AuthKindFromContext(ctx) != AuthKindSession {
				return errArtifactContentSession
			}
		}
		if err := validateContentHumanCredential(r.WithContext(ctx), tx, scope); err != nil {
			return errArtifactProjectAccess
		}
		out.Title = "Let " + out.AgentName + " add content to a page?"
		out.Text = out.AgentName + " can add entries and photos to the page you choose and change the ones it wrote. It can't change the design or share the page. Entries show right away. Clients see photos, and the entry with them, after you select Show. This stays allowed until you remove it in Share."
		out.Pages = []artifactContentRequestChoice{}
		if out.State == "pending" {
			if !h.artifactContentPolicyAllows(ctx, workspace, a.CrewID) {
				out.Blocked = artifactContentPolicyText
			}
			apps, err := h.artifactContentPages(ctx, tx, workspace, user.ID, a.AgentID)
			if err != nil {
				return err
			}
			for _, app := range apps {
				if !app.open() {
					continue
				}
				choice := artifactContentRequestChoice{artifactContentRequestPage: artifactContentRequestPage{ID: app.ID, Name: app.Name}}
				for _, place := range app.Places {
					choice.Collections = append(choice.Collections, artifactContentRequestCollection{Collection: place.Collection, Label: place.Label})
				}
				out.Pages = append(out.Pages, choice)
			}
		}
		granted := false
		switch {
		case answer.Decision == "":
		case out.State == "pending":
			state := "declined"
			if answer.Decision == "allow" {
				state = "allowed"
				listed := false
				for _, page := range out.Pages {
					listed = listed || page.ID == answer.PageID && slices.EqualFunc(page.Collections, answer.Collections, func(c artifactContentRequestCollection, name string) bool { return c.Collection == name })
				}
				if !listed {
					return errArtifactContentChoice
				}
				if err := h.grantArtifactContent(ctx, tx, r, artifacts.VersionKey{WorkspaceID: workspace, PageID: answer.PageID}, a.AgentID, &notes); err != nil {
					return err
				}
				chosen, granted = sql.NullString{String: answer.PageID, Valid: true}, true
			}
			if err := execOneRow(ctx, tx, `UPDATE artifact_content_requests SET state=?,page_id=?,answered_at=? WHERE id=? AND state='pending'`, state, chosen, tsformat.Format(h.clock.Now()), id); err != nil {
				return err
			}
			out.State, out.Pages = state, []artifactContentRequestChoice{}
		case out.State == "allowed" && answer.Decision == "allow" && chosen.String == answer.PageID, out.State == "declined" && answer.Decision == "decline":
			// The same answer again changes nothing.
		default:
			return errArtifactContentAnswered
		}
		if chosen.Valid {
			page := artifactContentRequestPage{ID: chosen.String}
			if err := tx.QueryRowContext(ctx, `SELECT name FROM pages WHERE id=? AND workspace_id=? AND owner_user_id=?`, page.ID, workspace, user.ID).Scan(&page.Name); err == nil {
				out.Page = &page
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_content_consents WHERE workspace_id=? AND page_id=? AND agent_id=? AND granted_by_user_id=? AND ended_at IS NULL)`, workspace, page.ID, a.AgentID, user.ID).Scan(&out.Active); err != nil {
				return err
			}
		}
		if granted && out.Page != nil && authority != "" {
			followup = &chatqueue.AskFollowup{EscalationID: id, ChatID: chat, UserID: user.ID, Content: out.Title + " — Allow: " + out.Page.Name, Authority: authority}
			if _, err := chatqueue.AddAskFollowupTx(ctx, tx, h.clock.Now(), *followup); err != nil {
				return err
			}
		}
		if out.Active {
			// A message that waits for the person's own "Send now" does not continue.
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chat_ask_followups f WHERE f.escalation_id=? AND f.chat_id=? AND NOT (f.state='queued' AND EXISTS(SELECT 1 FROM chat_queued_messages q WHERE q.chat_id=f.chat_id AND q.user_id=f.user_id AND q.content=f.content AND q.state='paused')))`, id, chat).Scan(&out.Continues); err != nil {
				return err
			}
		}
		return tx.Commit()
	}()
	switch {
	case errors.Is(err, errArtifactRefNotFound):
		replyError(w, http.StatusNotFound, "request not found")
		return
	case errors.Is(err, errArtifactContentAnswered):
		replyCode(w, http.StatusConflict, "content_request_answered", "This question was already answered.")
		return
	case errors.Is(err, errArtifactContentChoice):
		replyCode(w, http.StatusConflict, "content_request_choice", "This page changed or is no longer in the list. Look at the list and choose again.")
		return
	case err != nil:
		artifactContentError(w, err)
		return
	}
	notes.announce()
	// After the commit, so the agent never starts before it is allowed.
	if followup != nil {
		(*next).ContentAllowed(context.WithoutCancel(r.Context()), *followup)
	}
	writeJSON(w, http.StatusOK, out)
}
