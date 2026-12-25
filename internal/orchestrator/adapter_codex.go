package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/crewship-ai/crewship/internal/provider"
)

// codexAdapter wires OpenAI's `codex` CLI (Rust port distributed as the
// @openai/codex npm package, current as of 0.177.4). Two auth paths (#2428):
//
//   - API key: the dummy OPENAI_API_KEY in the env is sent to a custom
//     model_provider pointing at the sidecar's /openai route, where the real
//     key is injected (codexDefaultRoute). Codex's own OPENAI_BASE_URL no
//     longer exists and its built-in `openai` provider cannot be overridden,
//     so this is the only way the proxy sees the request.
//   - ChatGPT subscription: $CODEX_HOME/auth.json, rendered from an
//     AI_CLI_TOKEN credential with provider OPENAI (codex_auth_file.go). No
//     provider block is emitted — Codex ignores base URLs in that mode and
//     goes to chatgpt.com through the CONNECT tunnel.
//
// Canonical non-interactive form per developers.openai.com/codex/cli/reference
// is `codex exec --json` — NOT `codex --quiet` (no such flag in the Rust port).
// Relevant flags:
//   - exec / e         : non-interactive subcommand
//   - --json           : newline-delimited JSON events on stdout
//   - --sandbox MODE   : read-only | workspace-write | danger-full-access
//     (requires a value; bare --sandbox is rejected)
//   - --model, -m      : override model
//   - --output-last-message, -o FILE : write final assistant message to file
//
// Codex does not document a --system-prompt-equivalent flag for exec mode;
// crewship preamble + agent persona are prepended to UserMessage at the
// orchestrator layer (see orchestrator_run.go promptBuf assembly).
type codexAdapter struct{}

func (codexAdapter) Name() string { return "CODEX_CLI" }

// PromptViaStdin is false: Codex is not confirmed to read its prompt from
// stdin, so the message keeps being passed as an argument unchanged.
func (codexAdapter) PromptViaStdin(req AgentRunRequest) bool { return false }

func (codexAdapter) BuildCommand(req AgentRunRequest) []string {
	// --skip-git-repo-check: since the 0.1xx line `codex exec` refuses to
	// start outside a git repository ("Not inside a trusted directory and
	// --skip-git-repo-check was not specified", exit 1) — measured on
	// 0.153.2 during the first live run on crewship-dev (#2428). Agent
	// workdirs are not repositories unless a task cloned one, and the
	// sandbox policy below is the safety boundary here, not the repo check.
	cmd := []string{"codex", "exec", "--json", "--skip-git-repo-check", "--config", "check_for_update_on_startup=false"}
	// A ChatGPT sign-in brings the account's own apps and shared plugins into
	// every session. A document made there lands in that person's ChatGPT, not
	// in Crewship, and nobody here could see, share or remove it. Agents use
	// the tools Crewship gives them. Without plugins the CLI also stops fetching
	// its plugin catalog at every start (github.com, then a copy on
	// files.openai.com), which a restricted crew refused and showed the person
	// as the agent asking for access.
	cmd = append(cmd, "--config", "features.apps=false", "--config", "features.remote_plugin=false", "--config", "features.plugins=false")
	model := req.LLMModel

	// Codex supports custom OpenAI Responses providers through its native
	// model-provider config. Point credential-backed OpenRouter and generic
	// OpenAI-compatible runs at the same loopback route OpenCode uses; the
	// sidecar replaces the disposable OPENAI_API_KEY before forwarding. Config
	// overrides are invocation-scoped, so they compose with the generated
	// ~/.codex/config.toml that owns MCP servers and cannot leave stale provider
	// state behind for the next agent sharing this container.
	if routed, ok := resolveRoutedProvider(req, req.sidecarActive); ok {
		const providerID = "crewship"
		baseURL := routed.ProxyBaseURL()
		cmd = append(cmd,
			"--config", fmt.Sprintf("model_provider=%q", providerID),
			"--config", fmt.Sprintf("model_providers.%s.name=%q", providerID, routed.Label),
			"--config", fmt.Sprintf("model_providers.%s.base_url=%q", providerID, baseURL),
			"--config", fmt.Sprintf("model_providers.%s.env_key=%q", providerID, "OPENAI_API_KEY"),
			"--config", fmt.Sprintf("model_providers.%s.wire_api=%q", providerID, "responses"),
		)
		model = routed.ModelID
	}

	// The crew container is the isolation boundary for every CLI, exactly as
	// for Claude Code's --dangerously-skip-permissions. Codex's own nested
	// namespace sandbox cannot be created inside an unprivileged crew
	// container, so tool-enabled profiles run without it. MINIMAL stays
	// read-only: it has no shell tools by design.
	sandbox := "danger-full-access"
	if req.ToolProfile == "MINIMAL" {
		sandbox = "read-only"
	}
	// There is no interactive approver in exec. Deny escalation requests
	// locally and leave Crewship authorization and proxy policy in force.
	cmd = append(cmd, "--sandbox", sandbox, "--config", "approval_policy=never")

	if model != "" {
		cmd = append(cmd, "--model", model)
	}

	// Codex exec has NO --system-prompt flag and AGENTS.md is only read on
	// the second turn (the first invocation hits the model before the file
	// is loaded into context). To guarantee turn-1 parity with Claude Code
	// we prepend the system prompt + memory directly into the user message
	// using [SYSTEM]/[USER] delimiters — the same strategy adapter_gemini.go
	// uses for the same reason. SetupSystemPrompt also drops AGENTS.md so
	// turn-2+ has the persistent context via the CLI's own discovery path.
	prompt := req.UserMessage
	if sys := strings.TrimSpace(crewshipSystemPreamble + req.SystemPrompt); sys != "" {
		prompt = "[SYSTEM]\n" + sys + "\n\n[USER]\n" + req.UserMessage
	}

	// B8: images the person attached to this turn go in natively. Codex
	// `exec -i/--image` accepts only images; other files stay named in the
	// message for the agent to open.
	for _, path := range codexImageArgs(req.Attachments) {
		cmd = append(cmd, "--image", path)
	}

	// `--` separator stops Codex from re-parsing user message tokens that
	// happen to start with `-` (e.g. "--help") as flags. Without this a
	// user prompt of "describe --force option" would crash with "unknown
	// flag: --force" before reaching the model.
	cmd = append(cmd, "--", prompt)
	return cmd
}

