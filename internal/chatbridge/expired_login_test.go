package chatbridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/ws"
)

var expiredCodexLogin = orchestrator.ExpiredLogin{CredentialID: "cred-login-7", Name: "codex-login", Provider: "OPENAI", NeedsRelogin: true}

// A provider login the server could not renew is left out of the resolve.
// With no model credential left, the person's message is kept, the note
// says which login expired and how to fix it (by name, no internal ID), and
// a new login answers the message once.
func TestExpiredLogin_MessageKeptAndAnsweredAfterRelogin(t *testing.T) {
	info := queueChatInfo()
	info.Credentials = nil
	info.ExpiredLogins = []orchestrator.ExpiredLogin{expiredCodexLogin}
	b, store, resolver, ctr, conv := queueBridge(t, info)
	ctx := context.Background()
	var events []ws.ChatEvent
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "list the files", func(e ws.ChatEvent) { events = append(events, e) }, ws.ChatMessageOption{DeferOnMissingCredential: true})
	var kept *ws.MessageNotRun
	if !errors.As(err, &kept) || kept.Code != notRunCredentialCode {
		t.Fatalf("send with an expired login: %v", err)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a run started without a usable login")
	}
	if n := userTurns(t, conv, "list the files"); n != 1 {
		t.Fatalf("%d saved user turns, want the message kept", n)
	}
	var note *ws.ChatEvent
	for i := range events {
		if events[i].Type == "error" {
			note = &events[i]
		}
	}
	if note == nil {
		t.Fatalf("no note in the chat: %+v", events)
	}
	for _, want := range []string{`"codex-login" (OpenAI)`, "can no longer be renewed", "Log in to the provider again", "will be answered after that"} {
		if !strings.Contains(note.Content, want) {
			t.Errorf("note %q lacks %q", note.Content, want)
		}
	}
	if strings.Contains(note.Content, expiredCodexLogin.CredentialID) {
		t.Errorf("note text names the internal credential ID: %q", note.Content)
	}
	meta, _ := note.Metadata.(map[string]any)
	if meta["login_expired"] != true || meta["action"] != "relogin" || meta["waiting_for_credential"] != true {
		t.Fatalf("note metadata: %+v", meta)
	}
	if _, ok := meta["credential_ids"]; ok {
		t.Fatalf("the note shows credential IDs to every reader of the chat: %+v", meta)
	}
	// Still expired: the sweep leaves it waiting.
	if n := b.SweepCredentialWaits(ctx); n != 0 {
		t.Fatalf("swept %d while the login is still expired", n)
	}
	// A new login: the resolve delivers it again.
	resolver.setInfo(func(i *ChatInfo) {
		i.Credentials = []orchestrator.Credential{claudeLoginCredential}
		i.ExpiredLogins = nil
	})
	if n := b.SweepCredentialWaits(ctx); n != 1 {
		t.Fatalf("swept %d after the new login, want 1", n)
	}
	waitFor(t, "the kept message to run", func() bool {
		waits, _ := store.ChatWaits(ctx, queueChat)
		return len(waits) == 0 && !b.runInFlight(queueChat)
	})
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs, want exactly 1", got)
	}
}

// A send that cannot be kept starts nothing and says the same.
func TestExpiredLogin_UnkeepableSendSaysWhichLogin(t *testing.T) {
	info := queueChatInfo()
	info.Credentials = nil
	info.ExpiredLogins = []orchestrator.ExpiredLogin{expiredCodexLogin}
	var got ws.ChatEvent
	err := refuseMissingCredential(info, "OPENAI", func(e ws.ChatEvent) { got = e })
	if !errors.Is(err, ErrModelCredentialMissing) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(got.Content, `"codex-login" (OpenAI) has expired`) || !strings.Contains(got.Content, "Nothing was started") {
		t.Fatalf("text: %q", got.Content)
	}
	if meta, _ := got.Metadata.(map[string]any); meta["login_expired"] != true {
		t.Fatalf("metadata: %+v", got.Metadata)
	}
}

// Outside a kept send (no opt-in, a routine or an assignment) the
// orchestrator refuses the run with the same words.
func TestExpiredLogin_RunRefusalIsClassified(t *testing.T) {
	err := orchestrator.ExpiredLoginRefusal("CODEX_CLI", "OPENAI", "gpt-5", nil, []orchestrator.ExpiredLogin{expiredCodexLogin})
	if err == nil {
		t.Fatal("no refusal")
	}
	code, msg, meta := classifyAdapterExecError(err)
	if code != notRunCredentialCode || !strings.Contains(msg, "codex-login") || meta["login_expired"] != true {
		t.Fatalf("classified as %q %q %+v", code, msg, meta)
	}
}

// An agent paid by a ChatGPT login that also has an OpenAI API key must not
// switch to the key silently when the login expires: the message waits for a
// new login like one without any other credential.
func TestExpiredLogin_APIKeyDoesNotSilentlyReplaceTheLogin(t *testing.T) {
	info := queueChatInfo()
	info.CLIAdapter = "CODEX_CLI"
	info.LLMProvider = "OPENAI"
	info.Credentials = []orchestrator.Credential{{ID: "key-1", Type: "API_KEY", Provider: "OPENAI", EnvVarName: "OPENAI_API_KEY", PlainValue: "sk-test"}}
	info.ExpiredLogins = []orchestrator.ExpiredLogin{expiredCodexLogin}
	b, _, _, ctr, _ := queueBridge(t, info)
	err := b.HandleChatMessage(context.Background(), "user-1", queueChat, "list the files", func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true})
	var kept *ws.MessageNotRun
	if !errors.As(err, &kept) || kept.Code != notRunCredentialCode {
		t.Fatalf("send: %v, want the message kept waiting for a new login", err)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("the run started on the API key instead of the expired login")
	}
}
