package orchestrator

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/provider"
)

// Chat v5 B1: after "Answer again" or an edit of the last message, the
// replaced turn must not reach the model on any adapter. The prompt is the
// command each adapter actually builds, plus stdin when the adapter uses it.
func TestComposedPrompt_SkipsSupersededTurn_AllAdapters(t *testing.T) {
	const (
		oldAnswer    = "OLD-ANSWER-the-zeppelin-is-mauve"
		question     = "QUESTION-what-colour-is-the-zeppelin"
		editedFrom   = "ORIGINAL-wording-before-the-edit"
		editedAnswer = "ANSWER-TO-ORIGINAL-wording"
	)
	cases := []struct {
		name  string
		build func(t *testing.T, store *conversation.Store, chat string)
		// what the prompt must contain exactly once / never
		once  string
		never []string
	}{
		{
			name: "answer_again",
			build: func(t *testing.T, store *conversation.Store, chat string) {
				appendRows(t, store, chat,
					conversation.Message{ID: "u0", Role: conversation.RoleUser, Content: "earlier question"},
					conversation.Message{ID: "a0", Role: conversation.RoleAssistant, Content: "earlier answer"},
					conversation.Message{ID: "u1", Role: conversation.RoleUser, Content: question},
					conversation.Message{ID: "a1", RunID: "r1", Role: conversation.RoleAssistant, Content: oldAnswer},
				)
				if _, err := store.Supersede(context.Background(), chat, conversation.SupersedeRecord{MessageIDs: []string{"a1"}, Reason: conversation.SupersedeAnswerAgain, ByMessageID: "u1"}); err != nil {
					t.Fatal(err)
				}
			},
			once:  question,
			never: []string{oldAnswer},
		},
		{
			name: "edit_last",
			build: func(t *testing.T, store *conversation.Store, chat string) {
				appendRows(t, store, chat,
					conversation.Message{ID: "u0", Role: conversation.RoleUser, Content: "earlier question"},
					conversation.Message{ID: "a0", Role: conversation.RoleAssistant, Content: "earlier answer"},
					conversation.Message{ID: "u1", Role: conversation.RoleUser, Content: editedFrom},
					conversation.Message{ID: "a1", RunID: "r1", Role: conversation.RoleAssistant, Content: editedAnswer},
				)
				if _, err := store.Supersede(context.Background(), chat, conversation.SupersedeRecord{MessageIDs: []string{"u1", "a1"}, Reason: conversation.SupersedeEdit, ByMessageID: "u2"}); err != nil {
					t.Fatal(err)
				}
				appendRows(t, store, chat, conversation.Message{ID: "u2", Role: conversation.RoleUser, Content: question})
			},
			once:  question,
			never: []string{editedFrom, editedAnswer},
		},
	}
	for _, adapter := range []string{"CLAUDE_CODE", "CODEX_CLI", "OPENCODE"} {
		for _, tc := range cases {
			t.Run(adapter+"/"+tc.name, func(t *testing.T) {
				_, store := newConvOrchestrator(t)
				o := New(mockContainerForMemory(map[string]string{}), newMemState(), slog.New(slog.NewTextHandler(io.Discard, nil)))
				o.convStore = store
				chat := "chat-" + tc.name
				tc.build(t, store, chat)
				var reports []ContextReport
				req := AgentRunRequest{
					CLIAdapter: adapter, AgentSlug: "eva", AgentID: "agent", ChatID: chat, ContainerID: "c",
					SystemPrompt: "You are Eva.", UserMessage: question, ChatVisibility: "private",
					OnContextReport: func(r ContextReport) { reports = append(reports, r) },
				}
				if err := o.assembleSystemPrompt(context.Background(), &req); err != nil {
					t.Fatal(err)
				}
				prompt := strings.Join(BuildCLICommand(req), "\n")
				if getAdapter(adapter).PromptViaStdin(req) {
					prompt += "\n" + req.UserMessage
				}
				if !strings.Contains(prompt, "earlier answer") {
					t.Fatalf("live history missing from the %s prompt:\n%s", adapter, prompt)
				}
				if n := strings.Count(prompt, tc.once); n != 1 {
					t.Fatalf("%s prompt carries the question %d times, want 1:\n%s", adapter, n, prompt)
				}
				for _, gone := range tc.never {
					if strings.Contains(prompt, gone) {
						t.Fatalf("%s prompt carries superseded text %q:\n%s", adapter, gone, prompt)
					}
				}
				if len(reports) != 1 || reports[0].HistoryMessages != 2 || reports[0].PromptTokens <= 0 || reports[0].HistoryTokens <= 0 || reports[0].HistoryBudgetTokens <= 0 {
					t.Fatalf("context report = %+v", reports)
				}
			})
		}
	}
}

