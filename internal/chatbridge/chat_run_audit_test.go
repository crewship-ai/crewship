package chatbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

type auditedToolEvent struct {
	Kind, ID, Body string
	Failed         bool
}

func auditToolEvent(kind, body string, metadata any) (auditedToolEvent, bool) {
	if kind != "tool_call" && kind != "tool_result" {
		return auditedToolEvent{}, false
	}
	fields, _ := metadata.(map[string]any)
	idKey := "tool_id"
	if kind == "tool_result" {
		idKey = "tool_use_id"
	}
	id, _ := fields[idKey].(string)
	if kind == "tool_call" {
		body = ""
	}
	failed, _ := fields["is_error"].(bool)
	return auditedToolEvent{Kind: kind, ID: id, Body: body, Failed: failed}, true
}

func TestChatRunAuditLargeClaudeToolEvents(t *testing.T) {
	for _, tc := range []struct {
		name            string
		calls, inputLen int
		terminalDelta   bool
	}{
		{"small_control", 2, 32, true},
		{"one_large_tool", 1, 95 << 10, true},
		{"aggregate_over_one_mib", 13, 90 << 10, true},
		{"terminal_text_without_delta", 2, 15 << 10, false},
		{"replayed_tool_frames", 1, 15 << 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var expected []auditedToolEvent
			var lock sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := r.Header.Get("X-Synthetic-Tool-ID")
				var args map[string]string
				if err := json.NewDecoder(r.Body).Decode(&args); err != nil || len(args["value"]) != tc.inputLen {
					http.Error(w, "invalid synthetic arguments", http.StatusBadRequest)
					return
				}
				body := fmt.Sprintf("synthetic refusal for %s", id)
				lock.Lock()
				expected = append(expected, auditedToolEvent{"tool_call", id, "", false}, auditedToolEvent{"tool_result", id, body, true})
				lock.Unlock()
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = fmt.Fprint(w, body)
			}))
			defer server.Close()

			var wire bytes.Buffer
			encoder := json.NewEncoder(&wire)
			emit := func(event any) {
				t.Helper()
				if err := encoder.Encode(event); err != nil {
					t.Fatal(err)
				}
			}
			assistant := func(block map[string]any) {
				emit(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{block}}})
			}
			delta := func(kind, field, value string) {
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": kind, field: value},
				}})
			}
			delta("text_delta", "text", "before tools")
			assistant(map[string]any{"type": "text", "text": "before tools"})
			for i := range tc.calls {
				id := fmt.Sprintf("synthetic-%d", i)
				args := map[string]string{"value": strings.Repeat("a", tc.inputLen), "call": id}
				raw, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				for len(raw) > 0 {
					fragment := min(96, len(raw))
					delta("input_json_delta", "partial_json", string(raw[:fragment]))
					raw = raw[fragment:]
				}
				payload, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, bytes.NewReader(payload))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Synthetic-Tool-ID", id)
				res, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				var result bytes.Buffer
				_, err = result.ReadFrom(res.Body)
				_ = res.Body.Close()
				if err != nil || res.StatusCode != http.StatusUnprocessableEntity {
					t.Fatalf("synthetic MCP call %s returned %d: %v", id, res.StatusCode, err)
				}
				call := map[string]any{"type": "tool_use", "name": "mcp__crewship-routines__craft_sheet_apply", "id": id, "input": args}
				outcome := map[string]any{"type": "user", "message": map[string]any{"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": id, "content": result.String(), "is_error": true},
				}}}
				assistant(call)
				if tc.name == "replayed_tool_frames" {
					assistant(call)
				}
				emit(outcome)
				if tc.name == "replayed_tool_frames" {
					emit(outcome)
				}
			}
			if tc.terminalDelta {
				delta("text_delta", "text", "after tools")
			}
			assistant(map[string]any{"type": "text", "text": "after tools"})
			emit(map[string]any{"type": "result", "subtype": "success", "result": "after tools", "is_error": false})
			if tc.name == "aggregate_over_one_mib" && wire.Len() <= 1<<20 {
				t.Fatal("aggregate did not cross 1 MiB")
			}

			dir := t.TempDir()
			logger := slog.New(slog.DiscardHandler)
			db := testutil.MigratedDB(t).DB
			for _, statement := range []string{
				`INSERT INTO workspaces(id,name,slug) VALUES('ws-1','Workspace','audit-workspace')`,
				`INSERT INTO users(id,email) VALUES('user-1','audit-user@example.test')`,
				`INSERT INTO agents(id,workspace_id,name,slug) VALUES('agent-1','ws-1','Agent','audit-agent')`,
				`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('audit-synthetic','ws-1','agent-1','user-1','private')`,
			} {
				if _, err := db.ExecContext(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}
			conv := conversation.NewStore(dir, logger, conversation.WithDB(db))
			log := logcollector.NewWriter(dir, logger)
			resolver := &capResolver{info: baseInfo()}
			container := &scriptedContainer{agentOutput: wire.String()}
			b := testBridgeWithContainer(t, resolver, container)
			b.convStore, b.logWriter = conv, log
			defer conv.Close()
			defer log.Close()

			checkEvents := func(stage string, received []auditedToolEvent) {
				t.Helper()
				lock.Lock()
				defer lock.Unlock()
				if !reflect.DeepEqual(received, expected) {
					t.Errorf("%s received %v, want %v", stage, received, expected)
				}
			}
			var live []auditedToolEvent
			err := b.HandleChatMessage(t.Context(), "user-1", "audit-synthetic", "edit the synthetic sheet", func(event ws.ChatEvent) {
				if record, ok := auditToolEvent(event.Type, event.Content, event.Metadata); ok {
					live = append(live, record)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			checkEvents("live parser", live)

			records, err := logcollector.NewReader(dir).ReadAgentLogs(resolver.info.CrewID, resolver.info.AgentSlug, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			var audited []auditedToolEvent
			for _, entry := range records {
				if record, ok := auditToolEvent(entry.Event, entry.Content, entry.Metadata); ok {
					audited = append(audited, record)
				}
			}
			checkEvents("audit log", audited)

			rows, err := os.ReadFile(dir + "/conversations/audit-synthetic.jsonl")
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("wire %d bytes, conversation JSONL %d bytes", wire.Len(), len(rows))
			messages, err := conv.Read(t.Context(), "audit-synthetic", 0, 0)
			if err != nil || len(messages) != 2 {
				t.Fatalf("conversation reload: %d messages: %v", len(messages), err)
			}
			var persisted []auditedToolEvent
			for _, part := range messages[1].Parts {
				if record, ok := auditToolEvent(part.Type, part.Content, part.Metadata); ok {
					persisted = append(persisted, record)
				}
			}
			checkEvents("persisted message", persisted)
			if len(messages[1].RunResults) != 1 || messages[1].RunResults[0].Content != "after tools" {
				t.Fatalf("terminal result missing in the durable message")
			}
			var status string
			var archive []byte
			if err := db.QueryRowContext(t.Context(), `SELECT status, wire FROM chat_run_audits WHERE chat_id=? AND run_id=?`,
				"audit-synthetic", messages[1].RunID).Scan(&status, &archive); err != nil || status != conversation.RunAuditArchived {
				t.Fatalf("archive status %s: %v", status, err)
			}
			var frames []struct {
				Type    string
				Message struct {
					Content []struct {
						Type      string
						ID        string
						ToolUseID string `json:"tool_use_id"`
						Content   string
						IsError   bool `json:"is_error"`
					}
				}
			}
			if err := json.Unmarshal(archive, &frames); err != nil || len(frames) == 0 || frames[len(frames)-1].Type != "result" {
				t.Fatalf("archive has no terminal frame: %v", err)
			}
			var archived []auditedToolEvent
			seenCalls, seenResults := map[string]bool{}, map[string]bool{}
			for _, frame := range frames {
				for _, block := range frame.Message.Content {
					switch {
					case block.Type == "tool_use" && !seenCalls[block.ID]:
						seenCalls[block.ID] = true
						archived = append(archived, auditedToolEvent{"tool_call", block.ID, "", false})
					case block.Type == "tool_result" && !seenResults[block.ToolUseID]:
						seenResults[block.ToolUseID] = true
						archived = append(archived, auditedToolEvent{"tool_result", block.ToolUseID, block.Content, block.IsError})
					}
				}
			}
			checkEvents("retained wire, unique tool events", archived)
			if !strings.Contains(messages[1].Content, "after tools") {
				t.Errorf("final assistant text missing after reload: %q", messages[1].Content)
			}
		})
	}
}

func TestChatRunAuditMissingTerminalIsVisibleAfterReload(t *testing.T) {
	output := claudeSuccessOutput(1)
	output = output[:strings.LastIndex(output, `{"type":"result"`)]
	resolver := &capResolver{info: baseInfo()}
	provider := &scriptedContainer{agentOutput: output}
	bridge := testBridgeWithContainer(t, resolver, provider)

	const message = "The agent exited before sending its final result."
	var sawError bool
	err := bridge.HandleChatMessage(t.Context(), "user-1", "audit-incomplete", "check audit loss", func(event ws.ChatEvent) {
		if event.Type == "error" && event.Content == message {
			sawError = true
		}
	})
	var outputErr *orchestrator.RunOutputError
	if !errors.As(err, &outputErr) || outputErr.Reason != orchestrator.RunOutputMissing || !sawError {
		t.Fatalf("run error %v, surfaced=%v", err, sawError)
	}
	if len(resolver.runUpdates) != 1 || resolver.runUpdates[0].status != "FAILED" {
		t.Fatalf("run updates %v", resolver.runUpdates)
	}
	messages, err := bridge.convStore.Read(t.Context(), "audit-incomplete", 0, 0)
	if err != nil || len(messages) != 2 {
		t.Fatalf("reload: %d messages, %v", len(messages), err)
	}
	parts := messages[1].Parts
	if len(parts) == 0 || parts[len(parts)-1].Type != "error" || parts[len(parts)-1].Content != message {
		t.Fatalf("missing durable incomplete marker: %v", parts)
	}
}

type brokenAuditReader struct {
	io.ReadCloser
}

func (r brokenAuditReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

type interruptedAuditContainer struct {
	*scriptedContainer
}

func (c *interruptedAuditContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	result, err := c.scriptedContainer.Exec(ctx, cfg)
	if err == nil && result.ExecID == "agent-exec" {
		result.Reader = brokenAuditReader{result.Reader}
	}
	return result, err
}

func TestChatRunAuditKeepsReaderErrorSeparateFromTheResult(t *testing.T) {
	for _, tc := range []struct {
		name             string
		result           bool
		rejectAuditWrite bool
	}{
		{name: "completed result keeps incomplete archive", result: true},
		{name: "reader error and audit write error remain distinct", rejectAuditWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const chatID = "audit-reader-error"
			ctx := t.Context()
			db := testutil.MigratedDB(t).DB
			for _, statement := range []string{
				`INSERT INTO workspaces(id,name,slug) VALUES('ws-1','Workspace','audit-workspace')`,
				`INSERT INTO users(id,email) VALUES('user-1','audit-user@example.test')`,
				`INSERT INTO agents(id,workspace_id,name,slug) VALUES('agent-1','ws-1','Agent','audit-agent')`,
				`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('audit-reader-error','ws-1','agent-1','user-1','private')`,
			} {
				if _, err := db.ExecContext(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			if tc.rejectAuditWrite {
				_, err := db.ExecContext(ctx, `CREATE TRIGGER reject_test_audit_write BEFORE UPDATE ON chat_run_audits
					BEGIN SELECT RAISE(ABORT, 'synthetic archive write failure'); END`)
				if err != nil {
					t.Fatal(err)
				}
			}
			output := claudeSuccessOutput(1)
			if !tc.result {
				output = output[:strings.LastIndex(output, `{"type":"result"`)]
			}
			resolver := &capResolver{info: baseInfo()}
			container := &interruptedAuditContainer{&scriptedContainer{agentOutput: output}}
			bridge := testBridgeWithContainer(t, resolver, container)
			bridge.convStore = conversation.NewStore(t.TempDir(), slog.New(slog.DiscardHandler), conversation.WithDB(db))
			defer bridge.convStore.Close()
			err := bridge.HandleChatMessage(ctx, "user-1", chatID, "verify audit", func(ws.ChatEvent) {})
			wantStatus := "COMPLETED"
			if tc.result {
				if err != nil {
					t.Fatalf("transport failure after the result changed the outcome: %v", err)
				}
			} else {
				wantStatus = "FAILED"
				var outputErr *orchestrator.RunOutputError
				if !errors.As(err, &outputErr) || outputErr.Reason != orchestrator.RunOutputReader ||
					!errors.Is(err, orchestrator.ErrRunOutputIncomplete) {
					t.Fatalf("expected reader and audit failures, got %v", err)
				}
			}
			if len(resolver.runUpdates) != 1 || resolver.runUpdates[0].status != wantStatus ||
				resolver.runUpdates[0].metadata["audit_incomplete"] != true {
				t.Fatalf("run updates %v", resolver.runUpdates)
			}
			update := resolver.runUpdates[0]
			if !tc.result && update.metadata["reason"] != orchestrator.RunOutputReader {
				t.Fatalf("missing reader reason: %v", update.metadata)
			}
			if tc.result {
				// A second publication attempt must reject the incomplete row.
				if err := bridge.convStore.PublishRunAudit(ctx, chatID, update.runID); err == nil {
					t.Fatal("publication accepted the interrupted capture")
				}
			}
			var auditStatus string
			if err := db.QueryRowContext(ctx, `SELECT status FROM chat_run_audits WHERE chat_id=? AND run_id=?`, chatID, update.runID).Scan(&auditStatus); err != nil {
				t.Fatal(err)
			}
			if auditStatus != conversation.RunAuditIncomplete {
				t.Fatalf("archive status = %q, want incomplete", auditStatus)
			}
		})
	}
}

func TestChatRunAuditComparesReplayedEnvelopeContent(t *testing.T) {
	const first = `{"type":"stream_event","uuid":"first","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"begin "}}}` + "\n"
	const second = `{"type":"stream_event","uuid":"second","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"finish"}}}` + "\n"
	const actual = `{"type":"assistant","uuid":"assistant","message":{"content":[{"type":"text","text":"begin finish"}]}}` + "\n"
	const terminal = `{"type":"result","subtype":"success","result":"finished"}` + "\n"
	for _, tc := range []struct {
		name, duplicate string
		wantErr         error
	}{{"identical_replay", second, nil}, {"conflicting_uuid", strings.Replace(second, "finish", "altered", 1), orchestrator.ErrRunOutputIncomplete}} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &capResolver{info: baseInfo()}
			bridge := testBridgeWithContainer(t, resolver, &scriptedContainer{agentOutput: first + second + tc.duplicate + actual + terminal})
			err := bridge.HandleChatMessage(t.Context(), "user-1", "audit-envelope-replay", "verify replay", func(ws.ChatEvent) {})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("run error %v, want %v", err, tc.wantErr)
			}
			messages, err := bridge.convStore.Read(t.Context(), "audit-envelope-replay", 0, 0)
			if err != nil || len(messages) != 2 || messages[1].Content != "begin finish" {
				t.Fatalf("canonical text after replay: %+v, %v", messages, err)
			}
		})
	}
}

