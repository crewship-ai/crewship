package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/runoutput"
)

// RetainedAnalysis reconstructs semantic CLI facts without replaying live
// actions, publishing messages or charging usage again. Metadata is bounded
// and already redacted by protected capture before it reaches this parser.
type RetainedAnalysis struct {
	Failed           bool
	Unknown          bool
	TerminalObserved bool
	ErrorMessage     string
	Metadata         map[string]any
	// Withheld: nobody can prove that the output is free of the run's secrets.
	Withheld bool
	secrets  []string
}

// AnalyzeRetainedRun masks nothing beyond what the capture did. Use it only for
// the outcome. Whatever is stored or shown comes from ReadRetainedRun.
func (o *Orchestrator) AnalyzeRetainedRun(ctx context.Context, run RunState) (RetainedAnalysis, error) {
	return o.analyzeRetainedRun(ctx, run, func(handler EventHandler) (EventHandler, func()) { return handler, func() {} }, nil)
}

// RetainedWithheldMessage takes the place of output that cannot be shown.
const RetainedWithheldMessage = "The agent's reply was recovered after a server restart, but it cannot be shown safely: the server can no longer check it for every secret the agent could use. " +
	"Check what the agent did before you send your message again."

// ReadRetainedRun replays the events a live observer of run would have
// received, through the scrubber of the live path. The capture redacts raw
// lines, where a secret streamed in pieces is never whole, so the values the
// run started with are needed again. Unless credentials provably include them
// all, the output is withheld and observe may have seen unmasked text, which
// the caller must drop.
func (o *Orchestrator) ReadRetainedRun(ctx context.Context, run RunState, credentials []Credential, observe EventHandler) (RetainedAnalysis, error) {
	secrets := o.retainedSecretValues(run, credentials)
	analysis, err := o.analyzeRetainedRun(ctx, run, func(handler EventHandler) (EventHandler, func()) {
		return o.wrapScrubHandler(handler, secrets)
	}, observe)
	if err != nil {
		return analysis, err
	}
	analysis.secrets = secrets
	if answer, _ := analysis.Metadata["assignment_result"].(string); !run.Output.Secrets.coveredBy(run.ID, secrets) || analysis.Exposes(answer) {
		analysis.Withhold()
	}
	return analysis, nil
}

// Exposes reports whether text holds a secret of the run. The scrubber masks
// every event, but text joined from several events can hold one again.
func (a *RetainedAnalysis) Exposes(text string) bool {
	for _, value := range a.secrets {
		if len(value) >= minRejoinedSecret && strings.Contains(text, value) {
			return true
		}
	}
	return false
}

// minRejoinedSecret is the shortest value the scrubber masks.
const minRejoinedSecret = 5

// Withhold drops everything the agent could have written and keeps the outcome
// and the counters.
func (a *RetainedAnalysis) Withhold() {
	a.Withheld = true
	kept, _ := countersOnly(a.Metadata).(map[string]any)
	if kept == nil {
		kept = map[string]any{}
	}
	kept["output_withheld"], kept["assignment_result"] = true, ""
	if !a.Failed && !a.Unknown {
		kept["assignment_result"] = RetainedWithheldMessage
	}
	a.Metadata = kept
	if a.ErrorMessage != "" {
		a.ErrorMessage = RetainedWithheldMessage
	}
}

// retainedCounterKeys may be kept of withheld metadata, at any depth, when their
// value is a number, a flag or a group of those.
var retainedCounterKeys = map[string]bool{
	"usage": true, "input_tokens": true, "output_tokens": true, "cached_input_tokens": true, "reasoning_output_tokens": true,
	"cache_creation_input_tokens": true, "cache_read_input_tokens": true, "total_cost_usd": true, "num_turns": true,
	"duration_ms": true, "duration_api_ms": true, "is_error": true, "in_band_error": true, "codex_terminal": true,
	"semantic_terminal_observed": true, "terminal_envelope_missing": true,
}

func countersOnly(v any) any {
	switch t := v.(type) {
	case bool, int, int64, float64:
		return v
	case map[string]any:
		out := map[string]any{}
		for key, inner := range t {
			if value := countersOnly(inner); retainedCounterKeys[key] && value != nil {
				out[key] = value
			}
		}
		return out
	}
	return nil
}

