package main

// `crewship chat stop` and signal handling require a private cancel_result
// correlated to their request ID. A shared chat's ordinary done does not prove
// whose run finished or whether cancellation caused its end.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	wsproto "github.com/crewship-ai/crewship/internal/ws"
)

// chatStopDefaultWait matches the web chat's own patience for a delivery
// confirmation (use-chat.ts, 30 s), so the two surfaces give up together.
const chatStopDefaultWait = 30 * time.Second

// chatStopAnswerWait bounds how long a stop without --wait waits to hear that
// the server took it. A server answers at once, except for a reply that a
// restart left behind: ending that one may take it 15 s, and only then does it
// answer. A server without cancel confirmation never does.
const chatStopAnswerWait = 20 * time.Second

var chatStopCmd = &cobra.Command{
	Use:   "stop <chat-id>",
	Short: "Stop the agent run you started in a chat session",
	Long: `Ask the server to cancel the run in flight on a chat session — the CLI
equivalent of the chat's Stop button. This targets ordinary human chat sends;
native Craft and Mooring tasks use their separate task cancellation controls.

The cancel is scoped to you: it stops a run you started on this chat, from any
terminal or browser tab, and is ignored for a run another member started. When
nothing runs, your waiting messages in this chat do not start on their own any
more. Those saved in the chat are taken back. Those in its queue are paused: run
them with "crewship chat queue send-now" or remove them with "crewship chat queue
remove".

Without --wait the command returns as soon as the server has taken the stop,
or says that nothing was running. It exits non-zero when the server did not take
the stop: it is restarting, the connection was lost, no answer came within 20
seconds, or the run in progress is not yours to stop. With --wait it stays
connected until the server confirms cancellation of your exact request, and
exits non-zero if no confirmation arrives within --timeout.

Confirmation needs a server with cancel confirmation (cancel_accepted /
cancel_result). Against an older server, once the run's done arrives without
an acknowledgement the command reports "run ended; cancellation not confirmed
by server" and exits 10.

A stop ends only the chat's own agent. Agents it handed work to go on; the
command names those still working or waiting to start. Stop one of them with
"crewship chat stop-handed".

Examples:
  crewship chat stop c_abc123
  crewship chat stop c_abc123 --wait
  crewship chat stop c_abc123 --wait --timeout 2m --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		wait, _ := cmd.Flags().GetBool("wait")
		timeout, _ := cmd.Flags().GetDuration("timeout")
		if timeout <= 0 {
			timeout = chatStopDefaultWait
		}
		// A restricted member's chat has no socket: its run is stopped over
		// HTTP, and the server answers once the run has ended.
		restricted, err := restrictedChatProfile(client, chatID)
		if err != nil {
			return err
		}
		if restricted {
			return stopRestrictedRun(client.WithTimeout(timeout+5*time.Second), chatID)
		}

		wsToken, err := cli.WSTokenFromServer(client)
		if err != nil {
			return fmt.Errorf("get WS token: %w", err)
		}
		ws, err := cli.NewWSClient(streamServerURL(), wsToken)
		if err != nil {
			return err
		}
		defer ws.Close()

		// Subscribe BEFORE cancelling: the terminal frame can follow the cancel
		// within milliseconds, and a subscription that lands after it has
		// nothing left to confirm.
		if wait {
			if err := ws.Subscribe("session:" + chatID); err != nil {
				return fmt.Errorf("subscribe: %w", err)
			}
		}
		requestID := uuid.NewString()
		if err := ws.CancelMessageWithID(chatID, requestID); err != nil {
			return fmt.Errorf("send stop: %w", err)
		}

		var status string
		if wait {
			fmt.Fprintf(os.Stderr, "%s[stopping…]%s waiting for the run to confirm\n", cli.Dim, cli.Reset)
			if status, err = waitForRunEnd(ws, chatID, requestID, timeout); err != nil {
				return err
			}
		} else {
			status, err = waitForStopAnswer(ws, chatID, requestID, chatStopAnswerWait)
			if errors.Is(err, errStopNoRun) {
				status, err = chatStopNotRunning, confirmNothingRuns(client, chatID)
			}
			if err != nil {
				return err
			}
		}

		handed := chatHandedWork(client, chatID)
		out := map[string]any{"chat_id": chatID, "status": status}
		if len(handed) > 0 {
			out["handed_work"] = handed
		}
		f := newFormatter()
		if !f.RoutesToHuman() {
			return f.Machine(out)
		}
		defer printHandedWork(handed)
		switch status {
		case "stopped":
			cli.PrintSuccess(fmt.Sprintf("Run in chat %s stopped.", chatID))
		case chatStopNotRunning:
			cli.PrintSuccess(fmt.Sprintf("Nothing was running in chat %s.", chatID))
		case wsproto.StopTookBack:
			cli.PrintSuccess(fmt.Sprintf("Your waiting message in chat %s was taken back. It stays in the chat and does not run on its own.", chatID))
		case wsproto.StopPaused:
			cli.PrintSuccess(fmt.Sprintf("Nothing was running in chat %[1]s. Your queued message is paused and does not run on its own. Run it with `crewship chat queue send-now %[1]s <id>` or remove it with `crewship chat queue remove %[1]s <id>`. `crewship chat queue list %[1]s` shows the id.", chatID))
		default:
			cli.PrintSuccess(fmt.Sprintf("Stop requested for chat %s (use --wait to confirm).", chatID))
		}
		return nil
	},
}

// handedWork is one agent still at work, or waiting to start, for a chat.
type handedWork struct {
	ID         string `json:"id" yaml:"id"`
	AgentName  string `json:"agent_name" yaml:"agent_name"`
	AgentSlug  string `json:"agent_slug" yaml:"agent_slug"`
	Status     string `json:"status" yaml:"status"`
	Stopping   bool   `json:"stopping" yaml:"stopping"`
	Identifier string `json:"identifier,omitempty" yaml:"identifier,omitempty"`
}

// chatHandedWork reads who goes on after a stop. The stop itself has been
// taken by then, so a server that cannot say (an older one has no such route)
// does not turn it into a failure.
func chatHandedWork(client *cli.Client, chatID string) []handedWork {
	var body struct {
		Items []handedWork `json:"items" yaml:"items"`
	}
	if err := getJSON(client, "/api/v1/chats/"+url.PathEscape(chatID)+"/handed-work", &body); err != nil {
		return nil
	}
	return body.Items
}

func printHandedWork(items []handedWork) {
	if len(items) == 0 {
		return
	}
	fmt.Println("Still not finished, handed over from this chat:")
	for _, item := range items {
		state := "waiting to start"
		if item.Status == "RUNNING" {
			state = "working"
		}
		if item.Stopping {
			state = "stopping"
		}
		if item.Identifier != "" {
			state += " on " + item.Identifier
		}
		fmt.Printf("  %s (%s): %s  %s\n", item.AgentName, item.AgentSlug, state, item.ID)
	}
}

var chatStopHandedCmd = &cobra.Command{
	Use:   "stop-handed <work-id>",
	Short: "Stop one piece of work that a chat handed to another agent",
	Long: `Stop one piece of work that the agent of a chat handed to another agent,
and nothing else that agent does. "crewship chat stop" lists the IDs.

Work that waits never starts; a running agent may take a moment to end. Needs
MANAGER or above. Work on an issue is stopped with "crewship issue stop".

Examples:
  crewship chat stop-handed a_abc123
  crewship chat stop-handed a_abc123 --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(_ *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		var receipt struct {
			ID       string `json:"id" yaml:"id"`
			Status   string `json:"status" yaml:"status"`
			Stopping bool   `json:"stopping" yaml:"stopping"`
		}
		if err := postJSON(client, "/api/v1/assignments/"+url.PathEscape(args[0])+"/stop", nil, &receipt); err != nil {
			return err
		}
		f := newFormatter()
		if !f.RoutesToHuman() {
			return f.Machine(receipt)
		}
		if receipt.Stopping {
			cli.PrintSuccess(fmt.Sprintf("Stop requested for %s. A running agent may take a moment to end.", receipt.ID))
		} else {
			cli.PrintSuccess(fmt.Sprintf("%s had already ended (%s).", receipt.ID, receipt.Status))
		}
		return nil
	},
}

