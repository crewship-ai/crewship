package orchestrator

import (
	"context"
	"io"
	"path"
	"strings"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/provider"
)

type mcpLaunchChecks struct {
	npx, npm, npmDefaultCache, github bool
}

func mcpLaunchChecksFor(specs []mcpSpec) mcpLaunchChecks {
	var checks mcpLaunchChecks
	for _, spec := range specs {
		if spec.Transport != "stdio" {
			continue
		}
		command := path.Base(spec.Command)
		npmExec := command == "npm" && len(spec.Args) > 0 && (spec.Args[0] == "exec" || spec.Args[0] == "x")
		if (spec.Command == "npx" || spec.Command == "npm" && npmExec) && spec.Env["PATH"] == "" {
			checks.npx = checks.npx || command == "npx"
			checks.npm = checks.npm || npmExec
		}
		if (command == "npx" || npmExec) && spec.Env["NPM_CONFIG_CACHE"] == "" && spec.Env["npm_config_cache"] == "" {
			checks.npmDefaultCache = true
		}
		if spec.Command == devcontainer.GitHubMCPServerPath {
			checks.github = true
		}
	}
	return checks
}

// The default cache is under the run HOME. Inspect mount flags from inside
// the same container and leave explicit npm cache configuration alone.
const mcpLaunchProbe = `
if { [ "$1" = yes ] && ! command -v npx >/dev/null 2>&1; } ||
   { [ "$2" = yes ] && ! command -v npm >/dev/null 2>&1; }; then
  printf '%s\n' npm_launcher_missing
fi
if [ "$3" = yes ] && [ -z "${npm_config_cache:-${NPM_CONFIG_CACHE:-}}" ] && [ -n "${HOME:-}" ]; then
  awk -v cache="$HOME/.npm" '
    $5 == "/" || cache == $5 || index(cache, $5 "/") == 1 {
      if (length($5) >= longest) { longest = length($5); flags = $6 }
    }
    END { if (flags ~ /(^|,)noexec(,|$)/) print "npm_default_cache_noexec" }
  ' /proc/self/mountinfo 2>/dev/null
fi
if [ "$4" = yes ] && { [ ! -f "$5" ] || [ ! -x "$5" ]; }; then
  printf '%s\n' github_mcp_binary_missing
fi
`

func (o *Orchestrator) reportMCPLaunchDiagnostics(ctx context.Context, req AgentRunRequest) {
	specs, err := normaliseMCPInputs(req)
	if err != nil {
		return
	}
	checks := mcpLaunchChecksFor(specs)
	if checks == (mcpLaunchChecks{}) {
		return
	}
	onOff := map[bool]string{true: "yes", false: "no"}
	probeCtx, cancel := context.WithTimeout(ctx, preflightExecTimeout)
	defer cancel()
	res, err := o.container.Exec(probeCtx, provider.ExecConfig{
		ContainerID: req.ContainerID,
		User:        "1001:1001",
		Env:         []string{"HOME=" + agentHomeDir(req.AgentSlug, req.RunID)},
		Cmd:         []string{"sh", "-c", mcpLaunchProbe, "crewship-mcp-probe", onOff[checks.npx], onOff[checks.npm], onOff[checks.npmDefaultCache], onOff[checks.github], devcontainer.GitHubMCPServerPath},
	})
	if err != nil || res == nil || res.Reader == nil {
		return
	}
	defer res.Reader.Close()
	stop := context.AfterFunc(probeCtx, func() { _ = res.Reader.Close() })
	defer stop()
	raw, err := io.ReadAll(io.LimitReader(res.Reader, 256))
	if err != nil || len(raw) >= 256 || probeCtx.Err() != nil {
		return
	}
	seen := map[string]bool{}
	for _, reason := range strings.Fields(string(raw)) {
		if seen[reason] {
			continue
		}
		message := ""
		switch reason {
		case "npm_launcher_missing":
			message = "The crew image is missing an npm launcher required by a configured stdio MCP server."
		case "npm_default_cache_noexec":
			message = "The default npm cache is on a noexec mount. Stdio MCP servers that download packages at launch need an executable installed in the crew image."
		case "github_mcp_binary_missing":
			message = "The managed GitHub MCP executable is missing. Enable githubMCPServer in the devcontainer and provision the crew image."
		default:
			continue
		}
		seen[reason] = true
		o.loggerForRun(req).Warn(message, "reason", reason)
		_, _ = o.journalForRun(req).Emit(ctx, JournalEntry{
			WorkspaceID: req.WorkspaceID, CrewID: req.CrewID, AgentID: req.AgentID,
			Type: string(journal.EntryRunMCPEnvironment), Severity: string(journal.SeverityWarn),
			ActorType: "orchestrator", Summary: message,
			Payload: map[string]any{"reason": reason},
			Refs:    map[string]any{"chat_id": req.ChatID, "run_id": req.RunID},
		})
	}
}