func (o *Orchestrator) analyzeRetainedRun(ctx context.Context, run RunState, wrap func(EventHandler) (EventHandler, func()), observe EventHandler) (RetainedAnalysis, error) {
	analysis := RetainedAnalysis{Metadata: map[string]any{}}
	directory, err := o.validatedHostRunDirectory(run)
	if err != nil {
		return analysis, err
	}
	adapter := getAdapter(run.Output.Adapter)
	parse := adapter.ParseStreamLine
	if factory, ok := adapter.(streamLineParserFactory); ok {
		parse = factory.NewStreamLineParser()
	}
	var inBand inBandFailure
	var text strings.Builder
	structured := adapter.UseStreamJSON()
	handler, flush := wrap(func(event AgentEvent) {
		if !structured {
			if observe != nil {
				observe(event)
			}
			return
		}
		inBand.observe(event)
		if event.Type == "text" && text.Len() < 128*1024 {
			content := event.Content
			if remaining := 128*1024 - text.Len(); len(content) > remaining {
				content = content[:remaining]
			}
			text.WriteString(content)
		}
		metadata, _ := event.Metadata.(map[string]any)
		if event.Type == "result" {
			analysis.TerminalObserved = true
			for key, value := range metadata {
				analysis.Metadata[key] = value
			}
		}
		if event.Type == "system" {
			for _, key := range []string{"model", "session_id", "thread_id", "claude_code_version", "apiKeySource", "permissionMode"} {
				if value, ok := metadata[key]; ok {
					analysis.Metadata[key] = value
				}
			}
		}
		if observe != nil {
			observe(event)
		}
	})
	decoder, err := runoutput.NewLineDecoder(16*1024*1024, func(line runoutput.Line) error {
		if line.TornJSON() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if line.Stream == "stdout" && structured {
			parse(line.Data, handler)
		} else if line.Stream == "stdout" {
			handler(AgentEvent{Type: "text", Content: string(line.Data) + "\n"})
		} else if marker := codexStderrMarker(run.Output.Adapter, line.Data); marker != nil {
			parse(marker, handler)
		}
		data, err := json.Marshal(analysis.Metadata)
		if err != nil {
			return err
		}
		if len(data) > 256*1024 {
			return errors.New("retained semantic metadata exceeds limit")
		}
		return nil
	})
	if err != nil {
		return analysis, err
	}
	var terminal *runoutput.Result
	_, complete, err := runoutput.ReadCommitted(filepath.Join(directory, "output"), 0, func(record runoutput.Record) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := decoder.Push(record); err != nil {
			return err
		}
		if record.Kind == "exit" {
			terminal = &runoutput.Result{ExitCode: record.ExitCode, Reason: record.Reason}
		}
		return nil
	})
	if err != nil {
		return analysis, err
	}
	if !complete || terminal == nil {
		return analysis, errors.New("retained semantic analysis requires validated terminal output")
	}
	flush()
	analysis.Failed = inBand.failed() || terminal.ExitCode != 0 || terminal.Reason != "exited"
	if cause := inBand.Err(); cause != nil {
		analysis.ErrorMessage = cause.Error()
		analysis.Metadata["in_band_error"] = true
		analysis.Metadata["error_subtype"] = inBand.subtype
	}
	// Structured adapters should report a terminal result. Unknown success is
	// parked for reconciliation rather than fabricating a successful envelope.
	analysis.Unknown = structured && !analysis.TerminalObserved && !analysis.Failed
	// Streams can contain a complete-looking handoff before the CLI fails.
	// Keep diagnostics and the protected capture, but only publish a confirmed
	// answer for assignment projection.
	analysis.Metadata["assignment_result"] = ""
	if !analysis.Failed && !analysis.Unknown {
		analysis.Metadata["assignment_result"] = text.String()
	}
	analysis.Metadata["semantic_terminal_observed"] = analysis.TerminalObserved
	if analysis.Unknown {
		analysis.Metadata["terminal_envelope_missing"] = true
	}
	return analysis, nil
}