// stopRestrictedRun is `chat stop` in a restricted member's chat: POST
// restricted-run/stop answers 204 once the caller's run has ended and 404 when
// the caller has none in flight.
func stopRestrictedRun(client *cli.Client, chatID string) error {
	resp, err := client.Post("/api/v1/chats/"+url.PathEscape(chatID)+"/restricted-run/stop", nil)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return fmt.Errorf("no run of yours is in progress in chat %s", chatID)
	}
	if err := cli.CheckError(resp); err != nil {
		return err
	}
	_ = resp.Body.Close()
	out := map[string]string{"chat_id": chatID, "status": "stopped"}
	f := newFormatter()
	if !f.RoutesToHuman() {
		return f.Machine(out)
	}
	cli.PrintSuccess(fmt.Sprintf("Run in chat %s stopped.", chatID))
	return nil
}

// errStopUnconfirmed is the --wait timeout. Its own value so a caller in this
// package (and its tests) can tell "no confirmation" from a transport failure.
var errStopUnconfirmed = errors.New("no cancellation was confirmed")

// errStopEndedUnconfirmed is the degraded outcome against a server that
// predates cancel confirmation: a run on the chat ended (`done`) after the
// stop was sent, but the server never acknowledged the request
// (`cancel_accepted`) nor answered it (`cancel_result`). The run is over; why
// it ended is unknown, so it is neither reported as stopped nor as a hang.
var errStopEndedUnconfirmed = errors.New("run ended; cancellation not confirmed by server (server too old?)")

