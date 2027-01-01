package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/scrubber"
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
}

func (o *Orchestrator) AnalyzeRetainedRun(ctx context.Context, run RunState) (RetainedAnalysis, error) {
	return o.analyzeRetainedRun(ctx, run, nil)
}

// ReadRetainedReply replays the events a live observer of run would have
// received, through the scrubber of the live path. The capture redacts the raw
// stream, where a secret streamed in pieces is never whole, so the joined reply
// needs the agent's credential values again.
func (o *Orchestrator) ReadRetainedReply(ctx context.Context, run RunState, credentials []Credential, handler EventHandler) (RetainedAnalysis, error) {
	secrets := collectSecretValues(AgentRunRequest{RunID: run.ID, Credentials: credentials})
	scrubbed, flush := o.wrapScrubHandler(handler, secrets)
	analysis, err := o.analyzeRetainedRun(ctx, run, scrubbed)
	flush()
	scrub := scrubber.New()
	scrub.AddSecretValues(secrets...)
	analysis.ErrorMessage = scrub.Scrub(analysis.ErrorMessage)
	return analysis, err
}

func (o *Orchestrator) analyzeRetainedRun(ctx context.Context, run RunState, observe EventHandler) (RetainedAnalysis, error) {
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
	handler := func(event AgentEvent) {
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
	}
	decoder, err := runoutput.NewLineDecoder(16*1024*1024, func(line runoutput.Line) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if line.Stream == "stdout" && adapter.UseStreamJSON() {
			parse(line.Data, handler)
		} else if line.Stream == "stdout" && observe != nil {
			observe(AgentEvent{Type: "text", Content: string(line.Data) + "\n"})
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
	analysis.Failed = inBand.failed() || terminal.ExitCode != 0 || terminal.Reason != "exited"
	if cause := inBand.Err(); cause != nil {
		analysis.ErrorMessage = cause.Error()
		analysis.Metadata["in_band_error"] = true
		analysis.Metadata["error_subtype"] = inBand.subtype
	}
	// Structured adapters should report a terminal result. Unknown success is
	// parked for reconciliation rather than fabricating a successful envelope.
	analysis.Unknown = adapter.UseStreamJSON() && !analysis.TerminalObserved && !analysis.Failed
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
