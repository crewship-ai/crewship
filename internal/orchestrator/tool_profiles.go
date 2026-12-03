package orchestrator

import "strings"

// builtinToolAllowlist is the single source of truth for which CLI built-in
// tools an agent may use, keyed by its tool_profile (FULL | CODING | MINIMAL).
//
// Why an allowlist (not a denylist): a headless agent driven by Claude Code
// otherwise inherits the CLI's ENTIRE default tool catalog, including
// harness-internal tools — TaskStop, ToolSearch, Agent, Workflow, Cron*, ScheduleWakeup, RemoteTrigger,
// EnterPlanMode, AskUserQuestion, Artifact, … — that have NO Crewship backing.
// An agent that reaches for one (e.g. TaskCreate to "create a task") writes to
// ephemeral in-process CLI state that persists nowhere the user can see, then
// can't explain where the data went. An allowlist removes those tools from the
// model's context entirely; a denylist would let any newly-added CLI builtin
// leak back in on the next upgrade.
//
// This governs ONLY the CLI's built-in tools. MCP tools (crewship-memory,
// Composio apps, …) come from the agent's .mcp.json and are unaffected — and
// the real Crewship capabilities (missions, issues, pipelines, keeper, peer
// messaging) are sidecar HTTP endpoints the system prompt advertises, not CLI
// tools. The escalation ladder is: read-only → +write/exec → +network/notebooks.
//
// ToolSearch is included in EVERY profile so that large MCP catalogues (e.g.
// GitHub's ~846 tools) stay reachable if the CLI decides to defer them rather
// than list them all in context.
//
// The plan tools are included in CODING and FULL (not MINIMAL, which is
// read-only review): Chat v5 is their backing. The thread's plan card and the
// Work tab render the run's plan calls, and the plan's state is the tool_use
// inputs (and the create results that name each task) kept in the run's tool
// events and the saved reply, so the person sees it and it is rebuilt after a
// reload. Older agent CLIs plan with TodoWrite; newer ones dropped it for
// TaskCreate/TaskUpdate (with TaskList/TaskGet to read the list back), so
// both sets are listed and the CLI ignores the names it does not have.
// planToolEnv turns the task tools on for every model. Other adapters have no
// such tools and never read this list.
//
// It is NOT the lifeline the original comment here claimed — that dropping it
// left the agent unable to see any MCP tool at all. Measured on 2.1.226 with a
// synthetic 80-tool MCP server: all 80 appear in the session's tool list with
// no ToolSearch present, so MCP tools are not deferred behind it at that size.
// The allowlist's real job is the other direction — a builtin NOT listed here
// (e.g. TaskCreate) stays unavailable, and cannot be reached via ToolSearch
// either.
//
// An unknown or empty profile falls back to CODING, matching the
// `tool_profile TEXT NOT NULL DEFAULT 'CODING'` column default.
func builtinToolAllowlist(profile string) []string {
	switch profile {
	case "MINIMAL":
		// Read-only: inspection, review, grading (+ MCP discovery).
		return []string{"Read", "Glob", "Grep", "ToolSearch"}
	case "FULL":
		// Everything useful: write/exec + network + notebooks (+ MCP discovery).
		return []string{"Read", "Glob", "Grep", "Write", "Edit", "Bash", "WebFetch", "WebSearch", "NotebookEdit", "TodoWrite", "TaskCreate", "TaskUpdate", "TaskList", "TaskGet", "ToolSearch"}
	case "CODING":
		fallthrough
	default:
		// The workhorse default: write/exec + network (+ MCP discovery), no notebooks.
		return []string{"Read", "Glob", "Grep", "Write", "Edit", "Bash", "WebFetch", "WebSearch", "TodoWrite", "TaskCreate", "TaskUpdate", "TaskList", "TaskGet", "ToolSearch"}
	}
}

// planToolEnv makes the agent CLI offer its task (plan) tools whatever the
// model: without it, the CLI enables them only for some models, and a run on
// another model has no way to keep a plan.
const planToolEnv = "CLAUDE_CODE_ENABLE_TODO_TOOLS=1"

// builtinToolAllowlistCSV renders the allowlist as the comma-separated value
// Claude Code's `--tools` flag expects (e.g. "Read,Glob,Grep").
func builtinToolAllowlistCSV(profile string) string {
	return strings.Join(builtinToolAllowlist(profile), ",")
}