// exitStopEndedUnconfirmed is the exit code of errStopEndedUnconfirmed, for
// `chat stop --wait` and a signal-stopped `run`. Command-specific, like
// `crewship wait`'s run-outcome codes; documented in docs/cli/chat.mdx.
// Not 9: that is cli.ExitBusy ("nothing was delivered, retry"), and a script
// retrying a run whose stop was merely unconfirmed would send it twice.
const exitStopEndedUnconfirmed = 10

func stopEndedUnconfirmedError() error {
	return cli.WithExitCode(errStopEndedUnconfirmed, exitStopEndedUnconfirmed)
}

// stopResultGrace is how long a `done` observed after an unacknowledged stop
// waits for a late cancel_accepted/cancel_result before the outcome degrades
// to errStopEndedUnconfirmed. A current server acknowledges the request as
// soon as it reads it and queues its result right after the run's own done,
// so this only expires against an older server. A var so tests can shorten it.
var stopResultGrace = 3 * time.Second

type stopRead struct {
	msg *cli.WSMessage
	err error
}

// readStopFrames reads ws until it fails or done is closed.
func readStopFrames(ws *cli.WSClient, done <-chan struct{}) <-chan stopRead {
	reads := make(chan stopRead, 1)
	go func() {
		for {
			msg, err := ws.ReadMessage()
			select {
			case reads <- stopRead{msg, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return reads
}

// stopLostError is a stop whose connection ended before the server answered.
// The server may have taken it or never have read it.
func stopLostError() error {
	return fmt.Errorf("%w: the connection to the server was lost before it answered this stop. The agent may still be working. Stop it again", errStopUnconfirmed)
}

// chatStopNotRunning is the status of a stop that found nothing to stop.
const chatStopNotRunning = "not_running"

// errStopNoRun is a stop for which the server found no run of the caller's.
// Somebody else's run may still be going.
var errStopNoRun = errors.New("no run of yours is active on this chat")

// confirmNothingRuns returns nil only when the server says that the chat has no
// run in progress at all. Then there was nothing to stop, which is no failure.
func confirmNothingRuns(client *cli.Client, chatID string) error {
	var head struct {
		RunState *chatRunState `json:"run_state" yaml:"run_state"`
	}
	if err := getJSON(client, "/api/v1/chats/"+url.PathEscape(chatID)+"/messages", &head); err != nil {
		return fmt.Errorf("%w: %w, and the state of the chat could not be read: %w", errStopUnconfirmed, errStopNoRun, err)
	}
	if head.RunState != nil {
		switch head.RunState.Status {
		case "idle", "completed", "stopped", "interrupted":
			return nil
		case "running":
			return fmt.Errorf("%w: a run is in progress on this chat, but the server found none that you can stop. Check it with `crewship chat state %s`", errStopUnconfirmed, chatID)
		}
	}
	return fmt.Errorf("%w: %w, and the server did not say whether another one is in progress. Check it with `crewship chat state %s`", errStopUnconfirmed, errStopNoRun, chatID)
}

// waitForStopAnswer waits until the server has taken the stop ("requested"),
// has already ended the run ("stopped") or kept a waiting message from starting
// ("taken_back", "paused"). Anything else is an error: a command
// that exits 0 must not leave behind a stop that nobody took.
func waitForStopAnswer(ws *cli.WSClient, chatID, requestID string, timeout time.Duration) (string, error) {
	done := make(chan struct{})
	defer close(done)
	reads := readStopFrames(ws, done)
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	var closeReason string
	for {
		select {
		case <-deadline.C:
			return "", fmt.Errorf("%w: the server did not say within %s whether it took this stop; an older server never does. The agent may still be working. Check it with `crewship chat state %s`", errStopUnconfirmed, timeout, chatID)
		case r := <-reads:
			if r.err != nil {
				if closeReason != "" {
					return "", fmt.Errorf("server rejected the connection: %s", closeReason)
				}
				return "", stopLostError()
			}
			if reason, ok := cli.CloseReason(r.msg); ok {
				closeReason = reason
				continue
			}
			if cancellationAccepted(r.msg, chatID, requestID) {
				return "requested", nil
			}
			if matched, cancelled := cancellationResult(r.msg, chatID, requestID); matched {
				if !cancelled && cancellationReason(r.msg) == "no_active_run" {
					return "", errStopNoRun
				}
				if err := stopResultError(r.msg, cancelled); err != nil {
					return "", err
				}
				return stoppedStatus(r.msg), nil
			}
		}
	}
}

// stopResultError explains a cancel_result that did not confirm the stop, and
// prints the note of one that did.
func stopResultError(msg *cli.WSMessage, cancelled bool) error {
	why := stopReasonText[cancellationReason(msg)]
	if !cancelled {
		if why == "" {
			why = "server did not confirm cancellation of an active run of yours"
		}
		return fmt.Errorf("%w: %s", errStopUnconfirmed, why)
	}
	if why != "" {
		fmt.Fprintf(os.Stderr, "%s[note]%s %s\n", cli.Yellow, cli.Reset, why)
	}
	return nil
}

// waitForRunEnd requires the private result of this request. Shared done and
// unrelated request IDs cannot confirm cancellation.
// It returns the status to report.
func waitForRunEnd(ws *cli.WSClient, chatID, requestID string, timeout time.Duration) (string, error) {
	done := make(chan struct{})
	defer close(done)
	reads := readStopFrames(ws, done)
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	var closeReason string
	var accepted, sawDone bool
	var legacy <-chan time.Time
	for {
		select {
		case <-legacy:
			return "", stopEndedUnconfirmedError()
		case <-deadline.C:
			if sawDone && !accepted {
				return "", stopEndedUnconfirmedError()
			}
			return "", cli.WithExitCode(fmt.Errorf("%w within %s — no run of yours was active on this chat, or it was started by another member",
				errStopUnconfirmed, timeout), cli.ExitGeneric)
		case r := <-reads:
			if r.err != nil {
				if closeReason != "" {
					return "", fmt.Errorf("server rejected the connection: %s", closeReason)
				}
				if sawDone && !accepted {
					return "", stopEndedUnconfirmedError()
				}
				return "", stopLostError()
			}
			if reason, ok := cli.CloseReason(r.msg); ok {
				closeReason = reason
				continue
			}
			if cancellationAccepted(r.msg, chatID, requestID) {
				accepted, legacy = true, nil
				continue
			}
			if matched, cancelled := cancellationResult(r.msg, chatID, requestID); matched {
				if err := stopResultError(r.msg, cancelled); err != nil {
					return "", err
				}
				return stoppedStatus(r.msg), nil
			}
			if ev, err := cli.ParseChatEvent(r.msg); err == nil && ev != nil && ev.Type == "done" && !accepted && legacy == nil {
				// Possibly an older server: wait briefly for its answer,
				// then degrade explicitly instead of waiting out --timeout.
				sawDone = true
				legacy = time.After(stopResultGrace)
			}
		}
	}
}

// runStop is the signal-driven stop of a run this process is streaming. One
// instance per streamed run; nil when the run was not started by this
// process's stream path (interactive mode keeps its own per-turn handler).
//
// First SIGINT/SIGTERM: send cancel_message, say "stopping…", keep reading so
// the run's own terminal frame is what ends the command. Second signal: the
// default handler is restored, so the process exits immediately — the escape
// hatch for a server that never answers. A stop that is not confirmed within
// grace closes the socket so the read loop returns an error instead of
// waiting forever.
type runStop struct {
	mu        sync.Mutex
	requested bool
	timedOut  bool
	chatID    string
	requestID string
	// accepted: the server acknowledged this request (cancel_accepted), so
	// it supports confirmation and a cancel_result will follow.
	accepted bool
	// sawDone: a done arrived on the chat after the stop was requested.
	sawDone bool
	// closer ends a blocking read loop; legacy is its pending timer.
	closer func()
	legacy *time.Timer
}

// noteAccepted records msg when it is this request's cancel_accepted.
func (s *runStop) noteAccepted(msg *cli.WSMessage) bool {
	if s == nil || !cancellationAccepted(msg, s.chatID, s.requestID) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accepted = true
	if s.legacy != nil {
		s.legacy.Stop()
		s.legacy = nil
	}
	return true
}

// noteDone records a done seen after the stop request. Without an
// acknowledgement the server may predate cancel confirmation; when a closer
// is set, the read loop is ended after stopResultGrace so the caller reports
// errStopEndedUnconfirmed instead of waiting out runStopGrace.
func (s *runStop) noteDone() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sawDone = true
	if s.accepted || s.legacy != nil || s.closer == nil {
		return
	}
	s.legacy = time.AfterFunc(stopResultGrace, s.closer)
}

// endedUnconfirmed reports the degraded outcome: the run ended after the stop
// request, and the server never acknowledged the request.
func (s *runStop) endedUnconfirmed() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requested && s.sawDone && !s.accepted
}

func (s *runStop) stopLegacyTimer() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.legacy != nil {
		s.legacy.Stop()
		s.legacy = nil
	}
}

// activeRunStop is read by streamEvents to word its terminal line. Package
// level for the same reason as the AI-first latches in cmd_run_metadata.go:
// the CLI streams one run per process, and threading it through every helper
// signature would touch every caller for one bit of state.
var activeRunStop *runStop

// runStopGrace bounds how long a requested stop may stay unconfirmed. A var so
// tests can shorten it.
var runStopGrace = chatStopDefaultWait

func (s *runStop) wasRequested() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requested
}

