package main

// `crewship run|ask --queue-if-busy` (Chat v5 B4, the opt-in mailbox).
//
// Without the flag a send to a busy agent bounces with agent_busy, as it
// always has. With it the send carries queue_if_busy; a busy agent then
// answers with a private message_queued frame and the message waits in the
// chat's durable queue until the agent is free. The CLI keeps the socket open
// and prints the answer when the queued message runs.
//
// The session channel carries the busy run's frames too (text, done), so the
// wait has to tell them apart from this send's own. queueWait does that
// before the ordinary stream loop sees anything:
//
//   - until the server decides about the send, frames are held back;
//   - message_queued drops them (they belonged to the busy run) and starts
//     the queued wait, in which every frame is dropped until the saved echo
//     of this queue item (user_message with metadata.queue_item_id);
//   - any frame that shows the send ran or was refused at once releases the
//     held frames to the stream loop unchanged; that includes an error or
//     done of a run that began after the send (a refusal before the user
//     turn was saved has no echo).
//
// While the message is queued, Ctrl-C and --timeout end the wait but not the
// message: it stays queued, and the error says how to remove it. Ctrl-C does
// NOT send cancel_message then, because that would stop whatever run this
// person has in the chat, which is not this message.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/crewship-ai/crewship/internal/cli"
	wsproto "github.com/crewship-ai/crewship/internal/ws"
)

// runQueueIfBusy and runQueueTimeout are set by `run` / `ask` for the
// duration of one command (cleared by the caller's defer), like
// runMessageExtras.
var (
	runQueueIfBusy  bool
	runQueueTimeout time.Duration
	// runClientMessageID is `run --client-message-id`: the send's own id,
	// so a retry of the same command never runs the message twice.
	runClientMessageID string
	// runExistingChat: the send goes to a chat that may already be working, so
	// the wait below keeps that run's answer out of this command's output.
	runExistingChat bool
)

// setRunQueueIfBusy sets the queue mode for one command; timeoutSecs > 0
// bounds the wait in the queue.
func setRunQueueIfBusy(on bool, timeoutSecs int) {
	runQueueIfBusy = on
	runQueueTimeout = 0
	if on && timeoutSecs > 0 {
		runQueueTimeout = time.Duration(timeoutSecs) * time.Second
	}
}

// queueRemovedGrace is how long a queued message may be missing from the
// queue before the wait decides it was removed rather than started: the
// server takes an item off the queue just before it broadcasts the item's
// saved echo. A var so tests can shorten it.
var queueRemovedGrace = 5 * time.Second

// queuedWaitError ends a queued wait without an answer. The message itself
// stays queued unless Reason is "removed".
type queuedWaitError struct {
	ChatID string
	ItemID string
	// MessageID instead of ItemID: a saved message that waits (run_kept.go).
	MessageID string
	Reason    string // interrupted · timeout · removed · closed · undecided
	Timeout   time.Duration
	Cause     error
}

func (e *queuedWaitError) Error() string {
	if e.MessageID != "" {
		return e.keptText()
	}
	stays := fmt.Sprintf("message %s stays queued in chat %s; remove it with `crewship chat queue remove %s %s`, or follow it with `crewship chat stream %s`",
		e.ItemID, e.ChatID, e.ChatID, e.ItemID, e.ChatID)
	switch e.Reason {
	case "interrupted":
		return "stopped waiting: " + stays
	case "timeout":
		return fmt.Sprintf("no answer within %s: %s", e.Timeout, stays)
	case "closed":
		return fmt.Sprintf("connection closed while waiting (%v): %s", e.Cause, stays)
	case "removed":
		return fmt.Sprintf("queued message %s left chat %s's queue without running (removed?)", e.ItemID, e.ChatID)
	}
	return fmt.Sprintf("the server did not say whether the message ran or was queued; check `crewship chat queue list %s`", e.ChatID)
}

func (e *queuedWaitError) Unwrap() error { return e.Cause }

type queueRead struct {
	msg *cli.WSMessage
	err error
}

// queueWait reads one send's frames ahead of the stream loop. newQueueWait
// does not read; awaitTurn starts the reader.
type queueWait struct {
	src     chatEventSource
	chatID  string
	timeout time.Duration
	quiet   bool
	// sendID is the client message id this send carries. The server names it
	// in the saved echo, and in an error that came before the message was
	// saved, which tells this send from another one in the same chat.
	sendID string
	// interrupt ends the wait; nil installs a SIGINT/SIGTERM handler for
	// the duration of awaitTurn.
	interrupt <-chan os.Signal

	itemID   string
	position int
	paused   bool
	held     string
	// runBegun: a run_begin on this chat arrived while the send was
	// undecided, so the run it opened is most likely this send's own.
	runBegun bool
	// waited is the time earlier waits of this send took from timeout.
	waited time.Duration

	reads   chan queueRead
	done    chan struct{}
	pending []queueRead
}

