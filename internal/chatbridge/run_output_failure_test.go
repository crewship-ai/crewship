package chatbridge

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

type outputFailureContainer struct {
	scriptedContainer
	reader io.ReadCloser
	starts int
}

func (c *outputFailureContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	result, err := c.scriptedContainer.Exec(ctx, cfg)
	if result != nil && result.ExecID == "agent-exec" {
		c.starts++
		_ = result.Reader.Close()
		result.Reader = c.reader
	}
	return result, err
}

type outputFailureResolver struct {
	capResolver
	completedAt string
}

func (r *outputFailureResolver) UpdateRunWithCompletion(ctx context.Context, id, status string, code *int, message *string, metadata map[string]any, completedAt string) error {
	r.completedAt = completedAt
	return r.UpdateRun(ctx, id, status, code, message, metadata)
}

func TestChatRunReportsInterruptedOutput(t *testing.T) {
	const partial = "partial response"
	const transcript = `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial response"}}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Example","id":"tool-1","input":{}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"recorded"}]}}
`
	for _, tc := range []struct {
		name           string
		reason         string
		status         string
		deadlineSource string
		message        string
	}{
		{"deadline with exit zero", orchestrator.RunOutputDeadline, "TIMEOUT", orchestrator.RunDeadlineAgent,
			"The agent exceeded its time limit (1 s). Files saved so far are kept. Increase the limit in the agent settings."},
		{"earlier parent deadline", orchestrator.RunOutputDeadline, "TIMEOUT", orchestrator.RunDeadlineParent,
			"The request reached its time limit."},
		{"paired tools with exit zero and no envelope", orchestrator.RunOutputMissing, "FAILED", "",
			"The agent exited before sending its final result."},
		{"reader failure", orchestrator.RunOutputReader, "FAILED", "",
			"The connection stopped while reading the agent’s response."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := baseInfo()
			info.TimeoutSecs = 1
			info.PreferredLanguage = "Czech"
			if tc.deadlineSource == orchestrator.RunDeadlineParent {
				info.TimeoutSecs = 180
			}
			source := strings.NewReader(transcript)
			reader := io.NopCloser(source)
			switch tc.reason {
			case orchestrator.RunOutputDeadline:
				pipe, writer := io.Pipe()
				t.Cleanup(func() { _ = writer.Close() })
				reader = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(source, pipe), pipe}
			case orchestrator.RunOutputReader:
				reader = io.NopCloser(io.MultiReader(source, iotest.ErrReader(errors.New("internal stream error"))))
			}
			resolver := &outputFailureResolver{capResolver: capResolver{info: info}}
			container := &outputFailureContainer{reader: reader}
			bridge := testBridgeWithContainer(t, resolver, container)
			started := time.Now().UTC()
			ctx := t.Context()
			if tc.deadlineSource == orchestrator.RunDeadlineParent {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			var errorsSent []ws.ChatEvent
			err := bridge.HandleChatMessage(ctx, "user-1", "output-failure", "write once", func(event ws.ChatEvent) {
				if event.Type == "error" {
					errorsSent = append(errorsSent, event)
				}
			})
			var outputErr *orchestrator.RunOutputError
			if !errors.As(err, &outputErr) || outputErr.Reason != tc.reason {
				t.Fatalf("run error = %v, want %s", err, tc.reason)
			}
			if container.starts != 1 {
				t.Fatalf("agent started %d times, want once", container.starts)
			}
			if len(resolver.runUpdates) != 1 || len(resolver.runCreates) != 1 {
				t.Fatalf("expected one run and one terminal update, got %v / %v", resolver.runCreates, resolver.runUpdates)
			}
			update := resolver.runUpdates[0]
			wantExit := 0
			if tc.deadlineSource == orchestrator.RunDeadlineParent {
				wantExit = 143 // The scripted runtime confirms its stop.
			}
			if update.status != tc.status || update.runID != resolver.runCreates[0] ||
				update.metadata["reason"] != tc.reason || update.exitCode == nil || *update.exitCode != wantExit {
				t.Fatalf("unexpected terminal update: %+v", update)
			}
			if outputErr.DeadlineSource != tc.deadlineSource ||
				(tc.deadlineSource != "" && update.metadata["deadline_source"] != tc.deadlineSource) {
				t.Fatalf("unexpected deadline source: %q, metadata: %v", outputErr.DeadlineSource, update.metadata)
			}
			if _, hasLimit := update.metadata["timeout_seconds"]; hasLimit != (tc.deadlineSource == orchestrator.RunDeadlineAgent) {
				t.Fatalf("unexpected profile limit in metadata: %v", update.metadata)
			}
			finished, parseErr := time.Parse(time.RFC3339Nano, resolver.completedAt)
			if parseErr != nil || finished.Before(started) || finished.After(time.Now()) || !finished.Equal(outputErr.FinishedAt) {
				t.Fatalf("unexpected terminal timestamp: %q", resolver.completedAt)
			}
			if len(errorsSent) != 1 || update.errorMsg == nil || errorsSent[0].Content != *update.errorMsg {
				t.Fatalf("unexpected live error: %+v", errorsSent)
			}
			if errorsSent[0].Content != tc.message {
				t.Fatalf("unexpected message: %q", errorsSent[0].Content)
			}
			messages, err := bridge.convStore.Read(t.Context(), "output-failure", 0, 0)
			if err != nil || len(messages) != 2 {
				t.Fatalf("expected user and partial assistant turn: %v (%v)", messages, err)
			}
			reply := messages[1]
			if reply.RunID != update.runID || reply.Content != partial || len(reply.Parts) < 2 ||
				reply.Parts[len(reply.Parts)-1].Content != errorsSent[0].Content {
				t.Fatalf("partial reply and its error did not survive reload: %+v", reply)
			}
		})
	}
}

func TestChatRunKeepsResultBeforeReaderFailure(t *testing.T) {
	reader := io.MultiReader(strings.NewReader(claudeSuccessOutput(1)), iotest.ErrReader(errors.New("output connection ended")))
	container := &outputFailureContainer{reader: io.NopCloser(reader)}
	resolver := &capResolver{info: baseInfo()}
	bridge := testBridgeWithContainer(t, resolver, container)
	var liveErrors []string
	err := bridge.HandleChatMessage(t.Context(), "user-1", "result-before-close", "write once", func(event ws.ChatEvent) {
		if event.Type == "error" {
			liveErrors = append(liveErrors, event.Content)
		}
	})
	if err != nil || len(liveErrors) != 0 {
		t.Fatalf("completed result produced an error: %v (%v)", liveErrors, err)
	}
	if len(resolver.runUpdates) != 1 || resolver.runUpdates[0].status != "COMPLETED" || container.starts != 1 {
		t.Fatalf("expected a single completed run: %+v", resolver.runUpdates)
	}
	messages, err := bridge.convStore.Read(t.Context(), "result-before-close", 0, 0)
	if err != nil || len(messages) != 2 || messages[1].Content != "Hello world" {
		t.Fatalf("completed reply did not survive reload: %v (%v)", messages, err)
	}
}

func TestChatTimeoutMessageNamesTheConfiguredMinutes(t *testing.T) {
	_, message, fields := chatOutputFailure(&orchestrator.RunOutputError{
		Reason:         orchestrator.RunOutputDeadline,
		DeadlineSource: orchestrator.RunDeadlineAgent,
		Limit:          3 * time.Minute,
	})
	if message != "The agent exceeded its time limit (3 min). Files saved so far are kept. Increase the limit in the agent settings." || fields["timeout_seconds"] != 180 {
		t.Fatalf("unexpected timeout message and metadata: %q, %v", message, fields)
	}
}
