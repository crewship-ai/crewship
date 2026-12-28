package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/manifest"
)

// Applying Composio grants from a manifest, over the real router and the real
// CLI client. Only Composio itself is replaced.

const composioCrewYAML = `
apiVersion: crewship/v1
kind: Crew
metadata: {name: Apps, slug: apps}
spec:
  agents:
    - name: Riley
      slug: riley
      agent_role: AGENT
      composio_toolkits:
`

type composioApplyEnv struct {
	*manifestServer
	fake *composioBindFake
}

func newComposioApplyEnv(t *testing.T) *composioApplyEnv {
	t.Helper()
	fake := newComposioBindFake(t, gmailGithubAuthConfigs)
	e := &composioApplyEnv{fake: fake, manifestServer: newManifestServer(t, WithComposioConfig(&config.ComposioConfig{BaseURL: fake.srv.URL}))}
	composioOwnKey(t, e.db, "ak_test")
	return e
}

func (e *composioApplyEnv) grants(t *testing.T, lines ...string) *manifest.Bundle {
	t.Helper()
	return e.bundle(t, e.parse(composioCrewYAML+"        - "+strings.Join(lines, "\n        - ")+"\n"))
}

func (e *composioApplyEnv) agentPath(t *testing.T) string {
	t.Helper()
	id, _ := e.find(t, "/api/v1/agents", "slug", "riley")["id"].(string)
	return "/api/v1/integrations/composio/agents/" + id + "/bind"
}

// held lists the stored grants as "app mode user endpoint".
func (e *composioApplyEnv) held(t *testing.T) (apps []string, endpoints map[string]string) {
	t.Helper()
	endpoints = map[string]string{}
	rows, _ := e.get(t, e.agentPath(t)).(map[string]any)["bindings"].([]any)
	for _, row := range rows {
		b := row.(map[string]any)
		app := b["toolkit"].(string)
		apps = append(apps, app+" "+b["mode"].(string)+" "+b["user_id"].(string))
		endpoints[app] = b["endpoint"].(string)
	}
	slices.Sort(apps)
	return apps, endpoints
}

