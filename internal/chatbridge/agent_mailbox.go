package chatbridge

import "context"

// Serial mailbox (study STUDY-AGENT-FORK-PARALLELISM §6.2, phase 1, T-F01).
//
// An agent runs one live exec at a time (AgentRunLock). A person who writes
// in another chat of that agent meanwhile does not get a second slot: the
// send is accepted into that chat's durable queue (B4, chatqueue) and the
// chat is noted here as waiting for the agent. Each time the agent's last
// claim ends, every waiting chat tries to drain its queue; one wins the
// agent, the others go back to waiting for the next release. Each queued
// message runs in its own chat, in the order that chat queued it.
//
// The note is process-local. The queued rows are durable; after a restart
// they are paused like every queued message and "Send now" starts them.

// waitInMailbox notes chatID as waiting for agentID.
func (b *Bridge) waitInMailbox(agentID, chatID string) {
	if agentID == "" || chatID == "" {
		return
	}
	b.mailboxMu.Lock()
	defer b.mailboxMu.Unlock()
	if b.mailbox == nil {
		b.mailbox = map[string][]string{}
		b.mailboxChatOf = map[string]string{}
	}
	if prev, ok := b.mailboxChatOf[chatID]; ok {
		if prev == agentID {
			return
		}
		b.removeMailboxChatLocked(prev, chatID)
	}
	b.mailbox[agentID] = append(b.mailbox[agentID], chatID)
	b.mailboxChatOf[chatID] = agentID
}

// leaveMailbox forgets chatID once its queue holds nothing to start.
func (b *Bridge) leaveMailbox(chatID string) {
	b.mailboxMu.Lock()
	defer b.mailboxMu.Unlock()
	if agentID, ok := b.mailboxChatOf[chatID]; ok {
		b.removeMailboxChatLocked(agentID, chatID)
	}
}

func (b *Bridge) removeMailboxChatLocked(agentID, chatID string) {
	delete(b.mailboxChatOf, chatID)
	chats := b.mailbox[agentID]
	for i, c := range chats {
		if c == chatID {
			chats = append(chats[:i:i], chats[i+1:]...)
			break
		}
	}
	if len(chats) == 0 {
		delete(b.mailbox, agentID)
	} else {
		b.mailbox[agentID] = chats
	}
}

// mailboxAgentOf is the agent chatID waits for, "" when it waits for none.
func (b *Bridge) mailboxAgentOf(chatID string) string {
	b.mailboxMu.Lock()
	defer b.mailboxMu.Unlock()
	return b.mailboxChatOf[chatID]
}

// wakeAgentMailbox runs after agentID's last claim ended: every waiting chat
// tries to start its next queued message. A chat stays noted until its queue
// has nothing to start (drainQueue), so a wake that finds the chat still
// busy loses nothing.
func (b *Bridge) wakeAgentMailbox(agentID string) {
	if b.queue == nil {
		return
	}
	b.mailboxMu.Lock()
	chats := append([]string(nil), b.mailbox[agentID]...)
	b.mailboxMu.Unlock()
	for _, chatID := range chats {
		go b.drainQueue(chatID)
	}
}

// WakeAgentMailbox tells the mailbox that agentID may have become free. It
// is idempotent, non-blocking and safe from any goroutine.
func (b *Bridge) WakeAgentMailbox(agentID string) { b.wakeAgentMailbox(agentID) }

// wakeChatIfAgentFree starts chatID's queue when its agent is already free,
// covering a release that happened before the chat could be started. An
// agent whose ledger slot is still held is not free: the ledger wakes the
// mailbox when that attempt ends (ledger_admission.go).
func (b *Bridge) wakeChatIfAgentFree(agentID, chatID string) {
	if b.queue == nil || agentID == "" || b.agentRunLock.InFlight(agentID) || !b.ledgerAdmitsChat(context.Background(), agentID, chatID) {
		return
	}
	go b.drainQueue(chatID)
}
