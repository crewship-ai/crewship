package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

func githubBrokerOn(t *testing.T) {
	t.Helper()
	before := pipeline.GitHubBroker()
	pipeline.SetGitHubBroker(true)
	t.Cleanup(func() { pipeline.SetGitHubBroker(before) })
}

func (r *docRig) credential(t *testing.T, id, name, typ, provider string) {
	t.Helper()
	execOrFatal(t, r.db, `INSERT INTO credentials (id, workspace_id, name, type, provider, encrypted_value, status, scope, created_by)
		VALUES (?, ?, ?, ?, ?, 'x', 'ACTIVE', 'WORKSPACE', ?)`, id, r.ws, name, typ, provider, r.user)
}

func TestDoctor_GitHubBroker(t *testing.T) {
	r := newDocRig(t)
	r.credential(t, "gh1", "GH_TOKEN", "CLI_TOKEN", "NONE")
	r.credential(t, "gl1", "GITLAB_TOKEN", "CLI_TOKEN", "GITLAB")
	out, _ := r.get(t, "OWNER")
	findCheck(t, out, "GITHUB_BROKER_OFF")

	r.h.githubBroker = func() bool { return true }
	out, _ = r.get(t, "OWNER")
	if c := findCheck(t, out, "GITHUB_BROKER_ON"); !strings.Contains(c.Message, "keeps 1 GitHub") {
		t.Errorf("message = %q", c.Message)
	}
	r.credential(t, "gh2", "MY_GITHUB_PAT", "SECRET", "NONE")
	out, _ = r.get(t, "OWNER")
	c := findCheck(t, out, "GITHUB_BROKER_PARTIAL")
	if c.Status != doctorWarn || !strings.Contains(c.Message, "MY_GITHUB_PAT (SECRET)") || strings.Contains(c.Message, "GITLAB") {
		t.Errorf("check = %+v", c)
	}
}

func TestGitHubBrokerRefusesMCPSettings(t *testing.T) {
	r := newDocRig(t)
	r.credential(t, "gh1", "WORK_ACCOUNT", "CLI_TOKEN", "GITHUB")
	r.credential(t, "s1", "OTHER", "SECRET", "NONE")
	ctx := context.Background()
	raw := func(name string) string {
		return `{"mcpServers":{"x":{"command":"npx","args":["-y","server"],"env":{"T":"${` + name + `}"}}}}`
	}
	if _, _, err := prepareMCPConfigWrite(ctx, r.db, "OWNER", r.ws, r.crew, raw("WORK_ACCOUNT")); err != nil {
		t.Fatalf("refused with the broker off: %v", err)
	}
	githubBrokerOn(t)
	if _, status, err := prepareMCPConfigWrite(ctx, r.db, "OWNER", r.ws, r.crew, raw("WORK_ACCOUNT")); err == nil || status != http.StatusUnprocessableEntity {
		t.Errorf("a GitHub token in an MCP server was saved: %d %v", status, err)
	}
	if _, _, err := prepareMCPConfigWrite(ctx, r.db, "OWNER", r.ws, r.crew, raw("OTHER")); err != nil {
		t.Errorf("another credential was refused: %v", err)
	}

	execOrFatal(t, r.db, `INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, endpoint, created_at, updated_at) VALUES
		('http', ?, 'h', 'h', 'streamable-http', 'https://example.com/mcp', '2026-01-01', '2026-01-01')`, r.crew)
	execOrFatal(t, r.db, `INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, command, created_at, updated_at) VALUES
		('stdio', ?, 's', 's', 'stdio', 'npx', '2026-01-01', '2026-01-01')`, r.crew)
	for _, c := range []struct {
		server  string
		gateway bool
		want    bool
	}{{"stdio", false, true}, {"stdio", true, true}, {"http", false, true}, {"http", true, false}} {
		got, err := githubBrokerRefusesBinding(ctx, r.db, c.gateway, "CLI_TOKEN", "GITHUB", "gh1", c.server, "crew")
		if err != nil || got != c.want {
			t.Errorf("%s server, gateway %v: refused %v, want %v (%v)", c.server, c.gateway, got, c.want, err)
		}
	}
	if got, err := githubBrokerRefusesBinding(ctx, r.db, false, "SECRET", "NONE", "s1", "stdio", "crew"); err != nil || got {
		t.Errorf("another credential was refused (%v)", err)
	}
}

