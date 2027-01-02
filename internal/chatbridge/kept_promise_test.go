package chatbridge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/ws"
)

// buildQueue is a build queue that refuses every build (err) or takes the
// messages attached to one.
type buildQueue struct {
	mu       sync.Mutex
	err      error
	attached []PendingChatMessage
}

func (q *buildQueue) EnqueueForCrew(context.Context, string, string) (ProvisioningEnqueueResult, error) {
	if q.err != nil {
		return ProvisioningEnqueueResult{}, q.err
	}
	return ProvisioningEnqueueResult{Started: true}, nil
}

func (q *buildQueue) AttachPendingMessage(_ string, msg PendingChatMessage) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.attached = append(q.attached, msg)
	return true
}

// keptRuns writes what the run of a kept message leaves behind.
type keptRuns struct {
	started func(id string) string
	reply   func(id string)
}

var keptTexts = []string{"first question", "second question", "third question"}

// keptMessages saves three messages that wait for a model login, in a crew
// whose environment is not built yet, and returns their ids.
func keptMessages(t *testing.T, builds *buildQueue) (*Bridge, *queueResolver, *countingFailContainer, *conversation.Store, []string, keptRuns) {
	t.Helper()
	info := queueChatInfo()
	info.Credentials = nil
	info.DevcontainerConfig = `{"image":"x","features":{"ghcr.io/devcontainers/features/go:1":{}}}`
	b, store, resolver, ctr, conv, db := queueBridgeDB(t, info)
	b.SetProvisioningEnqueuer(builds)
	var ids []string
	for _, text := range keptTexts {
		var kept *ws.MessageNotRun
		err := b.HandleChatMessage(t.Context(), "user-1", queueChat, text, func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true})
		if !errors.As(err, &kept) || kept.Code != notRunCredentialCode {
			t.Fatalf("send without a credential: %v", err)
		}
		ids = append(ids, kept.MessageID)
	}
	if waits, _ := store.ChatWaits(t.Context(), queueChat); len(waits) != 3 {
		t.Fatalf("waits: %+v", waits)
	}
	// started records the run of id, as the server does before the agent works.
	started := func(id string) string {
		t.Helper()
		run := "run-" + id
		if _, err := db.ExecContext(t.Context(), `INSERT INTO journal_entries
		    (id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload)
		  VALUES (?,'ws','agent-1',?,'run.started','sidecar','start',json_object('chat_id',?,'trigger_message_id',?))`,
			"run-start:"+run, run, queueChat, id); err != nil {
			t.Fatal(err)
		}
		return run
	}
	// reply saves the answer of a run that id started.
	reply := func(id string) {
		t.Helper()
		run := started(id)
		if err := conv.Append(t.Context(), queueChat, conversation.Message{ID: "reply-" + id, Role: conversation.RoleAssistant, RunID: run, Content: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	return b, resolver, ctr, conv, ids, keptRuns{started, reply}
}

func addLogin(resolver *queueResolver) {
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = []orchestrator.Credential{claudeLoginCredential} })
}

func sweepUntilSettled(t *testing.T, b *Bridge) {
	t.Helper()
	waitFor(t, "the kept messages to settle", func() bool {
		b.SweepCredentialWaits(t.Context())
		waits, err := b.queue.ChatWaits(t.Context(), queueChat)
		return err == nil && len(waits) == 0 && !b.runInFlight(queueChat)
	})
}

