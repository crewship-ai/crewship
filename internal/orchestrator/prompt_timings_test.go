package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/provider"
)

type slowRecaller struct{ delay time.Duration }

func (r slowRecaller) Recall(context.Context, EpisodicRecallInput) (string, error) {
	time.Sleep(r.delay)
	return "", nil
}

type slowSummarizer struct {
	delay time.Duration
	err   error
}

func (s slowSummarizer) Summarize(context.Context, string) (string, error) {
	time.Sleep(s.delay)
	return "COMPACTED", s.err
}

func TestLaunchTimingsSplitThePromptPhase(t *testing.T) {
	const readDelay = 5 * time.Millisecond
	c := covNewRunContainer(covRunOpts{})
	base := c.route
	var reads int
	c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if cfg.Cmd[0] == "cat" || cfg.Cmd[0] == "ls" || slices.Contains(cfg.Cmd, "crewship-memory") {
			reads++
			time.Sleep(readDelay)
		}
		return base(cfg)
	}
	var logs bytes.Buffer
	o := New(c, newMemState(), slog.New(slog.NewJSONHandler(&logs, nil)))
	store := conversation.NewStore(t.TempDir(), covQuietLogger())
	t.Cleanup(func() { store.Close() })
	o.SetConversationStore(store)
	o.SetEpisodicRecall(slowRecaller{20 * time.Millisecond})
	req := covRunReq()
	req.MemoryEnabled = true
	appendMsg(t, store, req.ChatID, conversation.RoleAssistant, "earlier answer", "", time.Unix(1, 0))
	if err := o.RunAgent(t.Context(), req, nil); err != nil {
		t.Fatal(err)
	}

	var got map[string]any
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, `"agent launch timings"`) {
			if err := json.Unmarshal([]byte(line), &got); err != nil {
				t.Fatal(err)
			}
		}
	}
	num := func(key string) float64 {
		v, ok := got[key].(float64)
		if !ok {
			t.Fatalf("%s missing in %v", key, got)
		}
		return v
	}
	if reads == 0 || num("prompt_memory_reads") != float64(reads) {
		t.Errorf("prompt_memory_reads = %v, the container saw %d", got["prompt_memory_reads"], reads)
	}
	if minimum := float64(reads) * 5; num("prompt_memory_read_ms") < minimum {
		t.Errorf("prompt_memory_read_ms = %v, want at least %v", got["prompt_memory_read_ms"], minimum)
	}
	if num("prompt_recall_ms") < 20 {
		t.Errorf("prompt_recall_ms = %v, want at least 20", got["prompt_recall_ms"])
	}
	if sum := num("prompt_memory_read_ms") + num("prompt_history_ms") + num("prompt_recall_ms"); sum > num("prompt_ms")+1 {
		t.Errorf("parts take %v ms of a %v ms phase", sum, got["prompt_ms"])
	}
	if num("prompt_summary_ms") != 0 || got["run_id"] != req.RunID {
		t.Errorf("unexpected summary or run: %v", got)
	}
}

func TestCompactionEventCarriesSummarizerDuration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		summarizer ConversationSummarizer
		summarized bool
		timed      bool
	}{
		{"summarized", slowSummarizer{delay: 20 * time.Millisecond}, true, true},
		{"failed call", slowSummarizer{delay: 20 * time.Millisecond, err: errors.New("unavailable")}, false, true},
		{"no summarizer", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, store := newConvOrchestrator(t)
			fj := &captureJournal{}
			o.SetJournal(fj)
			if tc.summarizer != nil {
				o.SetConversationSummarizer(tc.summarizer)
			}
			_, stats := o.buildConversationContextWithStats(t.Context(), seedOverflowSession(t, store), 2000)
			o.emitCompactionEvent(t.Context(), AgentRunRequest{}, stats)
			if len(fj.entries) != 1 {
				t.Fatalf("entries = %d, want 1", len(fj.entries))
			}
			p := fj.entries[0].Payload
			ms, timed := p["summarize_ms"].(int64)
			if p["summarized"] != tc.summarized || timed != tc.timed || (timed && ms < 20) {
				t.Fatalf("payload = %v", p)
			}
		})
	}
}
