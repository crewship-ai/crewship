package chatbridge

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/lookout"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// A chat turn whose container could not start used to say "Details are in the
// run journal", while nothing was written there: the turn fails before a run
// exists, so the real cause (for example a socket proxy whose host does not
// resolve) reached only the server log. The failure is now recorded as an
// agent.error journal entry, and the chat names a short, safe reason.

// runtimeJournalHint ends a container start refusal (classifyCrewRuntimeError).
const runtimeJournalHint = " Details are in the journal: `crewship journal --type agent.error`."

// runtimeStartErrorLimit bounds the redacted error text the journal keeps.
const runtimeStartErrorLimit = 2000

// runtimeStartCause names, in a few words that carry no daemon text, why the
// container runtime refused the start, or "" when the error does not say.
func runtimeStartCause(err error) string {
	if err == nil {
		return ""
	}
	lower := strings.ToLower(err.Error())
	var pull *dockerutil.PullError
	if errors.As(err, &pull) {
		return imagePullCause(strings.ToLower(pull.Error()))
	}
	late := strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timed out") || strings.Contains(lower, "timeout")
	switch {
	case strings.Contains(lower, "is still stopping"):
		// Before the generic timeout: the runtime answered, the container is
		// on its way down.
		return "the crew's container is still stopping, try again in a moment"
	case strings.Contains(lower, "no such host"):
		return "the server could not reach the container runtime (its host name does not resolve)"
	case strings.Contains(lower, "permission denied"):
		// Before the socket: a refused connection to it names it too, and the
		// runtime is running.
		return "the container runtime denied permission"
	case strings.Contains(lower, "cannot connect to the docker daemon"),
		// A request that ran out of time names the socket too, in its address:
		// the runtime was reached and did not answer.
		!late && (strings.Contains(lower, "docker.sock") || strings.Contains(lower, "podman.sock")):
		return "the server could not reach the container runtime socket"
	case strings.Contains(lower, "connection refused"):
		return "the container runtime refused the connection"
	case strings.Contains(lower, "no space left on device"):
		return "the disk is full (no space left on device)"
	case strings.Contains(lower, "pull access denied"),
		strings.Contains(lower, "manifest unknown"):
		return "the container image could not be pulled"
	case strings.Contains(lower, "pull") && late:
		// Before the generic timeout: a slow registry is not a runtime that
		// does not answer.
		return "the container image could not be pulled in time"
	case late:
		return "the container runtime did not answer in time"
	}
	return ""
}

// imagePullCause is runtimeStartCause for an image the runtime could not pull.
// It answered, so a host or a connection in the text is the registry's.
func imagePullCause(lower string) string {
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(lower, part) })
	}
	switch {
	case has("no space left on device"):
		return "the disk is full (no space left on device)"
	case has("toomanyrequests", "too many requests", "rate limit"):
		return "the image registry limits downloads from this server right now, try again later"
	case has("denied", "unauthorized", "forbidden", "authentication required"):
		return "the image registry refused access to the container image"
	case has("manifest unknown", "not found"):
		return "the container image was not found in its registry"
	case has("deadline exceeded", "timed out", "timeout"):
		return "the container image could not be pulled in time"
	}
	return "the download of the container image failed, try again in a moment"
}

// withRuntimeStartCause puts the short reason into a refusal message before
// its journal hint. A message without the hint (capacity, a capability
// refusal, an environment update) already names its cause and is kept.
func withRuntimeStartCause(msg, cause string) string {
	if cause == "" || !strings.Contains(msg, runtimeJournalHint) {
		return msg
	}
	return strings.Replace(msg, runtimeJournalHint, " Reason: "+cause+"."+runtimeJournalHint, 1)
}

// runtimeStartJournalEntry is the agent.error entry of a container start
// that failed for a chat turn. The error text is redacted and bounded; the
// journal is append-only, so nothing secret may reach it.
func runtimeStartJournalEntry(info *ChatInfo, chatID, reference, code, cause string, err error) orchestrator.JournalEntry {
	text := ""
	if err != nil {
		text, _ = lookout.Redact(err.Error())
		if len(text) > runtimeStartErrorLimit {
			text = text[:runtimeStartErrorLimit] + "…"
		}
	}
	summary := "Agent container could not be started"
	if cause != "" {
		summary += ": " + cause
	}
	payload := map[string]any{
		"phase":     "runtime_start",
		"code":      code,
		"chat_id":   chatID,
		"reference": reference,
		"error":     text,
	}
	if cause != "" {
		payload["reason"] = cause
	}
	return orchestrator.JournalEntry{
		WorkspaceID: info.WorkspaceID,
		CrewID:      info.CrewID,
		AgentID:     info.AgentID,
		Type:        string(journal.EntryAgentError),
		Severity:    "error",
		ActorType:   "system",
		ActorID:     info.AgentID,
		Summary:     summary,
		Payload:     payload,
	}
}

// recordRuntimeStartFailure writes the agent.error entry of a failed start.
func (b *Bridge) recordRuntimeStartFailure(ctx context.Context, info *ChatInfo, chatID, reference, code, cause string, err error) {
	if b.orch == nil || info == nil {
		return
	}
	b.orch.EmitJournal(context.WithoutCancel(ctx), runtimeStartJournalEntry(info, chatID, reference, code, cause, err))
}