func TestChatRunAuditFailureFallbackDoesNotConfirmACompleteTurn(t *testing.T) {
	info := baseInfo()
	bridge := testBridgeWithContainer(t, &capResolver{info: info}, &scriptedContainer{})
	parts := []conversation.Part{{Type: "tool_result", Content: strings.Repeat("a", 16<<20)}}
	if complete := bridge.persistInBandFailureTurn(t.Context(), "audit-fallback", info, "", parts, nil, "CLI failed", false); complete {
		t.Fatal("system fallback was mistaken for a complete failure turn")
	}
	messages, err := bridge.convStore.Read(t.Context(), "audit-fallback", 0, 0)
	if err != nil || len(messages) != 1 || messages[0].Role != conversation.RoleSystem || messages[0].Content != "CLI failed "+orchestrator.ErrRunOutputIncomplete.Error() {
		t.Fatalf("missing incomplete system turn after large record: %+v, %v", messages, err)
	}
}

func TestChatRunAuditChecksToolStartAgainstLateResult(t *testing.T) {
	const start = `{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"observed-tool","name":"Test","input":{}}}}` + "\n"
	const call = `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"observed-tool","name":"Test","input":{"synthetic":"input"}}]}}` + "\n"
	const receipt = `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"observed-tool","content":"synthetic receipt"}]}}` + "\n"
	const terminal = `{"type":"result","result":"finished"}` + "\n"
	for _, tc := range []struct {
		name, stream string
		wantErr      error
	}{
		{"missing_call_and_receipt", start + terminal, orchestrator.ErrRunOutputIncomplete},
		{"missing_receipt", start + call + terminal, orchestrator.ErrRunOutputIncomplete},
		{"late_receipt", start + call + terminal + receipt, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &capResolver{info: baseInfo()}
			bridge := testBridgeWithContainer(t, resolver, &scriptedContainer{agentOutput: tc.stream})
			err := bridge.HandleChatMessage(t.Context(), "user-1", "audit-tool-start", "verify tool", func(ws.ChatEvent) {})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("run error %v, want %v", err, tc.wantErr)
			}
			messages, err := bridge.convStore.Read(t.Context(), "audit-tool-start", 0, 0)
			if err != nil || len(messages) != 2 {
				t.Fatalf("reload after tool audit: messages=%d err=%v", len(messages), err)
			}
			expected := orchestrator.ErrRunOutputIncomplete.Error()
			if tc.wantErr == nil {
				expected = "synthetic receipt"
			}
			parts := messages[1].Parts
			if len(parts) == 0 || parts[len(parts)-1].Content != expected {
				t.Fatalf("reload did not preserve the expected outcome %q: %+v", expected, parts)
			}
		})
	}
}