func (s *runStop) didTimeOut() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.timedOut
}

// installRunStop wires SIGINT and SIGTERM to a confirmed stop of chatID. The
// returned func detaches the handler; call it when the stream ends.
func installRunStop(ws *cli.WSClient, chatID string) (*runStop, func()) {
	stop := &runStop{chatID: chatID, requestID: uuid.NewString(), closer: func() { _ = ws.Close() }}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-sig:
		case <-done:
			return
		}
		// Second signal → default action (terminate). Reset before sending so
		// an impatient second Ctrl-C is never swallowed.
		signal.Reset(syscall.SIGINT, syscall.SIGTERM)
		stop.mu.Lock()
		stop.requested = true
		stop.mu.Unlock()
		if err := ws.CancelOwnMessageWithID(chatID, stop.requestID); err != nil {
			fmt.Fprintf(os.Stderr, "\n%s[stop failed]%s %v\n", cli.Red, cli.Reset, err)
			_ = ws.Close()
			return
		}
		fmt.Fprintf(os.Stderr, "\n%s[stopping…]%s waiting for the run to confirm (press Ctrl-C again to quit now)\n", cli.Yellow, cli.Reset)
		select {
		case <-time.After(runStopGrace):
			stop.mu.Lock()
			stop.timedOut = true
			stop.mu.Unlock()
			_ = ws.Close()
		case <-done:
		}
	}()
	var once sync.Once
	return stop, func() {
		once.Do(func() {
			signal.Stop(sig)
			close(done)
			stop.stopLegacyTimer()
		})
	}
}

