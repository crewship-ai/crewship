package work

import (
	"regexp"
	"strings"
)

// ReasonNotCreated is a start that the creation gate refused.
const ReasonNotCreated = "the agent was not started; no process was created"

// ReasonNotShown replaces a reason the ledger did not write itself.
const ReasonNotShown = "the cause is not shown because it may contain private data"

// ReasonAgentStopped is the cancel reason of work whose agent a person stopped.
const ReasonAgentStopped = "agent stopped"

// ReasonStoppedUnclear ends the attempt of an agent that a person stopped while
// something it had started may go on. The work itself is not settled by it.
const ReasonStoppedUnclear = "agent stopped; a command it had started may still finish, with its effects"

const beforeAgent = "the run failed before the agent started"

// noAttemptsLeft is what a spent retry budget adds to the reason.
var noAttemptsLeft = regexp.MustCompile(`(?s)^(.*)( \(no attempts left after \d+\))$`)

// The ledger's own sentences. Each is matched whole, and a captured part is
// an identifier or a state, never text.
const reasonID = `[\w.:/-]{1,200}`

var (
	fixedReasons = map[string]bool{
		"": true, ReasonNotShown: true, ReasonAssignmentInterrupted: true, ReasonAgentStopped: true, ReasonStoppedUnclear: true, HostChatInterruptedReason: true, HostChatLostReason: true,
		"accepted": true, "claimed": true, "completed": true, "runtime confirmed": true,
		"completed; a cancel was requested but the run had already finished":               true,
		"cancelled after claim, before any runtime was created":                            true,
		"runtime confirmed stopped after a cancel request":                                 true,
		"max attempts exhausted":                                                           true,
		"deadline passed before start":                                                     true,
		"lease expired while the attempt was still planned; no runtime was ever requested": true,
		"server shutdown: runtime stopped but its outcome was not returned":                true,

		"protected host capture awaiting retained result":           true,
		"host chat process exit observed":                           true,
		"agent creation gate refused before process creation":       true,
		"host turn returned before agent execution was requested":   true,
		"host chat execution timed out":                             true,
		"host restarted before chat admission was acknowledged":     true,
		"protected retained capture confirmed successful execution": true,
		"protected retained capture confirmed failed execution":     true,
		"protected retained capture confirmed execution exit":       true,
		"issue stopped":                                                                true,
		"assignment cancellation requested":                                            true,
		"original human stopped native Craft agent":                                    true,
		"the run's input could not be read":                                            true,
		ReasonNotCreated:                                                               true,
		"Adopted private workflow scheduling identity":                                 true,
		"Imported legacy private execution; no new runtime started":                    true,
		"External effects unknown; operator reconciliation required":                   true,
		"Legacy private runtime requires reconciliation; external effects are unknown": true,
		"routine receipt ownership migrated; inspect the pipeline run before resolving this legacy work item":   true,
		"Stopped when the server was restored from a snapshot. Check what it already did, then start it again.": true,
	}

	fixedReasonShapes = []*regexp.Regexp{
		regexp.MustCompile(`^cancel requested by ` + reasonID + `$`),
		regexp.MustCompile(`^cancel requested for [a-z_]+ work with no open attempt$`),
		regexp.MustCompile(`^cancel requested and the runtime is still alive at ` + reasonID + `$`),
		regexp.MustCompile(`^cancel requested and the runtime at ` + reasonID + ` did not stop within the grace period$`),
		regexp.MustCompile(`^server shutdown: runtime stop could not be confirmed at ` + reasonID + `$`),
		regexp.MustCompile(`^lease expired in runtime phase "[a-z_]*"; a runtime may exist at "(` + reasonID + `)?" and must be checked$`),
	}

	// What an authorizer answers. Shown only behind the words that say so.
	fixedRefusals = map[string]bool{
		"agent reserved for an earlier run":                     true,
		"the work names no agent":                               true,
		"private workflow authority unavailable":                true,
		"unsupported assignment work kind":                      true,
		"assignment input identity mismatch":                    true,
		"assignment target or workspace no longer exists":       true,
		"assignment scope or immutable input changed":           true,
		"assignment domain already terminal":                    true,
		"assignment author no longer belongs to workspace":      true,
		"assignment author agent is unavailable":                true,
		"assignment crews are no longer connected":              true,
		"conversation assignment permission was revoked":        true,
		"work is not a scheduled agent run":                     true,
		"scheduled work has invalid immutable input":            true,
		"scheduled work input checksum changed":                 true,
		"scheduled work has invalid occurrence identity":        true,
		"scheduled agent or workspace no longer exists":         true,
		"scheduled agent or workspace changed after acceptance": true,
		"schedule was disabled while work waited":               true,
		"scheduled agent changed crew after acceptance":         true,
		"scheduled agent crew no longer exists":                 true,
		"scheduled agent crew changed after acceptance":         true,
	}
	fixedRefusalShapes = []*regexp.Regexp{
		regexp.MustCompile(`^agent ` + reasonID + ` no longer exists$`),
		regexp.MustCompile(`^agent ` + reasonID + ` was deleted while this work waited$`),
		regexp.MustCompile(`^agent ` + reasonID + ` now belongs to a different workspace than the work that named it$`),
		regexp.MustCompile(`^agent ` + reasonID + ` is PENDING_REVIEW: it is held until an operator approves it$`),
		regexp.MustCompile(`^the crew agent ` + reasonID + ` belongs to no longer exists$`),
		regexp.MustCompile(`^the crew agent ` + reasonID + ` belongs to was deleted while this work waited$`),
	}

	// Sentences an error may follow. Only the sentence is kept.
	reasonHeads = []string{
		"authorization could not be checked at dispatch",
		"authorization deferred this work and it could not be requeued",
		"start intent could not be recorded",
		"execution result requires reconciliation",
		"cancel state could not be checked while settling",
		"cancel requested and the runtime could not be checked",
		"detached runtime ended without a captured terminal result",
		"the runtime classified a failure as success",
		"the runtime's outcome is unclear",
	}

	// How far a run got before its agent existed: the words an error starts
	// with, and the words shown.
	beforeAgentSteps = [][2]string{
		{"stopped before the agent existed", "stopped before the agent existed"},
		{"crew runtime did not start", "the crew did not start"},
		{"start scheduled crew", "the crew did not start"},
		{"the crew did not start", "the crew did not start"},
		{"no container provider", "no container runtime is configured"},
		{"no container runtime is configured", "no container runtime is configured"},
		{"run record not created", "the run could not be recorded"},
		{"create scheduled run record", "the run could not be recorded"},
		{"no ledger to record the creation request against", "the run could not be recorded"},
		{"the creation request could not be recorded", "the run could not be recorded"},
		{"the run could not be recorded", "the run could not be recorded"},
		{"create scheduled chat", "its chat could not be prepared"},
		{"resolve scheduled chat", "its chat could not be prepared"},
		{"its chat could not be prepared", "its chat could not be prepared"},
		{"resolve agent ", "the agent could not be read"},
		{"the agent could not be read", "the agent could not be read"},
	}

	outcomeNotRecorded = regexp.MustCompile(`(?s)^the outcome ([a-z_]+) could not be recorded(?: \(.*\))?; it was: (.*)$`)
	resolvedByPerson   = regexp.MustCompile(`(?s)^(resolved by ` + reasonID + `: runtime confirmed stopped by operator); .*$`)
)