// endedNotes returns the note that ended each message, and fails when one
// message has two.
func endedNotes(t *testing.T, conv *conversation.Store) map[string]string {
	t.Helper()
	msgs, err := conv.Read(context.Background(), queueChat, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	notes := map[string]string{}
	for _, m := range msgs {
		id, ok := strings.CutPrefix(m.ID, keptPromiseEndedPrefix)
		if !ok {
			continue
		}
		if notes[id] != "" {
			t.Fatalf("message %s has two closing notes", id)
		}
		notes[id] = m.Content
	}
	return notes
}

func requireEnded(t *testing.T, conv *conversation.Store, ids []string, reason string) {
	t.Helper()
	notes := endedNotes(t, conv)
	if len(notes) != len(ids) {
		t.Fatalf("closing notes %+v, want one for each of %d messages", notes, len(ids))
	}
	for i, id := range ids {
		if !strings.Contains(notes[id], keptTexts[i]) || !strings.Contains(notes[id], reason) || strings.Contains(notes[id], "credential") {
			t.Errorf("note of %q: %q", keptTexts[i], notes[id])
		}
		if n := userTurns(t, conv, keptTexts[i]); n != 1 {
			t.Errorf("%d turns of %q, want the saved one", n, keptTexts[i])
		}
	}
}

// Messages kept with "will be answered after that" whose environment cannot be
// built once the login is added must each say so, once, and never run.
func TestKeptMessages_RefusedBuildIsSaid(t *testing.T) {
	for name, restart := range map[string]bool{"same process": false, "after a restart": true} {
		t.Run(name, func(t *testing.T) {
			b, resolver, ctr, conv, ids, _ := keptMessages(t, &buildQueue{err: errors.New("no container runtime")})
			if restart {
				b.notRunRecorded.Clear()
			}
			addLogin(resolver)
			sweepUntilSettled(t, b)
			requireEnded(t, conv, ids, "environment could not be built. Send it again once that is fixed.")
			msgs, _ := conv.Read(t.Context(), queueChat, 0, 200)
			if len(msgs) != 9 {
				t.Errorf("%d saved turns, want 3 messages, 3 first notes and 3 closing notes", len(msgs))
			}
			if n := b.SweepCredentialWaits(t.Context()); n != 0 || ctr.starts.Load() != 0 {
				t.Fatalf("a closed message started again: swept %d, runs %d", n, ctr.starts.Load())
			}
		})
	}
}

// The build is queued but fails later: the wait is over by then, and the
// build's own report must reach the chat.
func TestKeptMessages_FailedBuildIsSaid(t *testing.T) {
	builds := &buildQueue{}
	b, resolver, _, conv, ids, _ := keptMessages(t, builds)
	addLogin(resolver)
	sweepUntilSettled(t, b)
	for range 2 {
		for _, msg := range builds.attached {
			b.RecordNotRun(t.Context(), msg.ChatID, msg.Opts.OriginalTriggerMessageID, "Your message was saved but could not run: the environment build failed.")
		}
	}
	requireEnded(t, conv, ids, "the environment build failed")
}

// The path that works stays as it was: every message goes to the build once,
// runs once after it, and gets no closing note.
func TestKeptMessages_BuiltEnvironmentRunsEachOnce(t *testing.T) {
	builds := &buildQueue{}
	b, resolver, ctr, conv, ids, runs := keptMessages(t, builds)
	addLogin(resolver)
	sweepUntilSettled(t, b)
	var got []string
	for _, msg := range builds.attached {
		got = append(got, msg.Opts.OriginalTriggerMessageID)
	}
	slices.Sort(got)
	want := slices.Sorted(slices.Values(ids))
	if !slices.Equal(got, want) {
		t.Fatalf("attached %v, want each of %v once", got, want)
	}
	if notes := endedNotes(t, conv); len(notes) != 0 || ctr.starts.Load() != 0 {
		t.Fatalf("before the build ended: notes %v, runs %d", notes, ctr.starts.Load())
	}
	// The environment is ready now.
	resolver.setInfo(func(i *ChatInfo) { i.DevcontainerConfig = "" })
	b.SetProvisioningEnqueuer(nil)
	for i, msg := range builds.attached {
		msg.Opts.HumanResume = true
		err := b.HandleChatMessage(t.Context(), msg.UserID, msg.ChatID, msg.Content, func(ws.ChatEvent) {}, msg.Opts)
		if n := ctr.starts.Load(); n != int32(i+1) {
			t.Fatalf("%d runs after message %d: %v", n, i+1, err)
		}
		// The next message runs although this one has its answer.
		runs.reply(msg.Opts.OriginalTriggerMessageID)
	}
	for _, text := range keptTexts {
		if n := userTurns(t, conv, text); n != 1 {
			t.Errorf("%d turns of %q", n, text)
		}
	}
}

// Only an answer to the message itself ends its promise. The first of three
// is answered; the other two must still be refused aloud or run.
func TestKeptMessages_AnswerToAnotherMessageDoesNotEndThem(t *testing.T) {
	t.Run("refused build", func(t *testing.T) {
		b, resolver, ctr, conv, ids, runs := keptMessages(t, &buildQueue{err: errors.New("no container runtime")})
		runs.reply(ids[0])
		addLogin(resolver)
		sweepUntilSettled(t, b)
		notes := endedNotes(t, conv)
		if len(notes) != 2 || notes[ids[1]] == "" || notes[ids[2]] == "" || ctr.starts.Load() != 0 {
			t.Fatalf("closing notes %v, runs %d, want notes of %v only", notes, ctr.starts.Load(), ids[1:])
		}
	})
	t.Run("ready environment", func(t *testing.T) {
		b, resolver, ctr, _, ids, runs := keptMessages(t, &buildQueue{})
		runs.reply(ids[0])
		resolver.setInfo(func(i *ChatInfo) { i.DevcontainerConfig = "" })
		b.SetProvisioningEnqueuer(nil)
		addLogin(resolver)
		sweepUntilSettled(t, b)
		if n := ctr.starts.Load(); n != 2 {
			t.Fatalf("%d runs, want the two unanswered messages", n)
		}
	})
}

// The server stopped while a kept message ran: nobody knows what the agent had
// done, so the restart must not run it again. Messages that never started
// still run, once each.
func TestKeptMessages_StartedBeforeRestartRunsNoSecondTime(t *testing.T) {
	for name, told := range map[string]bool{"nothing said": false, "end already told": true} {
		t.Run(name, func(t *testing.T) {
			b, resolver, ctr, conv, ids, runs := keptMessages(t, &buildQueue{})
			if ok, err := b.queue.ClaimWait(t.Context(), queueChat, ids[0]); err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
			run := runs.started(ids[0])
			if told {
				if err := conv.Append(t.Context(), queueChat, conversation.Message{ID: "msg_recovery_" + run, Role: conversation.RoleSystem, Content: "The result is unknown."}); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.queue.PauseAllAfterRestart(t.Context()); err != nil {
				t.Fatal(err)
			}
			b.notRunRecorded.Clear()
			resolver.setInfo(func(i *ChatInfo) { i.DevcontainerConfig = "" })
			b.SetProvisioningEnqueuer(nil)
			addLogin(resolver)
			sweepUntilSettled(t, b)
			if n := ctr.starts.Load(); n != 2 {
				t.Fatalf("%d runs, want only the two messages that never started", n)
			}
			note := endedNotes(t, conv)[ids[0]]
			if told != (note == "") || !told && !strings.Contains(note, "already started before the server restarted") {
				t.Fatalf("note of the started message: %q", note)
			}
		})
	}
}