func newQueueWait(src chatEventSource, chatID string, timeout time.Duration, quiet bool) *queueWait {
	return &queueWait{src: src, chatID: chatID, timeout: timeout, quiet: quiet, sendID: runClientMessageID, done: make(chan struct{})}
}

// nameThisSend gives the send its own id unless the person chose one. The
// returned func takes it back.
func nameThisSend() func() {
	if runClientMessageID != "" {
		return func() {}
	}
	runClientMessageID = "cli-" + uuid.NewString()
	return func() { runClientMessageID = "" }
}

// close stops the reader goroutine (it exits after its current read).
func (w *queueWait) close() {
	select {
	case <-w.done:
	default:
		close(w.done)
	}
}

func (w *queueWait) start() {
	w.reads = make(chan queueRead)
	go func() {
		for {
			msg, err := w.src.ReadMessage()
			select {
			case w.reads <- queueRead{msg, err}:
			case <-w.done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
}

// awaitTurn returns once this send's own frames begin: it ran at once, was
// refused, or its queued turn started. The returned source replays the
// frames held back and then continues the socket.
func (w *queueWait) awaitTurn() (chatEventSource, error) {
	w.start()
	interrupt := w.interrupt
	if interrupt == nil {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(sig)
		interrupt = sig
	}
	deadline, stopDeadline := w.startWaiting()
	defer stopDeadline()
	var grace <-chan time.Time
	var graceTimer *time.Timer
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()
	for {
		select {
		case <-interrupt:
			if w.itemID == "" {
				return nil, &queuedWaitError{ChatID: w.chatID, Reason: "undecided"}
			}
			return nil, &queuedWaitError{ChatID: w.chatID, ItemID: w.itemID, Reason: "interrupted"}
		case <-deadline:
			if w.itemID == "" {
				return nil, &queuedWaitError{ChatID: w.chatID, Reason: "undecided"}
			}
			return nil, &queuedWaitError{ChatID: w.chatID, ItemID: w.itemID, Reason: "timeout", Timeout: w.timeout}
		case <-grace:
			return nil, &queuedWaitError{ChatID: w.chatID, ItemID: w.itemID, Reason: "removed"}
		case r := <-w.reads:
			if w.itemID == "" {
				if r.err != nil {
					// Let the stream loop report the dropped socket as it
					// always has.
					w.pending = append(w.pending, r)
					return w.replay(), nil
				}
				if accepted, ok := w.messageAccepted(r.msg); ok {
					return nil, accepted
				}
				if item, pos, ok := w.messageQueued(r.msg); ok {
					w.itemID, w.position = item, pos
					w.pending = nil
					w.printf("%s[queued]%s the agent is busy; your message waits in the queue%s and runs when it is free. Ctrl-C stops waiting, not the message.\n",
						cli.Yellow, cli.Reset, positionText(pos))
					continue
				}
				if refusedFrame(r.msg) {
					// Nothing of this send ran: what was held back is another
					// run's answer.
					w.pending = []queueRead{r}
					return w.replay(), nil
				}
				w.pending = append(w.pending, r)
				if w.decidedDirect(r.msg) {
					return w.replay(), nil
				}
				continue
			}
			if r.err != nil {
				return nil, &queuedWaitError{ChatID: w.chatID, ItemID: w.itemID, Reason: "closed", Cause: r.err}
			}
			if w.isOwnTurn(r.msg) {
				w.printf("%s[running]%s your queued message is running now\n", cli.Dim, cli.Reset)
				w.pending = []queueRead{r}
				return w.replay(), nil
			}
			if present, ok := w.observeQueue(r.msg); ok {
				switch {
				case present && graceTimer != nil:
					graceTimer.Stop()
					graceTimer, grace = nil, nil
				case !present && graceTimer == nil:
					graceTimer = time.NewTimer(queueRemovedGrace)
					grace = graceTimer.C
				}
			}
			// Anything else on the channel belongs to another run.
		}
	}
}

// startWaiting bounds one wait by what is left of the timeout, which counts
// only the time this send waits. done ends the count; a nil deadline never fires.
func (w *queueWait) startWaiting() (deadline <-chan time.Time, done func()) {
	if w.timeout <= 0 {
		return nil, func() {}
	}
	began := time.Now()
	t := time.NewTimer(w.timeout - w.waited)
	return t.C, func() {
		t.Stop()
		w.waited += time.Since(began)
	}
}

func (w *queueWait) printf(format string, args ...any) {
	if !w.quiet {
		fmt.Fprintf(os.Stderr, format, args...)
	}
}

func positionText(pos int) string {
	if pos > 0 {
		return fmt.Sprintf(" (position %d)", pos)
	}
	return ""
}

// messageQueued parses this chat's private message_queued frame.
func (w *queueWait) messageQueued(msg *cli.WSMessage) (string, int, bool) {
	if msg == nil || msg.Type != wsproto.MessageQueuedFrameType {
		return "", 0, false
	}
	var p struct {
		SessionID string `json:"session_id" yaml:"session_id"`
		ItemID    string `json:"item_id" yaml:"item_id"`
		Position  int    `json:"position" yaml:"position"`
	}
	if json.Unmarshal(msg.Payload, &p) != nil || p.ItemID == "" {
		return "", 0, false
	}
	if p.SessionID != "" && p.SessionID != w.chatID {
		return "", 0, false
	}
	return p.ItemID, p.Position, true
}

// sendAlreadyAccepted ends a wait whose send repeated a client message id
// the server had already accepted in this chat and that no longer waits in
// the queue: nothing ran now. It is an outcome, not a failure
// (alreadyAcceptedOutcome).
type sendAlreadyAccepted struct {
	ChatID          string `json:"chat_id" yaml:"chat_id"`
	ClientMessageID string `json:"client_message_id,omitempty" yaml:"client_message_id,omitempty"`
	Status          string `json:"status" yaml:"status"`
	MessageID       string `json:"message_id,omitempty" yaml:"message_id,omitempty"`
	ItemID          string `json:"item_id,omitempty" yaml:"item_id,omitempty"`
}

func (e *sendAlreadyAccepted) Error() string {
	return fmt.Sprintf("message %q was already accepted in chat %s (%s)", e.ClientMessageID, e.ChatID, e.Status)
}

// messageAccepted parses this chat's private message_accepted frame.
func (w *queueWait) messageAccepted(msg *cli.WSMessage) (*sendAlreadyAccepted, bool) {
	if msg == nil || msg.Type != wsproto.MessageAcceptedFrameType {
		return nil, false
	}
	var p struct {
		SessionID       string `json:"session_id" yaml:"session_id"`
		ClientMessageID string `json:"client_message_id" yaml:"client_message_id"`
		Status          string `json:"status" yaml:"status"`
		MessageID       string `json:"message_id" yaml:"message_id"`
		ItemID          string `json:"item_id" yaml:"item_id"`
	}
	if json.Unmarshal(msg.Payload, &p) != nil || (p.SessionID != "" && p.SessionID != w.chatID) {
		return nil, false
	}
	return &sendAlreadyAccepted{ChatID: w.chatID, ClientMessageID: p.ClientMessageID, Status: p.Status, MessageID: p.MessageID, ItemID: p.ItemID}, true
}

// alreadyAcceptedOutcome reports a wait that ended because the send was a
// repeat: done is true, and the command ends with err (nil, after saying
// what the original became, unless the original was removed).
func alreadyAcceptedOutcome(waitErr error, chatID string, quiet bool) (done bool, err error) {
	var accepted *sendAlreadyAccepted
	if !errors.As(waitErr, &accepted) {
		return false, nil
	}
	if accepted.Status == wsproto.AcceptedStatusRemoved {
		return true, fmt.Errorf("message %q was accepted earlier as queue item %s and removed before it ran; send it with a new --client-message-id to run it", accepted.ClientMessageID, accepted.ItemID)
	}
	if !quiet {
		fmt.Fprintf(os.Stderr, "%s[already accepted]%s this message was sent earlier (message %s); nothing ran again. Follow the chat with `crewship chat stream %s`.\n",
			cli.Yellow, cli.Reset, accepted.MessageID, chatID)
	}
	return true, nil
}

// validCLIClientMessageID is the server's client_message_id rule.
func validCLIClientMessageID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == ':', r == '-':
		default:
			return false
		}
	}
	return true
}

