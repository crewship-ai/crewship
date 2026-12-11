package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
)

// Demo scenario "chat_mailbox": one demo agent with several chats from
// different demo people, each holding messages in the durable chat queue
// (chatqueue) for a different reason, plus a group chat with queued
// messages from two members.
//
//   - two direct chats whose queue waits for the agent to finish elsewhere
//     (agent_id marked, the serial mailbox);
//   - one direct chat whose queue waits behind a message that waits for a
//     model credential (QueueState.held_reason model_credential_missing);
//   - one group chat of the demo owner with queued messages from two members.
//
// Every row is written through chatqueue.Store with a fixed client message
// id, so a second run finds the rows instead of adding more. Each row and the
// credential wait carry their sender's chat authority receipt, encoded the
// way a real send records it (chatbridge encodeAuthority), so the mailbox and
// the credential sweep resume them as that person instead of pausing them
// (authority_required) or dropping the wait. The mailbox and
// the credential sweeper drain these rows like any others once the agent is
// free or a credential pays for its model; running the scenario again puts
// back what was drained.

const (
	demoMailboxAgentSlug = "alex"
	demoMailboxCrewSlug  = "engineering"
)

// demoMailboxPeople are the keys of the team-chat demo people
// (seeddata.TeamChatPeople) the chats belong to. The team-chat seed creates
// them under workspace-suffixed addresses (seeddata.TeamChatEmail).
var demoMailboxPeople = []string{"paul", "peter", "anna"}

type demoMailboxChat struct {
	key, title, owner string
	group             bool
	members           []string
	credential        bool
	messages          []demoMailboxMessage
}

type demoMailboxMessage struct{ author, text string }

func demoMailboxChats() []demoMailboxChat {
	paul, peter, anna := demoMailboxPeople[0], demoMailboxPeople[1], demoMailboxPeople[2]
	return []demoMailboxChat{
		{key: "paul", title: "Oak box price change", owner: paul, messages: []demoMailboxMessage{
			{paul, "Birchwood raised oak boards by 6%. What does that do to the margin on the large storage box?"},
			{paul, "Also list which open orders still use the old price."},
		}},
		{key: "peter", title: "Shop price update", owner: peter, messages: []demoMailboxMessage{
			{peter, "Prepare the price change for the shop so I can review it after Anna's check."},
		}},
		{key: "anna", title: "Product photos check", owner: anna, credential: true, messages: []demoMailboxMessage{
			{anna, "When you can, compare the new product photos with the mobile layout notes."},
		}},
		{key: "group", title: "Storage box launch", owner: "", group: true, members: []string{paul, anna}, messages: []demoMailboxMessage{
			{paul, "@alex can you summarise what is still open before Friday?"},
			{anna, "@alex and add the photo review to that list, please."},
		}},
	}
}

// DemoMailboxChatID is the fixed id of one chat of the mailbox demo
// ("paul", "peter", "anna" or "group"), so the seed verifier can find it.
func DemoMailboxChatID(workspaceID, agentID, key string) string {
	digest := sha256.Sum256([]byte(workspaceID + "\x00" + agentID + "\x00" + key))
	return fmt.Sprintf("demo-mailbox-%x", digest[:10])
}