func TestGitHubBrokerRefusesRoutines(t *testing.T) {
	r := newDocRig(t)
	r.credential(t, "gh1", "WORK_ACCOUNT", "CLI_TOKEN", "GITHUB")
	r.credential(t, "s1", "OTHER", "GENERIC_SECRET", "NONE")
	ctx := context.Background()
	scope := pipeline.RunScope{WorkspaceID: r.ws, AuthorCrewID: r.crew}
	routine := func(ref string) *pipeline.DSL {
		return &pipeline.DSL{Steps: []pipeline.Step{{ID: "s", Type: pipeline.StepHTTP, HTTP: &pipeline.HTTPStep{URL: "https://api.github.com/user", CredentialRef: &pipeline.CredentialRef{Type: ref}}}}}
	}
	if got, err := pipeline.GitHubBrokerRefusal(ctx, r.db, scope, routine("cli_token")); err != nil || got != "" {
		t.Fatalf("refused with the broker off: %q %v", got, err)
	}
	githubBrokerOn(t)
	for ref, want := range map[string]bool{"cli_token": true, "name.WORK_ACCOUNT": true, "generic_secret": false, "api_key": false} {
		got, err := pipeline.GitHubBrokerRefusal(ctx, r.db, scope, routine(ref))
		if err != nil || (got != "") != want {
			t.Errorf("%s: %q %v, want refused %v", ref, got, err, want)
		}
		_, err = pipeline.NewVaultCredentialResolver(r.db)(ctx, scope, ref)
		if refused := err != nil && strings.Contains(err.Error(), "keeps GitHub tokens out of routines"); refused != want {
			t.Errorf("%s at run time: %v, want refused %v", ref, err, want)
		}
	}
}

// A sidecar drops every credential the listing leaves out, so one that holds
// GitHub tokens must be able to see them there, and only their ids.
func TestInternalCredentialsListCLITokensOnRequest(t *testing.T) {
	r := newDocRig(t)
	r.credential(t, "gh1", "GH_TOKEN", "CLI_TOKEN", "GITHUB")
	h := NewInternalHandler(r.db, "tok", newTestLogger())
	list := func(query string) string {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/credentials?workspace_id="+r.ws+"&crew_id="+r.crew+query, nil)
		req.RemoteAddr = "127.0.0.1:9999" // the only caller that may ask for values
		w := httptest.NewRecorder()
		h.ListCredentials(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body)
		}
		return w.Body.String()
	}
	if strings.Contains(list(""), "gh1") {
		t.Error("CLI tokens are listed without being asked for")
	}
	if !strings.Contains(list("&include_cli_tokens=true"), "gh1") {
		t.Error("the sidecar would drop its GitHub token")
	}
	if strings.Contains(list("&include_cli_tokens=true&include_values=true"), "gh1") {
		t.Error("a CLI token is listed with its value")
	}
}