func init() {
	chatStopCmd.Flags().Bool("wait", false, "Stay connected until the server confirms the stop")
	chatStopCmd.Flags().Duration("timeout", chatStopDefaultWait, "With --wait: give up after this long without confirmation")
	chatCmd.AddCommand(chatStopCmd)
	chatCmd.AddCommand(chatStopHandedCmd)
}

// cancellationResult accepts only the private answer for this exact request.
func cancellationResult(msg *cli.WSMessage, chatID, requestID string) (bool, bool) {
	if msg.Type != "cancel_result" || requestID == "" {
		return false, false
	}
	var result struct {
		ChatID    string `json:"session_id" yaml:"session_id"`
		RequestID string `json:"request_id" yaml:"request_id"`
		Cancelled bool   `json:"cancelled" yaml:"cancelled"`
	}
	if json.Unmarshal(msg.Payload, &result) != nil || result.ChatID != chatID || result.RequestID != requestID {
		return false, false
	}
	return true, result.Cancelled
}

// stoppedStatus is what a confirmed stop did: "stopped", or what became of a
// waiting message when nothing was running.
func stoppedStatus(msg *cli.WSMessage) string {
	var result struct {
		WaitingMessage string `json:"waiting_message" yaml:"waiting_message"`
	}
	_ = json.Unmarshal(msg.Payload, &result)
	switch result.WaitingMessage {
	case wsproto.StopTookBack, wsproto.StopPaused:
		return result.WaitingMessage
	}
	return "stopped"
}