// refusedFrame reports a frame that says this send did not run at all.
func refusedFrame(msg *cli.WSMessage) bool {
	if _, ok := sendRefused(msg); ok {
		return true
	}
	event, err := cli.ParseChatEvent(msg)
	return err == nil && event != nil && event.Type == wsproto.AgentBusyEventType
}

// decidedDirect reports a frame that shows the send was not queued: its own
// saved echo, a refusal, or the start of a build it was parked behind. The
// busy run's own frames (text, tool calls, done) do not decide anything.
//
// A send the server refuses before it saves the user turn (an unavailable
// Page, conflicting_intent, an artifact that is not available, ...) has no
// echo: it opens a run on the channel (run_begin) and streams error and
// done. An error or done therefore decides once a run_begin arrived while
// the send was undecided. A busy run in the chat began before this command
// subscribed, so its error or done does not count; neither does a run that
// another queued item opens (its echo carries a foreign queue_item_id).
func (w *queueWait) decidedDirect(msg *cli.WSMessage) bool {
	if _, ok := cli.CloseReason(msg); ok {
		return true
	}
	if msg != nil && msg.Type == "run_begin" && (msg.Channel == "" || msg.Channel == "session:"+w.chatID) {
		w.runBegun = true
		return false
	}
	event, err := cli.ParseChatEvent(msg)
	if err != nil || event == nil {
		return false
	}
	if id := metaStr(eventMeta(event.Metadata), "client_message_id"); id != "" && w.sendID != "" {
		if id != w.sendID {
			// Another send in this chat: its run is not this command's.
			w.runBegun = false
			return false
		}
		w.dropEarlierRuns()
		return true
	}
	switch event.Type {
	case "user_message":
		// Another queued item starting carries its own queue_item_id.
		if metaStr(eventMeta(event.Metadata), "queue_item_id") != "" {
			w.runBegun = false
			return false
		}
		return true
	case wsproto.AgentBusyEventType, "ask_submission_error", wsproto.CrewProvisioningEventType:
		return true
	case "error", "done":
		return w.runBegun
	}
	return false
}

