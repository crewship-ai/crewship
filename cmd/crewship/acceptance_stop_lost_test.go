//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/crewship-ai/crewship/internal/cli"
	wsproto "github.com/crewship-ai/crewship/internal/ws"
)

const (
	stopLostText     = "The agent may still be working. Stop it again"
	stopNotTakenText = "The server could not take this stop"
)

// stopAnswers are the ways a server leaves a stop without a confirmation.
var stopAnswers = map[string]func(conn *websocket.Conn, f cli.WSMessage) bool{
	"closed": func(*websocket.Conn, cli.WSMessage) bool { return false },
	"done then closed": func(conn *websocket.Conn, _ cli.WSMessage) bool {
		sendEvents(conn, wsproto.ChatEvent{Type: "done"})
		return false
	},
	"not taken": func(conn *websocket.Conn, f cli.WSMessage) bool {
		sendStopRefusal(conn, f, wsproto.CancelReasonNotTaken)
		return true
	},
	"no run": func(conn *websocket.Conn, f cli.WSMessage) bool {
		sendStopRefusal(conn, f, "no_active_run")
		return true
	},
	"accepted then closed": func(conn *websocket.Conn, f cli.WSMessage) bool {
		sendCancelAccepted(conn, f)
		return false
	},
	"took back": func(conn *websocket.Conn, f cli.WSMessage) bool {
		sendStoppedWaiting(conn, f, wsproto.StopTookBack)
		return true
	},
	"paused": func(conn *websocket.Conn, f cli.WSMessage) bool {
		sendStoppedWaiting(conn, f, wsproto.StopPaused)
		return true
	},
	"stopped at once": func(conn *websocket.Conn, f cli.WSMessage) bool {
		sendCancelResult(conn, f, true)
		return true
	},
}

func sendStopRefusal(conn *websocket.Conn, request cli.WSMessage, reason string) {
	var payload map[string]any
	_ = json.Unmarshal(request.Payload, &payload)
	_ = websocket.JSON.Send(conn, map[string]any{"type": "cancel_result", "payload": map[string]any{
		"session_id": payload["session_id"], "request_id": payload["request_id"], "cancelled": false, "reason": reason}})
}

func sendStoppedWaiting(conn *websocket.Conn, request cli.WSMessage, outcome string) {
	var payload map[string]any
	_ = json.Unmarshal(request.Payload, &payload)
	_ = websocket.JSON.Send(conn, map[string]any{"type": "cancel_result", "payload": map[string]any{
		"session_id": payload["session_id"], "request_id": payload["request_id"], "cancelled": true, "waiting_message": outcome}})
}

// A stop that only kept a waiting message from starting does not claim that a
// run stopped, and says what to do with the message.
func TestAcceptance_ChatStop_SaysWhatBecameOfAWaitingMessage(t *testing.T) {
	parallelCLIStub(t)
	for answer, want := range map[string][]string{
		"took back": {"Your waiting message in chat " + parityChatID + " was taken back"},
		"paused":    {"Nothing was running", "is paused", "chat queue send-now " + parityChatID, "chat queue remove " + parityChatID},
	} {
		for _, wait := range []string{"--wait=false", "--wait"} {
			t.Run(answer+" "+wait, func(t *testing.T) {
				t.Parallel()
				s := newStopAnswerStub(t, answer)
				out, errOut, err := s.run("chat", "stop", parityChatID, wait)
				for _, text := range want {
					if err != nil || !strings.Contains(out+errOut, text) || strings.Contains(out+errOut, "stopped") {
						t.Errorf("error %v, says %q, want %q", err, out+errOut, text)
					}
				}
				status := map[string]string{"took back": `"taken_back"`, "paused": `"paused"`}[answer]
				if out, _, err := s.run("chat", "stop", parityChatID, wait, "--format", "json"); err != nil || !strings.Contains(out, status) {
					t.Errorf("json = %q, error %v", out, err)
				}
			})
		}
	}
}