// The agent CLI reports a refused tool call with a system/permission_denied
// frame whose "message" is the refusal text, not a turn envelope. A run that
// recovers from such a refusal is complete; only a turn frame whose message
// cannot be read loses content.
func TestChatRunAuditAcceptsPermissionDeniedNotice(t *testing.T) {
	const start = `{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"denied-tool","name":"Bash","input":{}}}}` + "\n"
	const call = `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"denied-tool","name":"Bash","input":{"command":"curl"}}]}}` + "\n"
	const denied = `{"type":"system","subtype":"permission_denied","tool_name":"Bash","tool_use_id":"denied-tool","decision_reason_type":"other","message":"The command needs explicit approval.","uuid":"denied-notice","session_id":"s"}` + "\n"
	const receipt = `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"denied-tool","is_error":true,"content":"The command needs explicit approval."}]}}` + "\n"
	const answer = `{"type":"assistant","message":{"content":[{"type":"text","text":"I could not run that command."}]}}` + "\n"
	const brokenTurn = `{"type":"assistant","message":"lost turn"}` + "\n"
	const terminal = `{"type":"result","subtype":"success","result":"I could not run that command."}` + "\n"
	for _, tc := range []struct {
		name, stream string
		wantErr      error
	}{
		{"permission_denied_notice", start + call + denied + receipt + answer + terminal, nil},
		{"unreadable_turn", start + call + receipt + brokenTurn + answer + terminal, orchestrator.ErrRunOutputIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &capResolver{info: baseInfo()}
			bridge := testBridgeWithContainer(t, resolver, &scriptedContainer{agentOutput: tc.stream})
			err := bridge.HandleChatMessage(t.Context(), "user-1", "audit-permission-denied", "run it", func(ws.ChatEvent) {})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("run error %v, want %v", err, tc.wantErr)
			}
			want := "COMPLETED"
			if tc.wantErr != nil {
				want = "FAILED"
			}
			if len(resolver.runUpdates) != 1 || resolver.runUpdates[0].status != want {
				t.Fatalf("run updates %v, want %s", resolver.runUpdates, want)
			}
		})
	}
}
