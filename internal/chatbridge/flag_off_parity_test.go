package chatbridge

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"testing"

	"github.com/crewship-ai/crewship/internal/ws"
)

var msgIDPattern = regexp.MustCompile(`msg_[0-9]+_[0-9a-f]+`)

// flagOffEvents runs one classic send (no v5 opt-ins) to an agent with no
// model credential and returns what the client saw.
func flagOffEvents(t *testing.T, withQueue bool) ([]string, error, int32) {
	t.Helper()
	info := queueChatInfo()
	info.Credentials = nil
	var events []string
	record := func(e ws.ChatEvent) {
		meta, _ := json.Marshal(e.Metadata)
		// Generated message ids differ per run; the shape must not.
		meta = msgIDPattern.ReplaceAll(meta, []byte("msg_ID"))
		events = append(events, e.Type+"|"+e.Content+"|"+string(meta))
	}
	if withQueue {
		b, store, _, ctr, _ := queueBridge(t, info)
		err := b.HandleChatMessage(context.Background(), "user-1", queueChat, "hi", record)
		if waits, _ := store.ChatWaits(context.Background(), queueChat); len(waits) != 0 {
			t.Fatalf("a classic send recorded a credential wait: %+v", waits)
		}
		return events, err, ctr.starts.Load()
	}
	b, _, _, ctr, _ := queueBridge(t, info)
	b.queue = nil // the server before Chat v5: no queue, no waits
	err := b.HandleChatMessage(context.Background(), "user-1", queueChat, "hi", record)
	return events, err, ctr.starts.Load()
}

// B9 flag off: a classic client (no defer_on_missing_credential) sees exactly
// what it saw before the queue and credential waits existed — the same
// events, the same error, one attempted run, no wait.
func TestCredentialWait_FlagOffMatchesPreV5(t *testing.T) {
	before, errBefore, startsBefore := flagOffEvents(t, false)
	after, errAfter, startsAfter := flagOffEvents(t, true)
	if startsBefore != 1 || startsAfter != 1 {
		t.Fatalf("starts before %d after %d, want the single attempt both times", startsBefore, startsAfter)
	}
	var kept *ws.MessageNotRun
	if errors.As(errAfter, &kept) && kept.Code == notRunCredentialCode {
		t.Fatalf("the classic send was kept waiting for a credential: %v", errAfter)
	}
	if (errBefore == nil) != (errAfter == nil) || (errBefore != nil && errBefore.Error() != errAfter.Error()) {
		t.Fatalf("error changed: before %v after %v", errBefore, errAfter)
	}
	if len(before) != len(after) {
		t.Fatalf("event count changed: before %v\nafter %v", before, after)
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("event %d changed:\nbefore %s\nafter  %s", i, before[i], after[i])
		}
	}
}