func newStopAnswerStub(t *testing.T, answer string) *chatParityStub {
	t.Helper()
	s := newChatParityStub(t)
	s.onFrame = func(conn *websocket.Conn, f cli.WSMessage) bool {
		switch f.Type {
		case "send_message":
			sendEvents(conn, wsproto.ChatEvent{Type: "text", Content: "working on it"})
		case "cancel_message":
			return stopAnswers[answer](conn, f)
		}
		return true
	}
	return s
}

func stopExitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	return exitCodeOf(t, err)
}

// A stop exits 0 only when the server took it, or, with --wait, confirmed it.
func TestAcceptance_ChatStop_SaysWhatBecameOfTheStop(t *testing.T) {
	parallelCLIStub(t)
	for _, tc := range []struct {
		answer   string
		wait     bool
		code     int
		says     string
		inStdout string
	}{
		{"closed", false, 1, stopLostText, ""},
		{"closed", true, 1, stopLostText, ""},
		{"done then closed", false, 1, stopLostText, ""},
		{"done then closed", true, exitStopEndedUnconfirmed, "cancellation not confirmed by server", ""},
		{"not taken", false, 1, stopNotTakenText, ""},
		{"not taken", true, 1, stopNotTakenText, ""},
		{"no run", true, 1, "No run of yours is active on this chat", ""},
		{"accepted then closed", false, 0, "", `"requested"`},
		{"accepted then closed", true, 1, stopLostText, ""},
		{"stopped at once", false, 0, "", `"stopped"`},
	} {
		name := tc.answer
		if tc.wait {
			name += " with --wait"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			args := []string{"chat", "stop", parityChatID, "--format", "json"}
			if tc.wait {
				args = append(args, "--wait")
			}
			out, errOut, err := newStopAnswerStub(t, tc.answer).run(args...)
			if code := stopExitCode(t, err); code != tc.code {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, tc.code, out, errOut)
			}
			if !strings.Contains(errOut, tc.says) || strings.Contains(errOut, "ws read") {
				t.Errorf("stderr = %q, want %q", errOut, tc.says)
			}
			if tc.inStdout == "" && (strings.Contains(out, `"requested"`) || strings.Contains(out, `"stopped"`)) || !strings.Contains(out, tc.inStdout) {
				t.Errorf("stdout = %q, want %q", out, tc.inStdout)
			}
		})
	}
}

// A stop that found nothing to stop is no failure, but only when the server
// says that the chat has no run at all: another member's may still be going.
func TestAcceptance_ChatStop_NothingWasRunning(t *testing.T) {
	parallelCLIStub(t)
	for _, tc := range []struct {
		name, history string
		code          int
		says          string
	}{
		{"never ran", `{"messages":[],"run_state":{"status":"idle"}}`, 0, "Nothing was running in chat " + parityChatID},
		{"finished", `{"messages":[],"run_state":{"status":"completed"}}`, 0, "Nothing was running in chat " + parityChatID},
		{"another member's run", `{"messages":[],"run_state":{"status":"running"}}`, 1, "none that you can stop"},
		{"held run", `{"messages":[],"run_state":{"status":"running","held_reason":"needs_reconciliation","work_id":"w_1"}}`, 1, "none that you can stop"},
		{"older server", `{"messages":[]}`, 1, "did not say whether another one is in progress"},
		{"unreadable", `not json`, 1, "the state of the chat could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newStopAnswerStub(t, "no run")
			s.messagesBody = tc.history
			out, errOut, err := s.run("chat", "stop", parityChatID)
			if code := stopExitCode(t, err); code != tc.code || !strings.Contains(out+errOut, tc.says) {
				t.Fatalf("exit %d, want %d with %q\nstdout: %s\nstderr: %s", code, tc.code, tc.says, out, errOut)
			}
			out, _, err = s.run("chat", "stop", parityChatID, "--format", "json")
			if strings.Contains(out, `"not_running"`) != (tc.code == 0) || stopExitCode(t, err) != tc.code {
				t.Errorf("json = %q, error %v", out, err)
			}
		})
	}
}