func codexSidecarTools(req AgentRunRequest) bool {
	return (req.ToolProfile == "CODING" || req.ToolProfile == "FULL") &&
		req.sidecarActive && req.sidecarHealthy && !req.SkipSidecar
}

// UseStreamJSON returns true: --json emits newline-delimited events and
// parser_codex.go fully consumes them (thread.started bootstrap, item
// lifecycle, turn.completed/failed usage envelopes, errors).
func (codexAdapter) UseStreamJSON() bool { return true }

func (codexAdapter) ParseStreamLine(line []byte, handler EventHandler) {
	parseCodexStreamJSON(line, handler)
}

// SetupSystemPrompt drops the canonical memory blob to AGENTS.md (Codex's
// auto-discovery path) plus the cross-CLI parity files. Combined with the
// turn-1 prepend in BuildCommand above, Codex agents now see the same memory
// every other CLI sees regardless of session number. Pre-fix this was a
// no-op + a doc lie ("prepended upstream" was never true) — Codex agents had
// zero memory or persona context.
func (codexAdapter) SetupSystemPrompt(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	req AgentRunRequest,
	workDir string,
	logger *slog.Logger,
) error {
	if err := writeCanonicalMemoryFiles(ctx, container, containerID, req, workDir, logger); err != nil {
		return fmt.Errorf("codex adapter setup system prompt: %w", err)
	}
	if err := writeAgentSkills(ctx, container, containerID, workDir, req.Skills, logger); err != nil {
		logger.Warn("codex adapter write agent skills failed", "error", err)
	}
	return nil
}

// SupportsMCP returns true: Codex Rust port reads .codex/config.toml at session
// start and registers MCP servers automatically (no flag required, per
// developers.openai.com/codex). HTTP and stdio transports both supported.
func (codexAdapter) SupportsMCP() bool { return true }

func (codexAdapter) WriteMCPConfig(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	req AgentRunRequest,
	workDir string,
	logger *slog.Logger,
) error {
	if err := writeMCPCodex(ctx, container, containerID, req, workDir, logger); err != nil {
		return fmt.Errorf("codex adapter write MCP config: %w", err)
	}
	return nil
}