// demoChatMailbox ensures the scenario and returns the group chat's id.
func (r *Router) demoChatMailbox(ctx context.Context, ownerID string) (string, bool, error) {
	ws := r.demoWorkspace
	var agentID string
	err := r.db.QueryRowContext(ctx, `SELECT a.id FROM agents a JOIN crews c ON c.id = a.crew_id AND c.workspace_id = a.workspace_id
		WHERE a.workspace_id = ? AND a.slug = ? AND c.slug = ? AND a.deleted_at IS NULL AND c.deleted_at IS NULL`,
		ws, demoMailboxAgentSlug, demoMailboxCrewSlug).Scan(&agentID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	people := map[string]string{}
	for _, key := range demoMailboxPeople {
		var id string
		err := r.db.QueryRowContext(ctx, `SELECT u.id FROM users u JOIN workspace_members m ON m.user_id = u.id
			WHERE m.workspace_id = ? AND lower(u.email) = ?`, ws, strings.ToLower(seeddata.TeamChatEmail(ws, key))).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		people[key] = id
	}
	queue := chatqueue.NewStore(r.db)
	created := false
	groupID := ""
	base := time.Now().UTC().Add(-20 * time.Minute)
	for i, c := range demoMailboxChats() {
		owner := ownerID
		if c.owner != "" {
			owner = people[c.owner]
		}
		chatID := DemoMailboxChatID(ws, agentID, c.key)
		if c.group {
			groupID = chatID
		}
		at := base.Add(time.Duration(i) * 3 * time.Minute).Format("2006-01-02T15:04:05.000Z")
		res, err := r.db.ExecContext(ctx, `INSERT INTO chats (id, agent_id, workspace_id, created_by, title, status, origin, last_activity_at, created_at)
			VALUES (?, ?, ?, ?, ?, 'ACTIVE', 'UI', ?, ?) ON CONFLICT(id) DO NOTHING`, chatID, agentID, ws, owner, c.title, at, at)
		if err != nil {
			return "", false, fmt.Errorf("demo mailbox chat %s: %w", c.key, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			created = true
		}
		var chatAgent, chatWS string
		if err := r.db.QueryRowContext(ctx, `SELECT agent_id, workspace_id FROM chats WHERE id = ?`, chatID).Scan(&chatAgent, &chatWS); err != nil {
			return "", false, err
		}
		if chatAgent != agentID || chatWS != ws {
			return "", false, fmt.Errorf("demo mailbox chat %s belongs to another agent", c.key)
		}
		if c.group {
			for _, m := range append([]string{""}, c.members...) {
				user, role := ownerID, "owner"
				if m != "" {
					user, role = people[m], "member"
				}
				if _, err := r.db.ExecContext(ctx, `INSERT OR IGNORE INTO chat_participants (chat_id, user_id, role) VALUES (?, ?, ?)`, chatID, user, role); err != nil {
					return "", false, err
				}
			}
			if _, err := r.db.ExecContext(ctx, `UPDATE chats SET visibility = 'group' WHERE id = ? AND visibility <> 'group'`, chatID); err != nil {
				return "", false, err
			}
		}
		if c.credential {
			// A wait already present (or being claimed) is left alone, except
			// that the scenario's own wait, kept waiting without authority by
			// an earlier version, gets it now.
			waits, err := queue.ChatWaits(ctx, chatID)
			if err != nil {
				return "", false, err
			}
			wait := chatqueue.Wait{ChatID: chatID, MessageID: chatID + "-credential", UserID: owner, AgentID: agentID}
			add := len(waits) == 0
			for _, w := range waits {
				if w.MessageID == wait.MessageID && w.Authority == "" && w.State == "waiting" {
					add = true
				}
			}
			if add {
				if wait.Authority, err = demoMailboxAuthority(ctx, r.db, chatID, owner); err != nil {
					return "", false, err
				}
				if err := queue.AddWait(ctx, wait); err != nil {
					return "", false, fmt.Errorf("demo mailbox credential wait: %w", err)
				}
				created = created || len(waits) == 0
			}
		}
		for j, m := range c.messages {
			author := people[m.author]
			authority, err := demoMailboxAuthority(ctx, r.db, chatID, author)
			if err != nil {
				return "", false, err
			}
			it, existed, err := queue.EnqueueItem(ctx, chatqueue.NewItem{
				ChatID: chatID, UserID: author, Content: m.text, Authority: authority,
				ClientMessageID: fmt.Sprintf("demo-mailbox-%s-%d", c.key, j+1),
			})
			var accepted *chatqueue.AlreadyAcceptedError
			if errors.As(err, &accepted) {
				// An earlier run queued this message and it has run (or was
				// removed) since: the send is accepted once (safe retry), so
				// a re-run does not queue it again.
				continue
			}
			if err != nil {
				return "", false, fmt.Errorf("demo mailbox queue %s: %w", c.key, err)
			}
			created = created || !existed
			if existed && it.Authority == "" {
				// Written by an earlier version without authority, and paused
				// for it by the mailbox: give it the authority and queue it
				// again in its place.
				if _, err := r.db.ExecContext(ctx, `UPDATE chat_queued_messages SET authority = ?, state = 'queued', not_run_reason = ''
					WHERE id = ? AND chat_id = ? AND user_id = ? AND authority = '' AND state IN ('queued', 'paused')`,
					authority, it.ID, chatID, author); err != nil {
					return "", false, fmt.Errorf("demo mailbox queue %s: %w", c.key, err)
				}
			}
		}
		if !c.credential {
			if err := queue.MarkAgentWait(ctx, chatID, agentID); err != nil {
				return "", false, err
			}
		}
	}
	return groupID, created, nil
}

// demoMailboxAuthority is the chat authority receipt a send by userID in
// chatID records with its queue row, encoded as chatbridge stores it. The
// demo person never signed in for it, so it carries no original credential
// (a legacy receipt): the queue resumes it on the same member, chat and
// audience fences, and refuses it once any of them changes.
func demoMailboxAuthority(ctx context.Context, db *sql.DB, chatID, userID string) (string, error) {
	receipt, err := chataudience.CaptureTrusted(auth.WithOriginalCredential(ctx, auth.OriginalCredential{}), db, chatID, userID, nil)
	if err != nil {
		return "", fmt.Errorf("demo mailbox authority: %w", err)
	}
	if receipt == nil {
		return "", fmt.Errorf("demo mailbox authority: %s cannot write in chat %s", userID, chatID)
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return "", fmt.Errorf("demo mailbox authority: %w", err)
	}
	return string(raw), nil
}