func (e *composioApplyEnv) bind(t *testing.T, body string) (int, string) {
	t.Helper()
	resp, err := e.client.Post(e.agentPath(t), json.RawMessage(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (e *composioApplyEnv) mustBind(t *testing.T, body string) {
	t.Helper()
	if code, answer := e.bind(t, body); code != http.StatusOK {
		t.Fatalf("bind %s: %d %s", body, code, answer)
	}
}

func wantApps(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("stored apps = %q, want %q", got, want)
	}
}

func TestApplyComposioGrants_NewAgentGetsWhatIsDeclared(t *testing.T) {
	e := newComposioApplyEnv(t)
	b := e.grants(t, `{toolkit: gmail, user_id: u1}`)
	e.apply(t, b)
	got, _ := e.held(t)
	wantApps(t, got, "gmail read u1")
	e.wantUnchanged(t, b)
}

func TestApplyComposioGrants_SeveralAppsOfOneAgent(t *testing.T) {
	e := newComposioApplyEnv(t)
	b := e.grants(t, `{toolkit: gmail, mode: custom, tools: [GMAIL_FETCH_EMAILS, GMAIL_SEND_EMAIL], user_id: u1}`, `{toolkit: github, mode: full, user_id: u1}`)
	e.apply(t, b)
	got, _ := e.held(t)
	wantApps(t, got, "github full u1", "gmail custom u1")
	name := composioServerName(manifestFieldsWorkspace, "gmail", composioScopeTag([]string{"GMAIL_FETCH_EMAILS", "GMAIL_SEND_EMAIL"}))
	if tools, ok := e.fake.allowed(name); !ok || len(tools) != 2 {
		t.Errorf("custom tools at Composio = %v (%v), want the two declared", tools, ok)
	}
	e.wantUnchanged(t, b)
}

func TestApplyComposioGrants_KeepsWhatTheAgentHas(t *testing.T) {
	e := newComposioApplyEnv(t)
	e.apply(t, e.grants(t, `{toolkit: gmail, user_id: u1}`))
	e.mustBind(t, `{"user_id":"u1","apps":[{"toolkit":"gmail","mode":"custom","tools":["GMAIL_FETCH_EMAILS"]}]}`)
	_, before := e.held(t)

	b := e.grants(t, `{toolkit: github, mode: full, user_id: u1}`)
	e.apply(t, b)
	got, after := e.held(t)
	wantApps(t, got, "github full u1", "gmail custom u1")
	if before["gmail"] != after["gmail"] {
		t.Errorf("the kept custom grant moved from %s to %s", before["gmail"], after["gmail"])
	}
	e.wantUnchanged(t, b)
}

func TestApplyComposioGrants_ManifestWinsForTheSameApp(t *testing.T) {
	e := newComposioApplyEnv(t)
	e.apply(t, e.grants(t, `{toolkit: gmail, user_id: u1}`))
	e.mustBind(t, `{"user_id":"u1","apps":[{"toolkit":"gmail","mode":"full"},{"toolkit":"github","mode":"full"}]}`)
	b := e.grants(t, `{toolkit: Gmail, mode: custom, tools: [GMAIL_FETCH_EMAILS, GMAIL_LIST_THREADS], user_id: u1}`)
	e.apply(t, b)
	got, wide := e.held(t)
	wantApps(t, got, "github full u1", "gmail custom u1")
	e.wantUnchanged(t, b)

	b = e.grants(t, `{toolkit: gmail, mode: custom, tools: [GMAIL_FETCH_EMAILS], user_id: u1}`)
	e.apply(t, b)
	if _, narrow := e.held(t); narrow["gmail"] == wide["gmail"] {
		t.Error("a shorter tool list was not applied")
	}
	e.wantUnchanged(t, b)
}

func TestApplyComposioGrants_AnotherUserChangesNothing(t *testing.T) {
	e := newComposioApplyEnv(t)
	e.apply(t, e.grants(t, `{toolkit: gmail, user_id: u1}`))
	plan := e.apply(t, e.grants(t, `{toolkit: github, mode: full, user_id: u2}`))
	got, _ := e.held(t)
	wantApps(t, got, "gmail read u1")
	if len(plan.Skipped) != 1 || !strings.Contains(plan.Skipped[0], "github") || !strings.Contains(plan.Skipped[0], "user_id") {
		t.Errorf("skipped = %q, want github named with the reason", plan.Skipped)
	}
}

// What an older CLI sends: one app at the top level.
func TestComposio_BindAgent_AppOutsideApps(t *testing.T) {
	e := newComposioApplyEnv(t)
	e.apply(t, e.grants(t, `{toolkit: gmail, user_id: u1}`))
	for _, body := range []string{
		`{"user_id":"u1","toolkit":"gmail","mode":"read"}`,
		`{"user_id":"u1","toolkit":"gmail"}`,
		`{"user_id":"u1","mode":"read"}`,
		`{"user_id":"u1","toolkits":["github"],"toolkit":"gmail"}`,
		`{"user_id":"u1","toolkits":["gmail"],"mode":"read"}`,
		`{"user_id":"u1","toolkits":["gmail"],"tools":["GMAIL_FETCH_EMAILS"]}`,
		`{"user_id":"u1","toolkits":[],"toolkit":"gmail"}`,
		`{"user_id":"u1","apps":[{"toolkit":"github","mode":"full"}],"mode":"read"}`,
	} {
		if code, answer := e.bind(t, body); code != http.StatusBadRequest || !strings.Contains(answer, "apps[]") {
			t.Errorf("bind %s: %d %s, want 400 naming apps[]", body, code, answer)
		}
	}
	got, _ := e.held(t)
	wantApps(t, got, "gmail read u1")
}

// Custom without tools repeats a grant; it never makes one.
func TestComposio_BindAgent_CustomWithoutToolsOnlyKeeps(t *testing.T) {
	e := newComposioApplyEnv(t)
	e.apply(t, e.grants(t, `{toolkit: gmail, user_id: u1}`))
	const keep = `{"user_id":"u1","apps":[{"toolkit":"gmail","mode":"custom"}]}`
	if code, _ := e.bind(t, keep); code != http.StatusBadRequest {
		t.Errorf("custom without tools over a read grant: %d, want 400", code)
	}
	e.mustBind(t, `{"user_id":"u1","apps":[{"toolkit":"gmail","mode":"custom","tools":["GMAIL_FETCH_EMAILS"]}]}`)
	e.mustBind(t, keep)
	if code, _ := e.bind(t, strings.Replace(keep, "u1", "u2", 1)); code != http.StatusBadRequest {
		t.Errorf("custom without tools as another user: %d, want 400", code)
	}
	got, _ := e.held(t)
	wantApps(t, got, "gmail custom u1")
}

// A tool list is the declared one only when the stored hash says so. Its size
// says nothing, and a row that cannot tell is sent again.
func TestApplyComposioGrants_CustomListIsProvenNotCounted(t *testing.T) {
	e := newComposioApplyEnv(t)
	e.apply(t, e.grants(t, `{toolkit: gmail, mode: custom, tools: [GMAIL_FETCH_EMAILS, GMAIL_SEND_EMAIL], user_id: u1}`))
	_, before := e.held(t)

	b := e.grants(t, `{toolkit: gmail, mode: custom, tools: [gmail_list_threads, GMAIL_FETCH_EMAILS, GMAIL_FETCH_EMAILS], user_id: u1}`)
	e.apply(t, b)
	_, after := e.held(t)
	if before["gmail"] == after["gmail"] {
		t.Error("another list of the same size was taken for the same")
	}
	e.wantUnchanged(t, b)

	for name, change := range map[string]string{
		"a grant from before the hash": `UPDATE workspace_mcp_servers SET config_json = NULL WHERE icon = 'composio'`,
		"a row pointed elsewhere":      `UPDATE workspace_mcp_servers SET endpoint = 'https://mcp.example.test/other?user_id=u1' WHERE icon = 'composio'`,
	} {
		if _, err := e.db.Exec(change); err != nil {
			t.Fatal(err)
		}
		if n := e.plannedGrants(t, b); n != 1 {
			t.Errorf("%s: %d grants planned, want it sent again", name, n)
		}
		e.apply(t, b)
		if _, again := e.held(t); again["gmail"] != after["gmail"] {
			t.Errorf("%s: endpoint = %s, want %s", name, again["gmail"], after["gmail"])
		}
		e.wantUnchanged(t, b)
	}

	// A tool the app does not have is not granted, so the list is never held.
	b = e.grants(t, `{toolkit: gmail, mode: custom, tools: [GMAIL_FETCH_EMAILS, GMAIL_NO_SUCH_TOOL], user_id: u1}`)
	e.apply(t, b)
	if n := e.plannedGrants(t, b); n != 1 {
		t.Errorf("a list with an unknown tool: %d grants planned, want 1", n)
	}
}

func (e *composioApplyEnv) plannedGrants(t *testing.T, b *manifest.Bundle) (n int) {
	t.Helper()
	plan, err := manifest.BuildPlan(context.Background(), manifest.NewClientFromCLI(e.client), b, e.options())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range plan.Items {
		if item.Kind == "composio_grant" && item.Action != manifest.ActionUnchanged {
			n++
		}
	}
	return n
}

func TestComposio_BindAgent_Expected(t *testing.T) {
	e := newComposioApplyEnv(t)
	e.apply(t, e.grants(t, `{toolkit: gmail, mode: custom, tools: [GMAIL_FETCH_EMAILS], user_id: u1}`))
	hash, _ := e.get(t, e.agentPath(t)).(map[string]any)["bindings"].([]any)[0].(map[string]any)["tools_hash"].(string)
	if hash == "" {
		t.Fatal("the listing does not identify the tool list")
	}
	const github = `{"user_id":"u1","apps":[{"toolkit":"gmail","mode":"custom"},{"toolkit":"github","mode":"full"}],"expected":`
	for name, body := range map[string]string{
		"nothing":                 github + `[]}`,
		"another app":             github + `[{"toolkit":"github","mode":"custom","user_id":"u1"}]}`,
		"one app more":            github + `[{"toolkit":"gmail","mode":"custom","user_id":"u1"},{"toolkit":"github","mode":"full","user_id":"u1"}]}`,
		"the same app twice":      github + `[{"toolkit":"gmail","mode":"custom","user_id":"u1"},{"toolkit":"gmail","mode":"custom","user_id":"u1"}]}`,
		"another scope":           github + `[{"toolkit":"gmail","mode":"full","user_id":"u1"}]}`,
		"another user":            github + `[{"toolkit":"gmail","mode":"custom","user_id":"u2"}]}`,
		"another tool list":       github + `[{"toolkit":"gmail","mode":"custom","user_id":"u1","tools_hash":""}]}`,
		"suspended since loading": github + `[{"toolkit":"gmail","mode":"custom","user_id":"u1","suspended":true}]}`,
		"an empty selection":      `{"user_id":"u1","apps":[],"expected":[]}`,
	} {
		created := e.fake.creates
		code, answer := e.bind(t, body)
		var got struct {
			Code    string `json:"code"`
			Current struct {
				Apps []composioAgentBinding `json:"apps"`
			} `json:"current"`
		}
		if err := json.Unmarshal([]byte(answer), &got); err != nil || code != http.StatusConflict || got.Code != "changed_elsewhere" ||
			len(got.Current.Apps) != 1 || got.Current.Apps[0].Toolkit != "gmail" || got.Current.Apps[0].ToolsHash != hash {
			t.Errorf("%s: %d %s, want 409 changed_elsewhere with what the agent holds", name, code, answer)
		}
		if e.fake.creates != created {
			t.Errorf("%s: a server was created at Composio", name)
		}
	}
	apps, _ := e.held(t)
	wantApps(t, apps, "gmail custom u1")

	e.mustBind(t, github+`[{"toolkit":"Gmail","mode":"custom","user_id":"u1","tools_hash":"`+hash+`"}]}`)
	e.mustBind(t, github+`[{"toolkit":"github","mode":"full","user_id":"u1"},{"toolkit":"gmail","mode":"custom","user_id":"u1"}]}`)
	e.mustBind(t, github+`null}`)
	apps, _ = e.held(t)
	wantApps(t, apps, "github full u1", "gmail custom u1")
	e.mustBind(t, `{"user_id":"u1","apps":[],"expected":[{"toolkit":"github","mode":"full","user_id":"u1"},{"toolkit":"gmail","mode":"custom","user_id":"u1"}]}`)
	apps, _ = e.held(t)
	wantApps(t, apps)
}

// Somebody else saves while this request is at Composio, after its first look
// and before its write.
func TestComposio_BindAgent_ChangedDuringTheRequest(t *testing.T) {
	const addGithub = `{"user_id":"u1","apps":[{"toolkit":"gmail","mode":"custom"},{"toolkit":"github","mode":"full"}]`
	for _, tc := range []struct {
		name, body, meanwhile string
		code                  int
		want                  []string
	}{
		{"an app was added", addGithub + `,"expected":[{"toolkit":"gmail","mode":"custom","user_id":"u1"}]}`,
			`{"user_id":"u1","apps":[{"toolkit":"gmail","mode":"custom"},{"toolkit":"slack","mode":"full"}]}`, http.StatusConflict, []string{"gmail custom u1", "slack full u1"}},
		{"the kept grant was narrowed to another scope", addGithub + `}`,
			`{"user_id":"u1","apps":[{"toolkit":"gmail","mode":"read"}]}`, http.StatusConflict, []string{"gmail read u1"}},
		{"the kept grant was removed", addGithub + `}`, `{"user_id":"u1","apps":[]}`, http.StatusConflict, nil},
		{"the kept grant got another tool list", addGithub + `}`,
			`{"user_id":"u1","apps":[{"toolkit":"gmail","mode":"custom","tools":["GMAIL_LIST_THREADS"]}]}`, http.StatusOK, []string{"github full u1", "gmail custom u1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newComposioApplyEnv(t)
			e.apply(t, e.grants(t, `{toolkit: gmail, mode: custom, tools: [GMAIL_FETCH_EMAILS, GMAIL_SEND_EMAIL], user_id: u1}`))
			var theirs map[string]string
			e.fake.onCreate = func() {
				e.mustBind(t, tc.meanwhile)
				_, theirs = e.held(t)
			}
			if code, answer := e.bind(t, tc.body); code != tc.code {
				t.Errorf("answer = %d %s, want %d", code, answer, tc.code)
			}
			got, now := e.held(t)
			wantApps(t, got, tc.want...)
			if now["gmail"] != theirs["gmail"] {
				t.Errorf("gmail = %s, want what they saved: %s", now["gmail"], theirs["gmail"])
			}
		})
	}
}

// Two applies at once: the later write is refused, says so and leaves the other's.
func TestApplyComposioGrants_TwoAtOnce(t *testing.T) {
	e := newComposioApplyEnv(t)
	e.apply(t, e.grants(t, `{toolkit: gmail, user_id: u1}`))
	b := e.grants(t, `{toolkit: github, mode: full, user_id: u1}`)
	e.fake.onCreate = func() {
		e.apply(t, e.grants(t, `{toolkit: slack, mode: full, user_id: u1}`))
	}
	res, err := manifest.Apply(context.Background(), manifest.NewClientFromCLI(e.client), b, e.options())
	if err == nil && res != nil {
		err = res.LastError
	}
	if err == nil || !strings.Contains(err.Error(), "riley") || !strings.Contains(err.Error(), "changed elsewhere") || !strings.Contains(err.Error(), "run it again") {
		t.Errorf("err = %v, want the agent, the reason and what to do", err)
	}
	got, _ := e.held(t)
	wantApps(t, got, "gmail read u1", "slack full u1")
	e.apply(t, b)
	got, _ = e.held(t)
	wantApps(t, got, "github full u1", "gmail read u1", "slack full u1")
}

// Tools left out keeps the list; one sent empty is refused before anything is
// read or created, and the grant stays.
func TestComposio_BindAgent_EmptyToolList(t *testing.T) {
	e := newComposioApplyEnv(t)
	e.apply(t, e.grants(t, `{toolkit: gmail, mode: custom, tools: [GMAIL_FETCH_EMAILS], user_id: u1}`))
	_, before := e.held(t)
	created := e.fake.creates
	for _, app := range []string{
		`{"toolkit":"gmail","mode":"custom","tools":[]}`,
		`{"toolkit":"gmail","mode":"custom","tools":null}`,
		`{"toolkit":"gmail","mode":" Custom ","tools":[" "]}`,
		`{"toolkit":"github","mode":"custom","tools":[]}`,
	} {
		code, answer := e.bind(t, `{"user_id":"u1","apps":[{"toolkit":"slack","mode":"full"},`+app+`]}`)
		if code != http.StatusBadRequest || !strings.Contains(answer, "Off") || !strings.Contains(answer, "leave it out") {
			t.Errorf("%s: %d %s, want 400 with what to do", app, code, answer)
		}
	}
	got, after := e.held(t)
	wantApps(t, got, "gmail custom u1")
	if after["gmail"] != before["gmail"] || e.fake.creates != created {
		t.Error("a refused list changed something")
	}
	e.mustBind(t, `{"user_id":"u1","apps":[{"toolkit":"gmail","mode":"custom"}]}`)
	if _, kept := e.held(t); kept["gmail"] != before["gmail"] {
		t.Error("tools left out did not keep the list")
	}
}
