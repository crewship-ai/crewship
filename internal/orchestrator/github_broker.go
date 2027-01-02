package orchestrator

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/githubbroker"
)

// With Config.Credentials.GitHubBroker on, the GitHub token is taken out of the
// run HERE, once, before anything writes a credential anywhere. The agent side
// (environment, credential files, CLI configs) reads PlainValue and so sees only
// a placeholder; the real value travels in brokeredValue, which only the
// sidecar's boot payload and the output scrubber read. A writer added later
// cannot leak what it never sees.

// brokersGitHub tells whether the broker can serve a credential: a CLI token
// that GitHub's own tools use.
func brokersGitHub(c Credential) bool {
	return c.EnvVarName != "" && c.PlainValue != "" && c.ID != "" && GitHubBrokerServes(c.Type, c.Provider, c.EnvVarName)
}

// GitHubBrokerServes is the same rule for callers that have no value: the
// settings checks and the doctor. name is the variable, or the credential's
// name where no variable is chosen.
func GitHubBrokerServes(credType, provider, name string) bool {
	return credType == "CLI_TOKEN" && (strings.EqualFold(provider, "GITHUB") || name == "GH_TOKEN" || name == "GITHUB_TOKEN")
}

// ReferencesEnv tells whether text names the variable as $NAME or ${NAME}.
func ReferencesEnv(text, name string) bool {
	return strings.Contains(text, "${"+name+"}") || strings.Contains(text, "${"+name+":") || endsReference(text, "$"+name)
}

// brokerGitHubTokens replaces the run's GitHub tokens with placeholders. It
// refuses the run where a placeholder could not work: without a sidecar to turn
// it into access, and where an MCP server would need the real value.
func (o *Orchestrator) brokerGitHubTokens(req *AgentRunRequest) error {
	o.mu.RLock()
	enabled, sidecarOn, ipcToken := o.githubBroker, o.sidecarEnabled, o.ipcToken
	o.mu.RUnlock()
	if !enabled {
		return nil
	}
	var creds []Credential
	names, ids := map[string]bool{}, map[string]bool{}
	for i, c := range req.Credentials {
		if !brokersGitHub(c) {
			continue
		}
		if !sidecarOn {
			return errors.New("this server keeps GitHub tokens out of agents (credentials.github_broker), which needs the crew sidecar, and the sidecar is turned off")
		}
		placeholder := internaltoken.GitHubPlaceholder(internaltoken.DeriveLLMRouteKey(ipcToken, req.WorkspaceID, req.CrewID), req.AgentID, req.RunID, c.ID)
		if placeholder == "" {
			return errors.New("this server keeps GitHub tokens out of agents (credentials.github_broker), and this run has no identity to bind the access to")
		}
		if creds == nil {
			creds = append([]Credential(nil), req.Credentials...)
		}
		names[c.EnvVarName], ids[c.ID] = true, true
		creds[i].brokeredValue, creds[i].PlainValue = c.PlainValue, placeholder
		// The previous value during a rotation is a working token too.
		creds[i].GraceToken, creds[i].GraceExpiresAt, creds[i].GraceRotationID = "", "", ""
	}
	if creds == nil {
		return nil
	}
	if server := mcpServerNeedingToken(*req, names, ids); server != "" {
		return fmt.Errorf("MCP server %q needs the real GitHub token, and this server keeps it out of agents (credentials.github_broker): remove the server from the agent or the crew, or use gh and git instead", server)
	}
	req.Credentials = creds
	return nil
}

// mcpServerNeedingToken names an MCP server that would be handed the token
// itself. A server behind the MCP gateway is not one: the gateway holds its
// credential outside the agent.
func mcpServerNeedingToken(req AgentRunRequest, names, ids map[string]bool) string {
	uses := func(text string) bool {
		for name := range names {
			if ReferencesEnv(text, name) {
				return true
			}
		}
		return false
	}
	for _, s := range req.MCPServers {
		if req.mcpGatewayV1 && s.Transport == "streamable-http" {
			continue
		}
		raw, _ := json.Marshal([]any{s.Env, s.Args, s.Command, s.Endpoint})
		if s.Credential != nil && ids[s.Credential.CredentialID] || uses(string(raw)) {
			return s.Name
		}
		// A stdio server that reads the variable by itself inherits the
		// placeholder, and GitHub refuses it. That cannot be told from here.
	}
	for source, text := range map[string]string{"in the crew's MCP configuration": req.CrewMCPConfigJSON, "in the agent's MCP configuration": req.AgentMCPConfigJSON} {
		if uses(text) {
			return source
		}
	}
	return ""
}