// SafeReason is the only form in which a ledger reason is stored by the
// dispatcher and served to people. It keeps the sentences this product
// writes, with their identifiers, and drops everything else: an error can
// quote a command, its output, or a credential. It is idempotent, and it
// reads rows written before it existed.
func SafeReason(raw string) string {
	if m := noAttemptsLeft.FindStringSubmatch(raw); m != nil {
		return SafeReason(m[1]) + m[2]
	}
	if fixedReasons[raw] || matchesAny(fixedReasonShapes, raw) {
		return raw
	}
	if m := outcomeNotRecorded.FindStringSubmatch(raw); m != nil {
		return "the outcome " + m[1] + " could not be recorded; it was: " + SafeReason(m[2])
	}
	if m := resolvedByPerson.FindStringSubmatch(raw); m != nil {
		return m[1] + "; outcome recorded"
	}
	for _, head := range []string{"refused at dispatch", "deferred at dispatch"} {
		if rest, ok := strings.CutPrefix(raw, head+": "); ok {
			if fixedRefusals[rest] || matchesAny(fixedRefusalShapes, rest) {
				return raw
			}
			return head
		}
		if raw == head {
			return raw
		}
	}
	for _, head := range []string{"deferred", "cancelled while held", "cancel requested"} {
		if rest, ok := strings.CutPrefix(raw, head+": "); ok {
			return head + ": " + SafeReason(rest)
		}
	}
	for _, head := range reasonHeads {
		if raw == head || strings.HasPrefix(raw, head+": ") {
			return head
		}
	}
	for _, head := range []string{"webhook run failed before the agent started", beforeAgent} {
		rest, ok := strings.CutPrefix(raw, head)
		if !ok {
			continue
		}
		rest = strings.TrimPrefix(rest, ": ")
		for _, step := range beforeAgentSteps {
			if strings.HasPrefix(rest, step[0]) {
				return beforeAgent + ": " + step[1]
			}
		}
		return beforeAgent
	}
	switch {
	case strings.HasPrefix(raw, "webhook run input is unreadable"):
		return "the run's input could not be read"
	case raw == "agent exec refused at the creation gate; no process was created":
		return ReasonNotCreated
	}
	return ReasonNotShown
}

func matchesAny(shapes []*regexp.Regexp, s string) bool {
	for _, re := range shapes {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}
