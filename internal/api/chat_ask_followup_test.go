package api

import (
	"context"
	"testing"
)

type recordedAsk struct{ chat, escalation, user, question, answer string }

type fakeAskFollowuper struct{ calls []recordedAsk }

func (f *fakeAskFollowuper) AskAnswered(_ context.Context, chatID, escalationID, userID, question, answer string) error {
	f.calls = append(f.calls, recordedAsk{chatID, escalationID, userID, question, answer})
	return nil
}

// An answered ask_person question is handed to the chat once, with the
// question as the card shows it; a replayed answer and a plain question are
// not.
func TestAskPersonAnswerHandsFollowupToChatOnce(t *testing.T) {
	d := newAskPersonRig(t, askPersonTestMetadata)
	fake := &fakeAskFollowuper{}
	d.router.SetAskFollowup(fake)
	version := d.get(t).Decision.Source.Version
	if rr := d.answer(version, "choice-key", "Tomáš Krejčí"); rr.Code != 200 {
		t.Fatalf("answer %d %s", rr.Code, rr.Body.String())
	}
	if rr := d.answer(version, "choice-key", "Tomáš Krejčí"); rr.Code != 200 {
		t.Fatalf("replay %d %s", rr.Code, rr.Body.String())
	}
	if len(fake.calls) != 1 {
		t.Fatalf("%d hand-offs, want 1: %+v", len(fake.calls), fake.calls)
	}
	got := fake.calls[0]
	if got.chat != d.f.chat || got.escalation != d.id || got.user != d.f.user || got.question != "Who should call the 12 SME loans?" || got.answer != "Tomáš Krejčí" {
		t.Fatalf("hand-off %+v", got)
	}

	plain := newAskPersonRig(t, "")
	plainFake := &fakeAskFollowuper{}
	plain.router.SetAskFollowup(plainFake)
	if rr := plain.answer(plain.get(t).Decision.Source.Version, "plain-key", "Ask Petr"); rr.Code != 200 {
		t.Fatalf("plain answer %d %s", rr.Code, rr.Body.String())
	}
	if len(plainFake.calls) != 0 {
		t.Fatalf("a plain question was handed off: %+v", plainFake.calls)
	}
}
