package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// heldLedger is a ledger whose agent (or chat) is held by a work item parked
// for reconciliation after a restart.
type heldLedger struct {
	admission work.ChatAdmission
	hold      *work.ReconciliationHold
}

func (l heldLedger) HostChatAdmission(context.Context, string, string) (work.ChatAdmission, error) {
	return l.admission, nil
}

func (l heldLedger) AgentReconciliationHold(context.Context, string) (*work.ReconciliationHold, error) {
	return l.hold, nil
}

func (l heldLedger) SessionReconciliationHold(context.Context, string) (*work.ReconciliationHold, error) {
	return l.hold, nil
}

var parkedTurn = &work.ReconciliationHold{WorkID: "work-parked", SessionID: "chat-old", HostChat: true, RunID: "run-old", Reason: "lease expired in runtime phase confirmed"}

// A new chat whose agent is held by a turn the server lost track of is told
// what holds it and how to end it, not to wait until the agent is free.
func TestReconciliationHold_AgentBusyRefusalNamesTheWorkItem(t *testing.T) {
	b, _, _, _, conv := queueBridge(t, queueChatInfo())
	b.SetChatLedger(heldLedger{admission: work.ChatAdmission{AgentBusy: true}, hold: parkedTurn})

	err := b.HandleChatMessage(context.Background(), "user-1", queueChat, "hello", func(ws.ChatEvent) {})
	var kept *ws.MessageNotRun
	if !errors.As(err, &kept) || kept.Code != "agent_busy" || !errors.Is(err, ws.ErrAgentBusy) {
		t.Fatalf("send to a held agent: %v, want the kept agent_busy refusal", err)
	}
	var held *ws.HeldForReconciliation
	if !errors.As(err, &held) || held.WorkID != "work-parked" {
		t.Fatalf("refusal %v does not name the holding work item", err)
	}
	for _, text := range []string{held.Notice, notRunNote(t, conv, queueChat)} {
		for _, want := range []string{"work item work-parked", "crewship work get work-parked", "crewship chat stop chat-old"} {
			if !strings.Contains(text, want) {
				t.Errorf("%q is missing %q", text, want)
			}
		}
		if strings.Contains(text, "once the agent is free") {
			t.Errorf("%q still asks the person to wait for a held agent", text)
		}
	}
}

// Without a hold the refusal stays the plain busy one.
func TestReconciliationHold_PlainBusyAgentKeepsBusyText(t *testing.T) {
	b, _, _, _, conv := queueBridge(t, queueChatInfo())
	b.SetChatLedger(heldLedger{admission: work.ChatAdmission{AgentBusy: true}})

	err := b.HandleChatMessage(context.Background(), "user-1", queueChat, "hello", func(ws.ChatEvent) {})
	var held *ws.HeldForReconciliation
	if errors.As(err, &held) {
		t.Fatalf("busy agent without a hold reported as held: %v", err)
	}
	if note := notRunNote(t, conv, queueChat); note != notRunAgentBusyReason {
		t.Fatalf("not-run note = %q, want the agent busy reason", note)
	}
}