func TestDoctor_NamesRoutinesWithGitHubTokens(t *testing.T) {
	r := newDocRig(t)
	r.credential(t, "gh1", "WORK_ACCOUNT", "CLI_TOKEN", "GITHUB")
	add := func(slug, ref string, visible int) {
		execOrFatal(t, r.db, `INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash, author_crew_id, workspace_visible)
			VALUES (?, ?, ?, ?, ?, 'h', ?, ?)`, slug, r.ws, slug, slug,
			`{"dsl_version":"1.0","name":"`+slug+`","steps":[{"id":"s","type":"http","http":{"url":"https://api.github.com/user","method":"GET","credential_ref":{"type":"`+ref+`"}}}]}`, r.crew, visible)
	}
	add("weather", "api_key", 1)
	out, _ := r.get(t, "OWNER")
	for _, c := range out.Checks {
		if c.Code == "GITHUB_ROUTINES_AFFECTED" {
			t.Fatalf("a routine without a GitHub token was listed: %+v", c)
		}
	}
	add("nightly-issues", "cli_token", 1)
	add("crew-secret-plan", "name.WORK_ACCOUNT", 0)
	out, _ = r.get(t, "OWNER")
	c := findCheck(t, out, "GITHUB_ROUTINES_AFFECTED")
	if c.Status != doctorInfo || !strings.Contains(c.Message, "2 routine(s)") || !strings.Contains(c.Message, "would stop working") || !strings.Contains(c.Message, "nightly-issues and 1 more") || strings.Contains(c.Message, "crew-secret-plan") {
		t.Errorf("before turning it on: %+v", c)
	}
	r.h.githubBroker = func() bool { return true }
	out, _ = r.get(t, "OWNER")
	if c := findCheck(t, out, "GITHUB_ROUTINES_AFFECTED"); c.Status != doctorWarn || !strings.Contains(c.Message, "are refused") {
		t.Errorf("while it is on: %+v", c)
	}
}

// The broker's refusal is said on the draft already, and the draft is still saved.
func TestGitHubBrokerWarnsOnTheDraft(t *testing.T) {
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	execOrFatal(t, h.db, `INSERT INTO credentials (id, workspace_id, name, type, provider, encrypted_value, status, scope, created_by)
		VALUES ('gh1', ?, 'WORK_ACCOUNT', 'CLI_TOKEN', 'GITHUB', 'x', 'ACTIVE', 'WORKSPACE', ?)`, ws, user)
	warning := func(slug, step string) string {
		t.Helper()
		var said []string
		for _, save := range []bool{true, false} {
			body, method, call := "", http.MethodGet, h.GetDraft
			if save {
				body, method, call = `{"slug":"`+slug+`","warning":"made up","document":{"slug":"`+slug+`","name":"N","definition":{"name":"`+slug+`","steps":[`+step+`]}}}`, http.MethodPost, h.SaveDraft
			}
			r := withAuthCtx(withWorkspaceCtx(httptest.NewRequest(method, "/x", strings.NewReader(body)), ws), user, "MANAGER")
			r.SetPathValue("slug", slug)
			w := httptest.NewRecorder()
			call(w, r)
			var d pipeline.Draft
			if err := json.Unmarshal(w.Body.Bytes(), &d); w.Code != http.StatusOK || err != nil || d.Revision != 1 {
				t.Fatalf("%s %s: %d %s", method, slug, w.Code, w.Body)
			}
			said = append(said, d.Warning)
		}
		if said[0] != said[1] {
			t.Errorf("%s: saved %q, read %q", slug, said[0], said[1])
		}
		return said[0]
	}
	step := func(ref string) string {
		return `{"id":"s","type":"http","http":{"url":"https://api.github.com/user","method":"GET","credential_ref":{"type":"` + ref + `"}}}`
	}
	if got := warning("off", step("cli_token")); got != "" {
		t.Errorf("warned with the broker off: %q", got)
	}
	githubBrokerOn(t)
	if got := warning("on", step("cli_token")); !strings.HasPrefix(got, "Publishing this draft will be refused: ") || !strings.Contains(got, "WORK_ACCOUNT") {
		t.Errorf("warning = %q", got)
	}
	if got := warning("other", step("api_key")); got != "" {
		t.Errorf("another credential was warned about: %q", got)
	}
	if got := warning("unfinished", `{"id":"s"}`); got != "" {
		t.Errorf("an unfinished draft was warned about: %q", got)
	}
}