// dropEarlierRuns forgets what was held back before the run that this send
// opened: it is the end of another run.
func (w *queueWait) dropEarlierRuns() {
	for i := len(w.pending) - 1; i >= 0; i-- {
		if msg := w.pending[i].msg; msg != nil && msg.Type == "run_begin" {
			w.pending = w.pending[i:]
			return
		}
	}
}

// isOwnTurn is the saved echo of this queue item: its run starts now.
func (w *queueWait) isOwnTurn(msg *cli.WSMessage) bool {
	event, err := cli.ParseChatEvent(msg)
	if err != nil || event == nil || event.Type != "user_message" {
		return false
	}
	return metaStr(eventMeta(event.Metadata), "queue_item_id") == w.itemID
}

// observeQueue reads a queue_updated snapshot of this chat: whether the item
// is still queued, with a notice when its position or pause changes.
func (w *queueWait) observeQueue(msg *cli.WSMessage) (present, ok bool) {
	if msg == nil || msg.Type != wsproto.QueueUpdatedEventType || (msg.Channel != "" && msg.Channel != "session:"+w.chatID) {
		return false, false
	}
	var q chatQueueState
	if json.Unmarshal(msg.Payload, &q) != nil {
		return false, false
	}
	for _, it := range q.Items {
		if it.ID != w.itemID {
			continue
		}
		if it.Position != w.position && it.Position > 0 {
			w.position = it.Position
			w.printf("%s[queued]%s now at position %d\n", cli.Dim, cli.Reset, it.Position)
		}
		paused := it.State == "paused"
		if paused && !w.paused {
			why := ""
			if it.NotRunReason != "" {
				why = " (" + sanitizeTerminal(it.NotRunReason) + ")"
			}
			w.printf("%s[queue paused]%s your message waits%s; run `crewship chat queue send-now %s %s` to continue\n",
				cli.Yellow, cli.Reset, why, w.chatID, w.itemID)
		}
		w.paused = paused
		if q.HeldReason != "" && q.HeldReason != w.held {
			w.printf("%s[queue held]%s %s\n", cli.Yellow, cli.Reset, queueHeldText(q.HeldReason))
		}
		w.held = q.HeldReason
		return true, true
	}
	return false, true
}

func queueHeldText(reason string) string {
	if reason == "model_credential_missing" {
		return "a message in this chat waits for a model credential; the queue runs after it"
	}
	if why, ok := chatQueueHeldText[reason]; ok {
		return why
	}
	return "the queue is held: " + sanitizeTerminal(reason)
}

// replay hands the held frames, then the live socket, to the stream loop.
func (w *queueWait) replay() chatEventSource {
	held := w.pending
	w.pending = nil
	return &queueReplaySource{held: held, reads: w.reads, done: w.done}
}

type queueReplaySource struct {
	held  []queueRead
	reads <-chan queueRead
	done  <-chan struct{}
	kept  bool
}

// ReadMessage ends the source after the frame that says the message waits:
// what follows is for awaitKept, and a reader that is a frame ahead would
// lose it.
func (s *queueReplaySource) ReadMessage() (*cli.WSMessage, error) {
	if s.kept {
		return nil, io.EOF
	}
	msg, err := s.read()
	if err == nil {
		if event, perr := cli.ParseChatEvent(msg); perr == nil {
			_, s.kept = keptFrame(event)
		}
	}
	return msg, err
}

func (s *queueReplaySource) read() (*cli.WSMessage, error) {
	if len(s.held) > 0 {
		r := s.held[0]
		s.held = s.held[1:]
		return r.msg, r.err
	}
	select {
	case r := <-s.reads:
		return r.msg, r.err
	case <-s.done:
		return nil, fmt.Errorf("stream closed")
	}
}
