package orchestrator

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

const (
	githubReal     = "ghp_REALTOKEN0123456789"
	githubPrevious = "ghp_PREVIOUS0123456789"
)

func githubRun(creds ...Credential) AgentRunRequest {
	return AgentRunRequest{AgentID: "agent-a", AgentSlug: "a", CrewID: "crew", WorkspaceID: "ws", RunID: "run-a", ContainerID: "box", Credentials: creds}
}

func githubCred() Credential {
	return Credential{ID: "gh", Type: "CLI_TOKEN", Provider: "GITHUB", EnvVarName: "GH_TOKEN", PlainValue: githubReal, GraceToken: githubPrevious, GraceExpiresAt: "2099-01-01T00:00:00Z", GraceRotationID: "r1"}
}

func brokerOrchestrator(on bool) *Orchestrator {
	return &Orchestrator{githubBroker: on, sidecarEnabled: true, ipcToken: "master"}
}

// Every way a run hands credentials to the agent reads the request, so the real
// value must be nowhere in what those ways produce.
func TestGitHubBrokerLeavesNoRealTokenOnTheAgentSide(t *testing.T) {
	req := githubRun(githubCred(), Credential{ID: "gl", Type: "CLI_TOKEN", Provider: "GITLAB", EnvVarName: "GITLAB_TOKEN", PlainValue: "glpat-stays"})
	if err := brokerOrchestrator(true).brokerGitHubTokens(&req); err != nil {
		t.Fatal(err)
	}
	files, _, _, err := buildCredFilePlan(req.Credentials, "/secrets/a", false)
	if err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(req.Credentials)
	if err != nil {
		t.Fatal(err)
	}
	fileText := ""
	for _, f := range files {
		fileText += f.Value + "\n"
	}
	sides := map[string]string{
		"environment with the sidecar":    strings.Join(githubBrokerEnv(BuildEnvVarsSidecar(req, false), req.Credentials), "\n"),
		"environment without the sidecar": strings.Join(githubBrokerEnv(BuildEnvVars(req, nil, false), req.Credentials), "\n"),
		"credential files":                fileText,
		"the request as JSON":             string(request),
	}
	for name, text := range sides {
		for _, secret := range []string{githubReal, githubPrevious} {
			if strings.Contains(text, secret) {
				t.Errorf("%s holds a real token", name)
			}
		}
	}
	env := sides["environment with the sidecar"]
	if !strings.Contains(env, "GH_TOKEN="+internaltoken.GitHubPlaceholderPrefix) {
		t.Errorf("the agent has no placeholder:\n%s", env)
	}
	if !strings.Contains(env, "GITLAB_TOKEN=glpat-stays") {
		t.Error("a token of another service was changed")
	}
}

func TestGitHubBrokerGivesTheTokenToTheSidecarAndTheScrubber(t *testing.T) {
	req := githubRun(githubCred())
	if err := brokerOrchestrator(true).brokerGitHubTokens(&req); err != nil {
		t.Fatal(err)
	}
	sc := buildSidecarCreds(req.Credentials, nil)
	if len(sc) != 1 || sc[0].Provider != "GITHUB" || sc[0].Token != githubReal || sc[0].ID != "gh" || sc[0].GraceToken != "" {
		t.Errorf("the sidecar gets %+v", sc)
	}
	found := false
	for _, v := range collectSecretValues(req) {
		found = found || v == githubReal
	}
	if !found {
		t.Error("the real token is not scrubbed from the output")
	}
	key := internaltoken.DeriveLLMRouteKey("master", "ws", "crew")
	agent, run, cred, ok := internaltoken.ParseGitHubPlaceholder(key, req.Credentials[0].PlainValue)
	if !ok || agent != "agent-a" || run != "run-a" || cred != "gh" {
		t.Errorf("the sidecar reads the placeholder as %q %q %q %v", agent, run, cred, ok)
	}
}

func TestGitHubBrokerOffChangesNothing(t *testing.T) {
	req := githubRun(githubCred())
	if err := brokerOrchestrator(false).brokerGitHubTokens(&req); err != nil {
		t.Fatal(err)
	}
	if got := req.Credentials[0]; got.PlainValue != githubReal || got.GraceToken != githubPrevious || got.brokeredValue != "" {
		t.Errorf("the credential changed: %+v", got)
	}
	env := []string{"A=1"}
	if got := githubBrokerEnv(env, req.Credentials); len(got) != 1 {
		t.Errorf("the environment changed: %v", got)
	}
	if len(buildSidecarCreds(req.Credentials, nil)) != 0 {
		t.Error("the sidecar was given the token")
	}
}

