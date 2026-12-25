package orchestrator

import (
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
)

// codexStdioServer is what Codex is told about one stdio MCP server.
type codexStdioServer struct {
	Command string
	Args    []string
	Env     map[string]string // literal values
	EnvVars []string          // names Codex copies from its own environment
}

// mcpEnvRef matches the one form of reference every MCP config here shares:
// ${NAME}. Anything else, $NAME included, is literal text.
var mcpEnvRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// shellVariable matches names a shell gives a meaning of its own. Setting one
// can stop the shell (UID is read-only in bash) or run its value (bash
// evaluates OPTIND as an expression), and reading one returns the shell's
// value. The wrapper touches none of them.
var shellVariable = regexp.MustCompile(`^(_|BASH.*|COMP_.*|E?UID|PPID|OPT(IND|ARG|ERR)|SHELLOPTS|POSIXLY_CORRECT|ENV|IFS|PS[0-4]|S?RANDOM|SECONDS|LINENO|EPOCH(REALTIME|SECONDS)|DIRSTACK|FUNCNAME|GROUPS|HISTCMD|PIPESTATUS|(?i:crewship_mcp_).*)$`)

// codexBaseEnv is what Codex 0.177.4 passes to every stdio server
// (codex-rs/rmcp-client/src/utils.rs, DEFAULT_ENV_VARS).
var codexBaseEnv = []string{"HOME", "LOGNAME", "PATH", "SHELL", "USER", "LANG", "LC_ALL", "TERM", "TMPDIR", "TZ"}

// codexStdioServerFor translates the environment of a stdio server for Codex.
// Codex starts the server with codexBaseEnv, the variables named in env_vars
// and the literal values in env; it expands no reference and cannot rename a
// variable. So:
//
//   - FOO: ${FOO} becomes env_vars = ["FOO"];
//   - anything else with a reference (FOO: ${BAR}, "Bearer ${BAR}") goes
//     through a small shell wrapper that builds FOO, drops BAR and replaces
//     itself with the server.
//
// The value of a referenced variable is in neither the config nor an argument:
// both hold names only. A variable whose reference is not set is left out.
func codexStdioServerFor(s mcpSpec, req AgentRunRequest, logger *slog.Logger) codexStdioServer {
	out := codexStdioServer{Command: s.Command, Args: s.Args, Env: map[string]string{}}
	var proxy []string
	if req.sidecarActive {
		// Without these the server ignores the crew's network policy or, where
		// that is enforced, reaches nothing.
		for _, entry := range SidecarProxyEnv() {
			name, _, _ := strings.Cut(entry, "=")
			if _, declared := s.Env[name]; !declared {
				proxy = append(proxy, name)
			}
		}
	}
	out.EnvVars = slices.Clone(proxy)

	names := make([]string, 0, len(s.Env))
	refs := map[string]bool{}
	wrap := false
	for name, value := range s.Env {
		found := mcpEnvRef.FindAllStringSubmatch(value, -1)
		if len(found) > 0 && !usableInShell(name, found) {
			warnMCPEnv(logger, reservedMCPEnvName, s.Name, name, "")
			continue
		}
		names = append(names, name)
		for _, m := range found {
			refs[m[1]] = true
			if !mcpEnvRefDelivered(req, m[1]) {
				warnMCPEnv(logger, "MCP server variable names a credential the agent does not have; the server starts without it unless the crew sets that variable", s.Name, name, m[1])
			}
		}
		wrap = wrap || len(found) > 0 && value != "${"+name+"}"
	}
	slices.Sort(names)
	if wrap {
		names = slices.DeleteFunc(names, func(name string) bool {
			reserved := shellVariable.MatchString(name)
			if reserved {
				warnMCPEnv(logger, reservedMCPEnvName, s.Name, name, "")
			}
			return reserved
		})
	}
	for name := range refs {
		if !slices.Contains(codexBaseEnv, name) && !slices.Contains(out.EnvVars, name) {
			out.EnvVars = append(out.EnvVars, name)
		}
	}
	slices.Sort(out.EnvVars)

	var set, export strings.Builder
	var drop []string
	for name := range refs {
		if !slices.Contains(codexBaseEnv, name) && !slices.Contains(proxy, name) {
			drop = append(drop, name)
		}
	}
	slices.Sort(drop)
	for i, name := range names {
		value := s.Env[name]
		found := mcpEnvRef.FindAllStringSubmatchIndex(value, -1)
		if !wrap || len(found) == 0 && !refs[name] {
			if len(found) == 0 {
				out.Env[name] = value
			}
			continue
		}
		// Literal text may itself be a secret someone typed, so it travels in
		// env under a helper name, never in the script, which is an argument.
		var test, build strings.Builder
		text := func(part string) {
			if part == "" {
				return
			}
			helper := fmt.Sprintf("CREWSHIP_MCP_TEXT_%d", len(out.Env))
			out.Env[helper] = part
			drop = append(drop, helper)
			build.WriteString("${" + helper + "}")
		}
		end := 0
		for _, m := range found {
			text(value[end:m[0]])
			ref := value[m[2]:m[3]]
			fmt.Fprintf(&test, `[ "${%s+x}" ] && `, ref)
			build.WriteString("${" + ref + "}")
			end = m[1]
		}
		text(value[end:])
		// Two steps, so that no variable is overwritten before it is read.
		fmt.Fprintf(&set, "%screwship_mcp_%d=\"%s\"\n", test.String(), i, build.String())
		fmt.Fprintf(&export, "[ \"${crewship_mcp_%d+x}\" ] && export %s=\"${crewship_mcp_%d}\"\n", i, name, i)
	}
	if !wrap {
		return out
	}
	if len(drop) > 0 {
		set.WriteString("unset " + strings.Join(drop, " ") + "\n")
	}
	script := set.String() + export.String() + `exec "$@"`
	out.Command = "/bin/sh"
	out.Args = append([]string{"-c", script, "crewship-mcp-env", s.Command}, s.Args...)
	return out
}