func appendRows(t *testing.T, store *conversation.Store, chat string, msgs ...conversation.Message) {
	t.Helper()
	for _, m := range msgs {
		if err := store.Append(context.Background(), chat, m); err != nil {
			t.Fatal(err)
		}
	}
}

type fixedSummarizer struct{ text string }

func (f fixedSummarizer) Summarize(context.Context, string) (string, error) { return f.text, nil }

// Chat v5 B5: the report says how many older messages were summarised and
// carries the summary body for the bridge, never in the JSON payload.
func TestContextReport_SummarisedOverflow(t *testing.T) {
	o, store := newConvOrchestrator(t)
	o.SetConversationSummarizer(fixedSummarizer{text: "Earlier the user and Eva agreed on mauve."})
	for i := 0; i < 40; i++ {
		role := conversation.RoleUser
		if i%2 == 1 {
			role = conversation.RoleAssistant
		}
		appendRows(t, store, "long", conversation.Message{ID: "m" + string(rune('a'+i%26)) + time.Unix(int64(i), 0).Format("150405"), Role: role, Content: strings.Repeat("word ", 200)})
	}
	appendRows(t, store, "long", conversation.Message{ID: "now", Role: conversation.RoleUser, Content: "current"})
	_, stats := o.buildConversationContextWithStats(context.Background(), "long", 4000)
	report := newContextReport(stats, 4000)
	if !report.Summarized || report.SummarizedMessages == 0 || report.DroppedMessages != 0 || report.Summary == "" || report.HistoryMessages == 0 {
		t.Fatalf("report = %+v", report)
	}
	if report.SummarizedMessages+report.HistoryMessages != 40 {
		t.Fatalf("summarised %d + verbatim %d must cover the 40 earlier messages", report.SummarizedMessages, report.HistoryMessages)
	}
	o2, store2 := newConvOrchestrator(t)
	for i := 0; i < 40; i++ {
		appendRows(t, store2, "long", conversation.Message{ID: "d" + time.Unix(int64(i), 0).Format("150405"), Role: conversation.RoleAssistant, Content: strings.Repeat("word ", 200)})
	}
	_, stats = o2.buildConversationContextWithStats(context.Background(), "long", 4000)
	report = newContextReport(stats, 4000)
	if report.Summarized || report.DroppedMessages == 0 || report.SummarizedMessages != 0 || report.Summary != "" {
		t.Fatalf("truncation report = %+v", report)
	}
}

func TestModelContextWindow(t *testing.T) {
	for model, want := range map[string]int{
		"claude-opus-5": 200_000, "claude-sonnet-4-6[1m]": 1_000_000, "opus": 200_000,
		"gpt-5-codex": 0, "": 0, "openrouter/some-model": 0,
	} {
		if got := modelContextWindow(model); got != want {
			t.Errorf("modelContextWindow(%q) = %d, want %d", model, got, want)
		}
	}
}