// A chat whose own previous turn is parked says so and names the commands,
// instead of "send it again shortly".
func TestReconciliationHold_SessionBusyNamesTheWorkItem(t *testing.T) {
	info := baseInfo()
	info.HumanAuthority = &chataudience.Receipt{UserID: "user-1", ChatID: "sess-held", WorkspaceID: info.WorkspaceID, AgentID: info.AgentID, MemberID: "m-user-1", MemberRevision: 1, ChatRevision: 1, ChatGeneration: "g"}
	resolver := &capResolver{info: info, createRunErr: fmt.Errorf("create run: %w", ErrChatCapacityUnavailable)}
	ctr := &scriptedContainer{agentExecErr: errors.New("exec must not be reached")}
	b := testBridgeWithContainer(t, resolver, ctr)
	hold := *parkedTurn
	hold.SessionID = "sess-held"
	b.SetChatLedger(heldLedger{admission: work.ChatAdmission{SessionBusy: true}, hold: &hold})
	var events []ws.ChatEvent
	err := b.HandleChatMessage(context.Background(), "user-1", "sess-held", "hi", func(e ws.ChatEvent) { events = append(events, e) }, ledgerQueueOptIn)
	var notRun *ws.MessageNotRun
	if !errors.As(err, &notRun) || notRun.Code != notRunSessionBusyCode {
		t.Fatalf("session held: %v, want a kept %s refusal", err, notRunSessionBusyCode)
	}
	// The message still starts the crew: that is what finishes a stop nobody
	// ends any more, and with it what holds the turn, without leaving the chat.
	ctr.mu.Lock()
	starts := len(ctr.ensureCfgs)
	ctr.mu.Unlock()
	if starts != 1 {
		t.Errorf("crew starts = %d, want 1", starts)
	}
	var errEvent ws.ChatEvent
	for _, e := range events {
		if e.Type == "error" {
			errEvent = e
		}
	}
	meta, _ := errEvent.Metadata.(map[string]any)
	if meta["work_id"] != "work-parked" || meta["status"] != "not_run" {
		t.Fatalf("error event metadata = %#v, want the work id", meta)
	}
	for _, want := range []string{"previous turn in this chat", "crewship work get work-parked", "crewship chat stop sess-held"} {
		if !strings.Contains(errEvent.Content, want) {
			t.Errorf("event %q is missing %q", errEvent.Content, want)
		}
	}
}

// Background work parked for reconciliation cannot be stopped as a chat: the
// hint names `work get` and resolving it.
func TestHeldNoticeForBackgroundWork(t *testing.T) {
	got := heldNotice(&work.ReconciliationHold{WorkID: "w-bg"}, "user-1", false, false)
	if !strings.Contains(got, "crewship work get w-bg") || strings.Contains(got, "chat stop") || strings.HasPrefix(got, "Your message was saved") {
		t.Fatalf("background hold notice = %q", got)
	}
}

func TestRuntimeStartCause(t *testing.T) {
	cases := map[string]string{
		"ensure team runtime: dial tcp: lookup docker-socket-proxy on 127.0.0.11:53: no such host": "host name does not resolve",
		"Cannot connect to the Docker daemon at unix:///var/run/docker.sock":                       "container runtime socket",
		"container create: write /var/lib/docker/x: no space left on device":                       "disk is full",
		"container start: dial tcp 10.0.0.2:2375: connect: connection refused":                     "refused the connection",
		"ensure image: pull registry.example/crew:1: context deadline exceeded":                    "image could not be pulled in time",

		`native agent CLI probe could not start: exec create: Post "http://%2Frun%2Fuser%2F1000%2Fpodman%2Fpodman.sock/v1.41/containers/abc/exec": context deadline exceeded`: "did not answer in time",

		"failed to connect to the docker API at unix:///run/podman/podman.sock; check if the path is correct and if the daemon is running: dial unix /run/podman/podman.sock: connect: no such file or directory": "container runtime socket",

		// A container that is still stopping is not a runtime that is silent,
		// also when the caller's own deadline ended the wait.
		"ensure team runtime: crew runtime 0123456789ab is still stopping, try again once it has stopped":                            "still stopping",
		"ensure team runtime: crew runtime 0123456789ab is still stopping, try again once it has stopped: context deadline exceeded": "still stopping",

		// A socket this user may not open belongs to a runtime that runs.
		"permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock: dial unix /var/run/docker.sock: connect: permission denied": "denied permission",

		"something odd happened": "",
	}
	for raw, want := range cases {
		got := runtimeStartCause(errors.New(raw))
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("runtimeStartCause(%q) = %q, want %q", raw, got, want)
		}
		if strings.Contains(got, "docker-socket-proxy") || strings.Contains(got, "127.0.0.11") {
			t.Errorf("cause %q leaks daemon text", got)
		}
	}
}

