package orchestrator

import (
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/untrusted"
)

// peerContextQueryPrefix through peerContextTail hold the three static spans
// that surround the two selfSlug interpolations in the PEER COMMUNICATION
// block. Collapsing the previous ~10 WriteString + 2 string-concat calls into
// 5 direct WriteStrings saves allocations on every non-LEAD agent run.
const (
	peerContextQueryPrefix = `
To ask a crew member a question (keep exactly this shape, see SIDECAR AUTH):
` + sidecarSlowCall + `/query` + sidecarBody + `{"target":"<slug>","question":"<question>","from":"`

	peerContextEscalatePrefix = `"}` + sidecarBodyEnd + `The response will contain the crew member's answer.

To escalate to the lead (when you discover something needs a decision):
` + sidecarPersonCall + `/escalate` + sidecarBody + `{"from":"`

	peerContextTail = `","reason":"<why>","context":"<optional details>"}` + sidecarBodyEnd + delegationBlock + `
[END PEER COMMUNICATION]`
)

// delegationBlock is the /assign recipe for a NON-lead agent, plus the cap it
// runs into. Shared verbatim with the lead cheat-sheet's tail so both prompts
// state the same limit — a cap described two ways is a cap described wrongly.
//
// Why a worker gets this at all: the endpoint was never lead-only in code (see
// internal/sidecar/assignment.go). Withholding the recipe made "leads
// orchestrate" true in practice while leaving it unenforced, which is the worst
// of both — no boundary, and no way for a specialist to hand off the one step
// it is the wrong agent for. The bound is now a server-side depth/fan-out cap
// that applies to leads and workers alike, so the recipe can be told honestly.
//
// The wording earns its length: the refusal arrives mid-task as a 403, and an
// agent that has never heard of the limit reports it as a broken product.
const delegationBlock = `
To hand a whole task to a crew member (not a question — /query is for questions), call
the assign_task tool of crewship-issues, and get_assignment_result to read the result.
Use a new request_key for each new task and the same one when you repeat a call that
did not answer. If your tools load on demand, search for assign_task first. Only when
you have no such tool, use the shell in exactly this shape:
` + sidecarCall + `/assign` + sidecarBody + `{"target":"<slug>","task":"<description>","operation_key":"<unique key of this task>"}` + sidecarBodyEnd + `Then wait for the result:
` + sidecarCall + `'/results/<assignment_id>?wait=20'
` + waitForResultNote + `If the connection is refused, this crew has no sidecar running right now —
that is not a refusal to answer, there is simply nobody to ask. Do the work
yourself and say that you could not delegate.
` + delegationLimitsNote

// waitForResultNote follows the shell recipe for a result, for a lead and a peer.
const waitForResultNote = `One call waits up to 20 seconds and answers as soon as the work ends. Until status is
COMPLETED, FAILED or CANCELLED, repeat it, as often as needed: nothing wakes you up
later, so do not end your answer before you have the result. Cancelled work was stopped.
`

// delegationLimitsNote states the cap. It is appended to BOTH the lead
// cheat-sheet and the peer block: the limit applies to whoever calls /assign,
// so one text, used twice, rather than two that can drift apart.
const delegationLimitsNote = `
DELEGATION LIMITS — the server enforces these, not you:
  * DEPTH: work delegated to you may only be delegated on so many more times.
    Past the limit /assign is refused with 403 and a message naming it.
  * FAN-OUT: one run may only have so many sub-tasks out at once. Past the
    limit /assign is refused until some of them finish.
Delegate only what you are the wrong agent for; do the rest yourself. If you
are refused, that is policy working — say so, do the work yourself or report
back to whoever assigned it. Do not retry the same call, and do not route
around it by asking a peer to dispatch on your behalf.`

// BuildPeerContext formats a [PEER COMMUNICATION] block for non-lead agents
// that are part of a crew. This enables peer-to-peer Q&A between agents.
// Returns empty string if there are no other crew members. The block is part of
// the cached prompt prefix, so fence must be stable (rosterFence).
func BuildPeerContext(members []CrewMember, selfSlug string, fence *untrusted.Fence) string {
	// Filter out self from the member list
	var others []CrewMember
	for _, m := range members {
		if m.Slug != selfSlug {
			others = append(others, m)
		}
	}
	if len(others) == 0 {
		return ""
	}

	var b strings.Builder
	// Pre-size: the three static spans dominate the total length; give the
	// member list a small budget on top so appending doesn't rehash.
	b.Grow(64 + len(peerContextQueryPrefix) + len(peerContextEscalatePrefix) +
		len(peerContextTail) + 2*len(selfSlug) + len(others)*96)

	b.WriteString("[PEER COMMUNICATION]\n")
	b.WriteString("Your crew members:\n")

	for _, m := range others {
		writeCrewMember(&b, m, false, fence)
		b.WriteString("\n")
	}

	b.WriteString(peerContextQueryPrefix)
	b.WriteString(selfSlug)
	b.WriteString(peerContextEscalatePrefix)
	b.WriteString(selfSlug)
	b.WriteString(peerContextTail)
	return b.String()
}

// writeCrewMember lists one colleague. Whoever may edit an agent writes its
// name, role and description, and an integration's name and tools come from
// whoever set it up, so all of them are data for the reader and stand inside one
// fence; only the slug, whose shape the server checks, is outside. A lead is
// also told the integrations, to know whom to hand work to.
func writeCrewMember(b *strings.Builder, m CrewMember, integrations bool, fence *untrusted.Fence) {
	about := "Name: " + m.Name
	if m.RoleTitle != "" {
		about += "\nRole: " + m.RoleTitle
	}
	if m.Description != "" {
		about += "\n" + m.Description
	}
	if integrations && len(m.Integrations) > 0 {
		var parts []string
		for _, ig := range m.Integrations {
			if len(ig.Tools) > 0 {
				parts = append(parts, fmt.Sprintf("%s (%s)", ig.Name, strings.Join(ig.Tools, ", ")))
			} else {
				parts = append(parts, ig.Name)
			}
		}
		about += "\nIntegrations: " + strings.Join(parts, ", ")
	}
	fmt.Fprintf(b, "- @%s: %s", m.Slug, fence.Wrap("crew_member", about))
}

// rosterFence fences what an agent is told about its colleagues. Its markers
// are the same in every run of the agent while that text is the same, which
// keeps the cached prompt prefix valid.
func (o *Orchestrator) rosterFence(agentID string) *untrusted.Fence {
	o.mu.RLock()
	secret := o.ipcToken
	o.mu.RUnlock()
	return untrusted.NewStable(secret, "roster "+agentID)
}