// stopReasonText explains a cancel_result reason, or the stop_state of a run
// state. Unknown values have no text.
var stopReasonText = map[string]string{
	"stop_refused":       stopRefusedText,
	"refused":            stopRefusedText,
	"stop_unsupported":   stopUnsupportedText,
	"unsupported":        stopUnsupportedText,
	"stop_unconfirmed":   stopUnconfirmedText,
	"stop_not_allowed":   "You can't stop this run. Only the person who sent the message, or a workspace owner or admin, can.",
	"stop_not_taken":     "The server could not take this stop, for example because it is restarting. The agent may still be working. Stop it again.",
	"unconfirmed":        stopUnconfirmedText,
	"command_may_finish": "The agent has stopped. A command or routine step it had started could not be stopped and may still finish, with its effects.",

	"no_active_run":                  "No run of yours is active on this chat.",
	"run_ended_without_cancellation": "The run had already ended, not because of this stop.",
}

const (
	stopRefusedText     = "The stop did not reach the agent. The agent and a command it started may still be running. " + stopRoutinesText
	stopUnsupportedText = "Stopping this agent is not verified with the container runtime of this server. The agent and a command it started may still be running. " + stopRoutinesText
	stopRoutinesText    = "Routines the reply was waiting for are cancelled separately; their own pages show the result."
	stopUnconfirmedText = "The stop could not be confirmed. The agent and a command it started may still be running. " + stopRoutinesText
)

// cancellationReason is the reason of a cancel_result, "" when it has none.
func cancellationReason(msg *cli.WSMessage) string {
	var result struct {
		Reason string `json:"reason" yaml:"reason"`
	}
	if msg == nil || json.Unmarshal(msg.Payload, &result) != nil {
		return ""
	}
	return result.Reason
}

// cancellationAccepted reports this exact request's acknowledgement: the
// server registered it and will answer with a cancel_result.
func cancellationAccepted(msg *cli.WSMessage, chatID, requestID string) bool {
	if msg == nil || msg.Type != "cancel_accepted" || requestID == "" {
		return false
	}
	var ack struct {
		ChatID    string `json:"session_id" yaml:"session_id"`
		RequestID string `json:"request_id" yaml:"request_id"`
	}
	return json.Unmarshal(msg.Payload, &ack) == nil && ack.ChatID == chatID && ack.RequestID == requestID
}