const reservedMCPEnvName = "MCP server variable left out: its name, or the name it refers to, is not a valid variable name or is reserved by the shell"

// usableInShell reports whether the wrapper can set the variable from refs.
func usableInShell(name string, refs [][]string) bool {
	if !envName.MatchString(name) || shellVariable.MatchString(name) {
		return false
	}
	return !slices.ContainsFunc(refs, func(m []string) bool { return shellVariable.MatchString(m[1]) })
}

func warnMCPEnv(logger *slog.Logger, message, server, variable, credential string) {
	if logger != nil {
		logger.Warn(message, "server", server, "variable", variable, "credential", credential)
	}
}

func mcpEnvRefDelivered(req AgentRunRequest, name string) bool {
	if strings.HasPrefix(name, "CREWSHIP_") || slices.Contains(codexBaseEnv, name) {
		return true // set by the run itself
	}
	return slices.ContainsFunc(req.Credentials, func(c Credential) bool {
		return c.EnvVarName == name && c.PlainValue != ""
	})
}

func writeCodexStdioServer(b *strings.Builder, s codexStdioServer) {
	list := func(values []string) string {
		quoted := make([]string, len(values))
		for i, v := range values {
			quoted[i] = tomlString(v)
		}
		return "[" + strings.Join(quoted, ", ") + "]"
	}
	fmt.Fprintf(b, "command = %s\n", tomlString(s.Command))
	if len(s.Args) > 0 {
		fmt.Fprintf(b, "args = %s\n", list(s.Args))
	}
	if len(s.Env) > 0 {
		names := make([]string, 0, len(s.Env))
		for name := range s.Env {
			names = append(names, name)
		}
		slices.Sort(names)
		for i, name := range names {
			names[i] = tomlSafeKey(name) + " = " + tomlString(s.Env[name])
		}
		fmt.Fprintf(b, "env = { %s }\n", strings.Join(names, ", "))
	}
	if len(s.EnvVars) > 0 {
		fmt.Fprintf(b, "env_vars = %s\n", list(s.EnvVars))
	}
}
