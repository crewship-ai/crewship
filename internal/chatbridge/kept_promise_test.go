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

var keptTexts = []string{"first question", "second question", "third question"}

// keptMessages saves three messages that wait for a model login, in a crew
// whose environment is not built yet, and returns their ids.
func keptMessages(t *testing.T, builds *buildQueue) (*Bridge, *queueResolver, *countingFailContainer, *conversation.Store, []string) {
	t.Helper()
	info := queueChatInfo()
	info.Credentials = nil
	info.DevcontainerConfig = `{"image":"x","features":{"ghcr.io/devcontainers/features/go:1":{}}}`
	b, store, resolver, ctr, conv := queueBridge(t, info)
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
	return b, resolver, ctr, conv, ids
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
			b, resolver, ctr, conv, ids := keptMessages(t, &buildQueue{err: errors.New("no container runtime")})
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
	b, resolver, _, conv, ids := keptMessages(t, builds)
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
	b, resolver, ctr, conv, ids := keptMessages(t, builds)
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
	}
	for _, text := range keptTexts {
		if n := userTurns(t, conv, text); n != 1 {
			t.Errorf("%d turns of %q", n, text)
		}
	}
}
