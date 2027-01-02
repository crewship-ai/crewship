package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	wsproto "github.com/crewship-ai/crewship/internal/ws"
)

// A message sent with --queue-if-busy can be saved and still not start: its
// crew or the server has no free run place, or the agent's model credential is
// missing when its turn comes. The server says so with an `error` event, keeps
// the message and runs it on its own later. For the command that is one more
// wait, like the one in the queue (run_queue.go), not a failed agent.

// keptWaiting ends a read of a send whose message waits like that.
type keptWaiting struct {
	MessageID string
	Text      string
}

func (e *keptWaiting) Error() string { return e.Text }

// keptFrame reports the event that says the message waits and runs later. A
// message that was only saved, and has to be sent again, is not one.
func keptFrame(event *cli.ChatEventPayload) (*keptWaiting, bool) {
	if event == nil || event.Type != "error" {
		return nil, false
	}
	meta := eventMeta(event.Metadata)
	id := metaStr(meta, "message_id")
	if id == "" || (meta["waiting_for_place"] != true && meta["waiting_for_credential"] != true) {
		return nil, false
	}
	return &keptWaiting{MessageID: id, Text: sanitizeTerminal(event.Content)}, true
}

// awaitKept returns the source of the kept message's own run once it starts.
//
// Every queue_updated frame lists the chat's waiting messages. The one of this
// command turns to "starting" right before its run, and the next run_begin
// opens that run. One that is no longer listed without having started was taken
// back or refused.
func (w *queueWait) awaitKept(kept *keptWaiting) (chatEventSource, error) {
	w.printf("%s[queued]%s %s Ctrl-C stops waiting, not the message.\n", cli.Yellow, cli.Reset, kept.Text)
	interrupt := w.interrupt
	if interrupt == nil {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(sig)
		interrupt = sig
	}
	deadline, stopDeadline := w.startWaiting()
	defer stopDeadline()
	ended := func(reason string) *queuedWaitError {
		return &queuedWaitError{ChatID: w.chatID, MessageID: kept.MessageID, Reason: reason, Timeout: w.timeout}
	}
	var grace <-chan time.Time
	starting := false
	for {
		select {
		case <-interrupt:
			return nil, ended("interrupted")
		case <-deadline:
			return nil, ended("timeout")
		case <-grace:
			return nil, ended("removed")
		case r := <-w.reads:
			if r.err != nil {
				err := ended("closed")
				err.Cause = r.err
				return nil, err
			}
			if starting && r.msg != nil && r.msg.Type == "run_begin" && w.onThisChat(r.msg) {
				w.printf("%s[running]%s your message is running now\n", cli.Dim, cli.Reset)
				w.pending = []queueRead{r}
				return w.replay(), nil
			}
			state, listed, ok := w.keptState(r.msg, kept.MessageID)
			switch {
			case !ok:
				// Anything else on the channel belongs to another run.
			case listed:
				starting, grace = state == "starting", nil
			case grace == nil:
				grace = time.After(queueRemovedGrace)
			}
		}
	}
}

func (w *queueWait) onThisChat(msg *cli.WSMessage) bool {
	return msg.Channel == "" || msg.Channel == "session:"+w.chatID
}

// keptState reads messageID's state from a queue_updated frame of this chat.
func (w *queueWait) keptState(msg *cli.WSMessage, messageID string) (state string, listed, ok bool) {
	if msg == nil || msg.Type != wsproto.QueueUpdatedEventType || !w.onThisChat(msg) {
		return "", false, false
	}
	var q chatQueueState
	if json.Unmarshal(msg.Payload, &q) != nil {
		return "", false, false
	}
	for _, waits := range [][]chatQueueWait{q.PlaceWaits, q.CredentialWaits} {
		for _, wait := range waits {
			if wait.MessageID == messageID {
				return wait.State, true, true
			}
		}
	}
	return "", false, true
}

// keptText words the end of a wait for a kept message.
func (e *queuedWaitError) keptText() string {
	stays := fmt.Sprintf("the message is saved in chat %s and still runs on its own; take it back with `crewship chat stop %s`, or look at it with `crewship chat queue list %s`",
		e.ChatID, e.ChatID, e.ChatID)
	switch e.Reason {
	case "interrupted":
		return "stopped waiting: " + stays
	case "timeout":
		return fmt.Sprintf("no answer within %s: %s", e.Timeout, stays)
	case "closed":
		return fmt.Sprintf("connection closed while waiting (%v): %s", e.Cause, stays)
	}
	return fmt.Sprintf("the message saved in chat %s no longer waits and did not run (taken back?); see `crewship chat read %s`", e.ChatID, e.ChatID)
}