// endsReference finds $NAME that is not the start of a longer name.
func endsReference(text, ref string) bool {
	for {
		i := strings.Index(text, ref)
		if i < 0 {
			return false
		}
		text = text[i+len(ref):]
		if text == "" || !(text[0] == '_' || text[0] >= '0' && text[0] <= '9' || text[0] >= 'A' && text[0] <= 'Z' || text[0] >= 'a' && text[0] <= 'z') {
			return true
		}
	}
}

// githubBrokerEnv points gh and git at the broker. Nothing is written into the
// agent's own configuration files.
func githubBrokerEnv(env []string, creds []Credential) []string {
	name := ""
	for _, c := range creds {
		if c.brokeredValue == "" {
			continue
		}
		if name == "" || c.EnvVarName == "GH_TOKEN" || c.EnvVarName == "GITHUB_TOKEN" && name != "GH_TOKEN" {
			name = c.EnvVarName
		}
	}
	if name == "" {
		return env
	}
	ghConfig, gitConfig := githubbroker.AgentSettings(name)
	return appendGitConfigEnv(overrideEnv(env, "GH_CONFIG_DIR", ghConfig), gitConfig)
}

// appendGitConfigEnv adds to GIT_CONFIG_COUNT without losing what is there.
func appendGitConfigEnv(env []string, pairs [][2]string) []string {
	n := 0
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			_, _ = fmt.Sscanf(v, "%d", &n)
		}
	}
	for _, p := range pairs {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", n, p[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n, p[1]))
		n++
	}
	return overrideEnv(env, "GIT_CONFIG_COUNT", fmt.Sprint(n))
}

// crewGitHubState is the per-container union of the tokens its agents brought.
type crewGitHubState struct {
	mu      sync.Mutex
	byAgent map[string][]Credential
}

// crewGitHubCredentials adds the GitHub tokens of the crew's other agents that
// ran in this container. The sidecar is shared, so without them two agents with
// different accounts would restart it for each other and the running one would
// lose GitHub. Who may use which token is checked on every request.
func (o *Orchestrator) crewGitHubCredentials(containerID, agentID string, creds []Credential) []Credential {
	o.mu.RLock()
	enabled := o.githubBroker
	o.mu.RUnlock()
	if !enabled || containerID == "" {
		return creds
	}
	var own []Credential
	have := map[string]bool{}
	for _, c := range creds {
		if c.brokeredValue != "" {
			own = append(own, c)
			have[c.ID] = true
		}
	}
	stateAny, _ := o.crewGitHub.LoadOrStore(containerID, &crewGitHubState{byAgent: map[string][]Credential{}})
	state := stateAny.(*crewGitHubState)
	state.mu.Lock()
	defer state.mu.Unlock()
	state.byAgent[agentID] = own
	agents := make([]string, 0, len(state.byAgent))
	for id := range state.byAgent {
		agents = append(agents, id)
	}
	sort.Strings(agents)
	out := append([]Credential(nil), creds...)
	for _, id := range agents {
		for _, c := range state.byAgent[id] {
			if !have[c.ID] {
				have[c.ID] = true
				out = append(out, c)
			}
		}
	}
	return out
}

func brokersAnyGitHub(creds []Credential) bool {
	for _, c := range creds {
		if c.brokeredValue != "" {
			return true
		}
	}
	return false
}

// SetGitHubBroker applies Config.Credentials.GitHubBroker to every later run.
func (o *Orchestrator) SetGitHubBroker(on bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.githubBroker = on
}