func TestGitHubBrokerRefusesARunItCannotServe(t *testing.T) {
	stdio := MCPServerConfig{Name: "github", Transport: "stdio", Command: "npx"}
	with := func(change func(*AgentRunRequest, *Orchestrator)) (AgentRunRequest, *Orchestrator) {
		req, o := githubRun(githubCred()), brokerOrchestrator(true)
		change(&req, o)
		return req, o
	}
	cases := []struct {
		name   string
		change func(*AgentRunRequest, *Orchestrator)
		want   string
	}{
		{"the sidecar is off", func(_ *AgentRunRequest, o *Orchestrator) { o.sidecarEnabled = false }, "sidecar"},
		{"no workspace", func(r *AgentRunRequest, _ *Orchestrator) { r.WorkspaceID = "" }, "no identity"},
		{"an MCP server bound to the token", func(r *AgentRunRequest, _ *Orchestrator) {
			s := stdio
			s.Credential = &MCPCredential{PlainValue: githubReal, CredentialID: "gh"}
			r.MCPServers = []MCPServerConfig{s}
		}, `"github"`},
		{"an MCP server that reads the variable", func(r *AgentRunRequest, _ *Orchestrator) {
			s := stdio
			s.Env = map[string]string{"GITHUB_PERSONAL_ACCESS_TOKEN": "${GH_TOKEN}"}
			r.MCPServers = []MCPServerConfig{s}
		}, `"github"`},
		{"the crew's own MCP file", func(r *AgentRunRequest, _ *Orchestrator) {
			r.CrewMCPConfigJSON = `{"mcpServers":{"x":{"env":{"T":"$GH_TOKEN"}}}}`
		}, "crew's MCP configuration"},
		{"an HTTP server without the gateway", func(r *AgentRunRequest, _ *Orchestrator) {
			r.MCPServers = []MCPServerConfig{{Name: "remote", Transport: "streamable-http", Credential: &MCPCredential{CredentialID: "gh"}}}
		}, `"remote"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, o := with(c.change)
			err := o.brokerGitHubTokens(&req)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want it to name %q", err, c.want)
			}
			if strings.Contains(err.Error(), githubReal) {
				t.Error("the error holds the token")
			}
		})
	}
	for name, change := range map[string]func(*AgentRunRequest, *Orchestrator){
		"an HTTP server behind the gateway": func(r *AgentRunRequest, _ *Orchestrator) {
			r.mcpGatewayV1 = true
			r.MCPServers = []MCPServerConfig{{Name: "remote", Transport: "streamable-http", Credential: &MCPCredential{CredentialID: "gh"}}}
		},
		"another variable with a longer name": func(r *AgentRunRequest, _ *Orchestrator) {
			s := stdio
			s.Env = map[string]string{"T": "$GH_TOKEN_OTHER"}
			r.MCPServers = []MCPServerConfig{s}
		},
	} {
		t.Run(name, func(t *testing.T) {
			req, o := with(change)
			if err := o.brokerGitHubTokens(&req); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
	}
}

// Two agents with different accounts share one sidecar. Neither may take the
// other's token out of it, or restart it on every turn.
func TestGitHubBrokerKeepsTheTokensOfTheWholeCrew(t *testing.T) {
	o := brokerOrchestrator(true)
	brokered := func(agent, id, value string) []Credential {
		c := githubCred()
		c.ID, c.PlainValue = id, value
		req := githubRun(c)
		req.AgentID, req.RunID = agent, "run-"+agent
		if err := o.brokerGitHubTokens(&req); err != nil {
			t.Fatal(err)
		}
		return o.crewGitHubCredentials("box", agent, req.Credentials)
	}
	brokered("a", "gh-a", "ghp_A")
	second := sidecarConfigFingerprint("k", brokered("b", "gh-b", "ghp_B"))
	third := brokered("a", "gh-a", "ghp_A")
	if len(third) != 2 {
		t.Fatalf("the sidecar holds %d tokens, want both", len(third))
	}
	if sidecarConfigFingerprint("k", third) != second {
		t.Error("the agents' turns restart the shared sidecar")
	}
	if got := o.crewGitHubCredentials("box", "b", nil); len(got) != 1 || got[0].ID != "gh-a" {
		t.Errorf("a token its agent no longer brings stayed: %+v", got)
	}
}

// git itself reads the settings, so quoting mistakes show here.
func TestGitHubBrokerEnvIsReadByGit(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("this test needs git: %v", err)
	}
	req := githubRun(githubCred())
	if err := brokerOrchestrator(true).brokerGitHubTokens(&req); err != nil {
		t.Fatal(err)
	}
	env := githubBrokerEnv([]string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=Kept", "GH_TOKEN=" + req.Credentials[0].PlainValue}, req.Credentials)
	run := func(stdin string, args ...string) string {
		cmd := exec.Command(git, args...)
		cmd.Env, cmd.Stdin = env, strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return string(out)
	}
	if got := run("", "config", "user.name"); got != "Kept\n" {
		t.Errorf("an earlier setting is lost: %q", got)
	}
	filled := run("protocol=https\nhost=github.com\n\n", "credential", "fill")
	if !strings.Contains(filled, "username=x-access-token\n") || !strings.Contains(filled, "password="+req.Credentials[0].PlainValue+"\n") {
		t.Errorf("git was answered %q", filled)
	}
	if got := run("", "config", "--get-urlmatch", "http.proxy", "https://github.com/a/b"); got != "http://127.0.0.1:9122\n" {
		t.Errorf("git goes to GitHub through %q", got)
	}
	cmd := exec.Command(git, "config", "--get-urlmatch", "http.proxy", "https://gitlab.com/a/b")
	cmd.Env = env
	if out, _ := cmd.Output(); len(out) != 0 {
		t.Errorf("another host goes through the broker: %q", out)
	}
}