// An older server never says whether it took a stop. The command does not hang
// on it and does not call it a success.
func TestChatStopAnswer_OlderServerSaysNothing(t *testing.T) {
	s := newChatParityStub(t)
	ws, err := cli.NewWSClient(s.srv.URL, "ws-tok")
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := ws.CancelMessageWithID(parityChatID, "request"); err != nil {
		t.Fatal(err)
	}
	status, err := waitForStopAnswer(ws, parityChatID, "request", 100*time.Millisecond)
	if err == nil || status != "" || !strings.Contains(err.Error(), "did not say within 100ms whether it took this stop") || !strings.Contains(err.Error(), "crewship chat state "+parityChatID) {
		t.Fatalf("status %q, error %v", status, err)
	}
}

// Ctrl-C on a run whose server does not confirm the stop: what arrived is
// printed, and the command fails and says why.
func TestAcceptance_Run_StopWithoutConfirmation(t *testing.T) {
	parallelCLIStub(t)
	for _, tc := range []struct {
		answer string
		code   int
		says   string
	}{
		{"closed", 1, stopLostText},
		{"accepted then closed", 1, stopLostText},
		{"done then closed", exitStopEndedUnconfirmed, "cancellation not confirmed by server"},
		{"not taken", 1, stopNotTakenText},
	} {
		for _, flags := range [][]string{nil, {"--no-stream"}} {
			t.Run(strings.Join(append([]string{tc.answer}, flags...), " "), func(t *testing.T) {
				t.Parallel()
				s := newStopAnswerStub(t, tc.answer)
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				cmd := s.command(ctx, append([]string{"run", "viktor", "a long task"}, flags...)...)
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				deadline := time.After(20 * time.Second)
				for len(s.Frames("send_message")) == 0 {
					select {
					case <-deadline:
						t.Fatalf("no send_message; stderr:\n%s", stderr.String())
					case <-s.gotFrame:
					}
				}
				time.Sleep(200 * time.Millisecond) // let the text frame land
				if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
					t.Fatal(err)
				}
				if code := stopExitCode(t, cmd.Wait()); code != tc.code {
					t.Fatalf("exit %d, want %d\nstderr: %s", code, tc.code, stderr.String())
				}
				if !strings.Contains(stdout.String(), "working on it") {
					t.Errorf("the reply that arrived is lost: %q", stdout.String())
				}
				if text := stderr.String(); !strings.Contains(text, tc.says) || strings.Contains(text, "ws read") || strings.Contains(text, "[cancelled]") {
					t.Errorf("stderr = %q, want %q", text, tc.says)
				}
			})
		}
	}
}

// Half a reply is not a reply: a script must not take it for the whole answer.
func TestAcceptance_RunNoStream_LostConnectionIsAFailure(t *testing.T) {
	parallelCLIStub(t)
	for _, tc := range []struct {
		name   string
		done   bool
		code   int
		says   string
		stored bool
	}{
		{"lost in the middle", false, 1, "connection closed before the reply was complete", false},
		{"complete", true, 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newChatParityStub(t)
			s.onFrame = func(conn *websocket.Conn, f cli.WSMessage) bool {
				if f.Type != "send_message" {
					return true
				}
				sendEvents(conn, wsproto.ChatEvent{Type: "text", Content: "half an answer"})
				if tc.done {
					sendEvents(conn, wsproto.ChatEvent{Type: "done"})
				}
				return false
			}
			file := filepath.Join(t.TempDir(), "reply.md")
			out, errOut, err := s.run("run", "viktor", "a long task", "--no-stream", "--save", file)
			if code := stopExitCode(t, err); code != tc.code {
				t.Fatalf("exit %d, want %d\nstderr: %s", code, tc.code, errOut)
			}
			if !strings.Contains(out, "half an answer") || !strings.Contains(errOut, tc.says) {
				t.Errorf("stdout = %q, stderr = %q, want %q", out, errOut, tc.says)
			}
			if _, err := os.Stat(file); (err == nil) != tc.stored {
				t.Errorf("--save wrote a file = %v, want %v", err == nil, tc.stored)
			}
		})
	}
}
