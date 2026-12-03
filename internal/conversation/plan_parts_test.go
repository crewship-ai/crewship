package conversation

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/logging"
)

// A Claude Code TodoWrite call is the chat's plan (Chat v5 K1/P7). Its input
// is kept with the saved reply, so the plan card and the Work tab rebuild it
// after a reload: the tool_call part keeps tool_name, tool_id and the todos.
func TestTodoWritePlanSurvivesAReload(t *testing.T) {
	store := NewStore(t.TempDir(), logging.New("error", "json", nil))
	acc := NewPartAccumulator()
	todos := []any{
		map[string]any{"content": "Read the order", "activeForm": "Reading the order", "status": "completed"},
		map[string]any{"content": "Confirm the review", "activeForm": "Confirming the review", "status": "in_progress"},
	}
	acc.Add("text", "Here is my plan.", nil)
	acc.Add("tool_call", "TodoWrite", map[string]any{"tool_name": "TodoWrite", "tool_id": "toolu_1", "input": map[string]any{"todos": todos}})
	acc.Add("tool_result", "Todos have been modified", map[string]any{"tool_use_id": "toolu_1"})
	ctx := context.Background()
	if err := store.Append(ctx, "chat-plan", Message{ID: "m-1", Role: RoleAssistant, Content: "Here is my plan.", Parts: acc.Parts(), Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	msgs, err := store.Read(ctx, "chat-plan", 0, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("read: %v %d", err, len(msgs))
	}
	var call *Part
	for i := range msgs[0].Parts {
		if msgs[0].Parts[i].Type == "tool_call" {
			call = &msgs[0].Parts[i]
		}
	}
	if call == nil || call.ToolName != "TodoWrite" || call.ToolID != "toolu_1" {
		t.Fatalf("tool_call part = %+v", call)
	}
	raw, _ := json.Marshal(call.Metadata)
	var meta struct {
		Input struct {
			Todos []struct {
				Content string `json:"content"`
				Status  string `json:"status"`
			} `json:"todos"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil || len(meta.Input.Todos) != 2 || meta.Input.Todos[1].Content != "Confirm the review" || meta.Input.Todos[1].Status != "in_progress" {
		t.Fatalf("todos after reload = %s", raw)
	}
}