// Chat v5 B2: Codex closes its turn only on SIGINT.
func TestStopSignalFor(t *testing.T) {
	cases := []struct {
		adapter string
		elapsed time.Duration
		want    string
	}{
		{"CODEX_CLI", 0, "INT"},
		{"CODEX_CLI", codexInterruptGrace - time.Millisecond, "INT"},
		{"CODEX_CLI", codexInterruptGrace, "TERM"},
		{"CODEX_CLI", codexInterruptGrace + stopTermGrace, "KILL"},
		{"CLAUDE_CODE", 0, "TERM"},
		{"CLAUDE_CODE", stopTermGrace - time.Millisecond, "TERM"},
		{"CLAUDE_CODE", stopTermGrace, "KILL"},
		{"OPENCODE", 0, "TERM"},
		{"", 0, "TERM"},
	}
	for _, c := range cases {
		if got := stopSignalFor(c.adapter, c.elapsed); got != c.want {
			t.Errorf("stopSignalFor(%q, %v) = %s, want %s", c.adapter, c.elapsed, got, c.want)
		}
	}
	for code, want := range map[int]bool{143: true, 137: true, 130: true, 0: false, 1: false} {
		if got := isStopExit(code, false); got != want {
			t.Errorf("isStopExit(%d,false) = %v", code, got)
		}
	}
	if !isStopExit(1, true) || isStopExit(0, true) {
		t.Error("after SIGINT any nonzero exit is the stop, a clean exit is not")
	}
	if got := managedDirectRunProbeAtSignal("/tmp/x.pid", "rm -rf /"); !strings.Contains(got, "/bin/kill -TERM ") {
		t.Fatalf("unknown signal must fall back to TERM: %s", got)
	}
}

// StopRunAt sends SIGINT to a Codex run's process group (direct exec and the
// tmux pane), escalates over time, and leaves Claude on SIGTERM.
func TestStopRunAt_CodexInterruptsThenEscalates(t *testing.T) {
	var mu sync.Mutex
	var scripts []string
	o := New(&mockContainer{execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		mu.Lock()
		scripts = append(scripts, strings.Join(cfg.Cmd, " "))
		mu.Unlock()
		return &provider.ExecResult{Reader: io.NopCloser(strings.NewReader("PRESENT\n"))}, nil
	}}, newMemState(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Unix(1000, 0)
	o.stopNow = func() time.Time { return now }
	codex := RunLocation{ContainerID: "c", AgentSlug: "eva", RunID: "run-codex"}
	release := o.trackStopAdapter(codex.RunID, "CODEX_CLI")
	defer release()

	last := func() string { mu.Lock(); defer mu.Unlock(); return scripts[len(scripts)-1] }
	if _, err := o.StopRunAt(context.Background(), codex); err != nil {
		t.Fatal(err)
	}
	first := last()
	if !strings.Contains(first, "kill -INT \"${crewship_p") || strings.Contains(first, "kill -TERM \"${crewship_p") {
		t.Fatalf("first Codex stop must interrupt, not terminate:\n%s", first)
	}
	if !strings.Contains(first, tmuxPaneIdentityFile("eva", "run-codex")) {
		t.Fatalf("Codex stop must interrupt the tmux pane group too:\n%s", first)
	}
	if !o.stopInterrupted(codex.RunID) {
		t.Fatal("interrupt delivery not recorded")
	}
	now = now.Add(codexInterruptGrace)
	if _, err := o.StopRunAt(context.Background(), codex); err != nil {
		t.Fatal(err)
	}
	if s := last(); !strings.Contains(s, "kill -TERM \"${crewship_p") || strings.Contains(s, "kill -INT \"${crewship_p") {
		t.Fatalf("after the grace period the stop must fall back to TERM:\n%s", s)
	}
	now = now.Add(stopTermGrace)
	if _, err := o.StopRunAt(context.Background(), codex); err != nil {
		t.Fatal(err)
	}
	if s := last(); !strings.Contains(s, "kill -KILL \"${crewship_p") {
		t.Fatalf("a Codex process that ignores TERM must be killed:\n%s", s)
	}

	claude := RunLocation{ContainerID: "c", AgentSlug: "eva", RunID: "run-claude"}
	defer o.trackStopAdapter(claude.RunID, "CLAUDE_CODE")()
	if _, err := o.StopRunAt(context.Background(), claude); err != nil {
		t.Fatal(err)
	}
	if s := last(); !strings.Contains(s, "kill -TERM \"${crewship_p") || strings.Contains(s, "kill -INT \"${crewship_p") {
		t.Fatalf("a Claude stop starts with SIGTERM:\n%s", s)
	}
	release()
	if o.stopSignal(codex.RunID) != "TERM" {
		t.Fatal("a finished run falls back to TERM")
	}
}