// The chat names a short reason and the journal command; the journal entry
// keeps the redacted error, so the place the message points to is not empty.
func TestRuntimeStartFailureReachesChatAndJournal(t *testing.T) {
	err := errors.New("ensure team runtime: dial tcp: lookup docker-socket-proxy: no such host; token sk-ant-api03-" + strings.Repeat("a", 90))
	code, msg := classifyCrewRuntimeError(err)
	cause := runtimeStartCause(err)
	msg = withRuntimeStartCause(msg, cause)
	if !strings.Contains(msg, "Reason: "+cause+".") || !strings.Contains(msg, "crewship journal --type agent.error") {
		t.Fatalf("chat message = %q", msg)
	}
	info := &ChatInfo{WorkspaceID: "ws-1", CrewID: "crew-1", AgentID: "agent-1"}
	e := runtimeStartJournalEntry(info, "chat-1", "msg-1", code, cause, err)
	if e.Type != "agent.error" || e.Severity != "error" || e.AgentID != "agent-1" || e.CrewID != "crew-1" || e.WorkspaceID != "ws-1" {
		t.Fatalf("journal entry = %+v", e)
	}
	text, _ := e.Payload["error"].(string)
	if !strings.Contains(text, "no such host") || strings.Contains(text, "sk-ant-api03-aaaa") {
		t.Fatalf("journal error text = %q, want the cause without the secret", text)
	}
	if e.Payload["reason"] != cause || e.Payload["reference"] != "msg-1" || e.Payload["phase"] != "runtime_start" || !strings.Contains(e.Summary, cause) {
		t.Fatalf("journal payload = %#v summary %q", e.Payload, e.Summary)
	}
	// A message that already names its cause (capacity, capability) is kept.
	if got := withRuntimeStartCause("The server is out of memory.", cause); got != "The server is out of memory." {
		t.Fatalf("message without the journal hint changed: %q", got)
	}
}

// The hint names only what its reader can run: the sender of the held turn
// may stop it, anyone else is told who can, and a restricted workflow's item,
// which only admins can read, names an admin instead of `work get`.
func TestHeldNoticeTellsHowToFreeAnAgentFromAnIssue(t *testing.T) {
	const advice = "stop the crew, wait until this work is closed"
	got := heldNotice(&work.ReconciliationHold{WorkID: "w-issue", Assignment: true}, "user-1", false, false)
	if !strings.Contains(got, "crewship work get w-issue") || !strings.Contains(got, advice) {
		t.Errorf("notice = %q", got)
	}
	if other := heldNotice(&work.ReconciliationHold{WorkID: "w-bg"}, "user-1", false, false); strings.Contains(other, advice) {
		t.Errorf("the end of the container does not close other work: %q", other)
	}
}

func TestHeldNoticeNamesOnlyCommandsTheReaderCanRun(t *testing.T) {
	turn := &work.ReconciliationHold{WorkID: "w1", SessionID: "c1", HostChat: true, AuthorizedBy: "author"}
	own := heldNotice(turn, "author", false, true)
	if !strings.Contains(own, "or stop it with `crewship chat stop c1`") {
		t.Errorf("author notice = %q", own)
	}
	other := heldNotice(turn, "someone-else", false, true)
	if strings.Contains(other, "or stop it with") || !strings.Contains(other, "The person who sent its message or a workspace admin can stop it with `crewship chat stop c1`") {
		t.Errorf("other member notice = %q", other)
	}
	restricted := heldNotice(&work.ReconciliationHold{WorkID: "w2", AdminOnly: true}, "member", false, false)
	if strings.Contains(restricted, "crewship work get") || !strings.Contains(restricted, "Ask a workspace admin") {
		t.Errorf("restricted notice = %q", restricted)
	}
	for _, n := range []string{own, other, restricted} {
		if strings.Contains(n, "will not free itself") {
			t.Errorf("notice %q promises the item never frees itself", n)
		}
	}
}
