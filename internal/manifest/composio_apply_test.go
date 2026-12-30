package manifest

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The handler side of these is internal/api/manifest_composio_apply_test.go.

func composioBundle(t *testing.T, grants ...ComposioToolkitGrant) (*Bundle, *fakeAPIClient) {
	t.Helper()
	b, err := Load([]byte(`apiVersion: crewship/v1
kind: Crew
metadata: {name: Apps, slug: apps}
spec:
  agents:
    - {name: Riley, slug: riley, agent_role: AGENT}
`))
	if err != nil {
		t.Fatal(err)
	}
	b.Documents[0].Spec.Agents[0].ComposioToolkits = grants
	api := newFakeAPI(t)
	api.composioBindings = []map[string]any{}
	return b, api
}

// composioAgentExists puts the agent in its crew, so planning finds it.
func composioAgentExists(api *fakeAPIClient) {
	api.crewsBySlug["apps"] = map[string]any{"id": "cr_1", "slug": "apps"}
	api.agentsBySlug["riley"] = map[string]any{"id": "ag_1", "slug": "riley", "crew_id": "cr_1"}
}

func composioPosts(api *fakeAPIClient) (bodies []string) {
	for _, call := range api.Calls {
		if call.Method == "POST" && strings.HasSuffix(call.Path, "/bind") {
			raw, _ := json.Marshal(call.Body)
			bodies = append(bodies, string(raw))
		}
	}
	return bodies
}

func TestComposioGrants_OneRequestForAnAgent(t *testing.T) {
	b, api := composioBundle(t,
		ComposioToolkitGrant{Toolkit: "gmail", UserID: "u1"},
		ComposioToolkitGrant{Toolkit: "github", Mode: "custom", Tools: []string{"A", "B"}, UserID: "u1"},
	)
	composioAgentExists(api)
	api.composioBindings = []map[string]any{
		{"toolkit": "slack", "mode": "custom", "user_id": "u1", "tools_hash": "h1"},
		{"toolkit": "gmail", "mode": "full", "user_id": "u1"},
	}
	if _, err := Apply(context.Background(), NewClient(api), b, Options{Yes: true}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	want := `{"apps":[{"toolkit":"slack","mode":"custom"},{"toolkit":"gmail","mode":"read"},{"toolkit":"github","mode":"custom","tools":["A","B"]}],"expected":[{"toolkit":"slack","mode":"custom","user_id":"u1","tools_hash":"h1"},{"toolkit":"gmail","mode":"full","user_id":"u1","tools_hash":""}],"user_id":"u1"}`
	if got := composioPosts(api); len(got) != 1 || got[0] != want {
		t.Errorf("requests = %v\nwant one: %s", got, want)
	}
}

// What the agent has could not be read: nothing is sent and the run says so,
// for an agent that exists (planning) and for one the run creates (apply).
func TestComposioGrants_UnreadStateChangesNothing(t *testing.T) {
	for name, answer := range map[string]func() *http.Response{
		"refused":      func() *http.Response { return resp(500, map[string]any{"error": "down"}) },
		"without list": func() *http.Response { return resp(200, map[string]any{}) },
	} {
		for _, exists := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				b, api := composioBundle(t, ComposioToolkitGrant{Toolkit: "gmail", UserID: "u1"})
				if exists {
					composioAgentExists(api)
				}
				api.composioRead = answer
				_, err := Apply(context.Background(), NewClient(api), b, Options{Yes: true})
				if err == nil || !strings.Contains(err.Error(), "already has") {
					t.Errorf("exists=%v: err = %v, want the failed read named", exists, err)
				}
				if got := composioPosts(api); len(got) != 0 {
					t.Errorf("exists=%v: sent %v", exists, got)
				}
			})
		}
	}
}

func TestComposioGrants_SkippedAsAWhole(t *testing.T) {
	read := func(toolkit, user string) ComposioToolkitGrant {
		return ComposioToolkitGrant{Toolkit: toolkit, UserID: user}
	}
	for _, tc := range []struct {
		name     string
		existing []map[string]any
		grants   []ComposioToolkitGrant
		skipped  int
	}{
		{"two users declared", nil, []ComposioToolkitGrant{read("gmail", "u1"), read("github", "u2")}, 2},
		{"another user holds an app", []map[string]any{{"toolkit": "slack", "mode": "full", "user_id": "u9"}}, []ComposioToolkitGrant{read("gmail", "u1")}, 1},
		{"the same app as another user", []map[string]any{{"toolkit": "gmail", "mode": "read", "user_id": "u9"}}, []ComposioToolkitGrant{read("gmail", "u1")}, 1},
		{"a grant without an app name", []map[string]any{{"toolkit": "", "mode": "full", "user_id": "u1"}}, []ComposioToolkitGrant{read("gmail", "u1")}, 1},
		{"a grant of unknown scope", []map[string]any{{"toolkit": "slack", "mode": "", "user_id": "u1"}}, []ComposioToolkitGrant{read("gmail", "u1")}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, api := composioBundle(t, tc.grants...)
			composioAgentExists(api)
			if tc.existing != nil {
				api.composioBindings = tc.existing
			}
			plan, err := BuildPlan(context.Background(), NewClient(api), b, Options{Mode: ApplyUpsert})
			if err != nil {
				t.Fatalf("plan: %v", err)
			}
			for _, item := range plan.Items {
				if item.Kind == "composio_grant" {
					t.Errorf("planned %s", item.Line())
				}
			}
			var skipped []string
			for _, s := range plan.Skipped {
				if strings.HasPrefix(s, "composio grant") {
					skipped = append(skipped, s)
				}
			}
			if len(skipped) != tc.skipped {
				t.Errorf("skipped = %q, want %d", skipped, tc.skipped)
			}
		})
	}
}

// The agent's apps changed between the plan and its execution: nothing is sent.
func TestComposioGrants_ChangedSinceThePlan(t *testing.T) {
	held := map[string]any{"toolkit": "slack", "mode": "custom", "user_id": "u1", "tools_hash": "h1"}
	for name, later := range map[string][]map[string]any{
		"removed":           {},
		"added":             {held, {"toolkit": "drive", "mode": "read", "user_id": "u1"}},
		"another scope":     {{"toolkit": "slack", "mode": "full", "user_id": "u1"}},
		"another tool list": {{"toolkit": "slack", "mode": "custom", "user_id": "u1", "tools_hash": "h2"}},
	} {
		t.Run(name, func(t *testing.T) {
			b, api := composioBundle(t, ComposioToolkitGrant{Toolkit: "gmail", UserID: "u1"})
			composioAgentExists(api)
			answers := [][]map[string]any{{held}, later}
			api.composioRead = func() *http.Response {
				rows := answers[0]
				if len(answers) > 1 {
					answers = answers[1:]
				}
				return resp(200, map[string]any{"bindings": rows})
			}
			res, err := Apply(context.Background(), NewClient(api), b, Options{Yes: true})
			if err == nil && res != nil {
				err = res.LastError
			}
			if err == nil || !strings.Contains(err.Error(), "changed elsewhere") {
				t.Errorf("err = %v, want changed elsewhere", err)
			}
			if got := composioPosts(api); len(got) != 0 {
				t.Errorf("sent %v", got)
			}
		})
	}
}

// Without a hash from the server a declared list is sent; without a declared
// list any custom grant will do.
func TestComposioGrantSatisfied_CustomList(t *testing.T) {
	existing := []ComposioBinding{{Toolkit: "gmail", Mode: "custom", UserID: "u1"}}
	if composioGrantSatisfied(existing, ComposioApp{Toolkit: "gmail", Mode: "custom", Tools: []string{"A"}}) {
		t.Error("an unknown tool list was taken for the declared one")
	}
	if !composioGrantSatisfied(existing, ComposioApp{Toolkit: "gmail", Mode: "custom"}) {
		t.Error("a grant that declares no list was not satisfied")
	}
}

func TestComposioGrants_EmptyToolList(t *testing.T) {
	const doc = `apiVersion: crewship/v1
kind: Crew
metadata: {name: Apps, slug: apps}
spec:
  agents:
    - name: Riley
      slug: riley
      agent_role: AGENT
      composio_toolkits:
        - {toolkit: gmail, mode: custom, user_id: u1%s}
`
	apply := func(t *testing.T, field string) (*fakeAPIClient, error) {
		t.Helper()
		api := newFakeAPI(t)
		api.composioBindings = []map[string]any{{"toolkit": "gmail", "mode": "custom", "user_id": "u1", "tools_hash": "h1"}}
		composioAgentExists(api)
		b, err := Load([]byte(strings.Replace(doc, "%s", field, 1)))
		if err != nil {
			return api, err
		}
		res, err := Apply(context.Background(), NewClient(api), b, Options{Yes: true})
		if err == nil && res != nil {
			err = res.LastError
		}
		return api, err
	}
	for _, field := range []string{", tools: []", ", tools: null", ", tools: ~", ", tools: ", `, tools: [""]`} {
		api, err := apply(t, field)
		if err == nil || !strings.Contains(err.Error(), "composio_toolkits[gmail].tools is empty") || !strings.Contains(err.Error(), "Off") {
			t.Errorf("%q: err = %v, want the empty list refused with what to do", field, err)
		}
		for _, call := range api.Calls {
			if call.Method != "GET" {
				t.Errorf("%q: sent %s %s", field, call.Method, call.Path)
			}
		}
	}
	workspace, err := Load([]byte(`apiVersion: crewship/v1
kind: Workspace
metadata: {name: Demo, slug: demo}
spec:
  crews:
    - slug: apps
      name: Apps
      agents:
        - name: Riley
          slug: riley
          composio_toolkits: [{toolkit: gmail, mode: custom, tools: null}, {toolkit: github, mode: write}]
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := workspace.Validate(); err == nil || !strings.Contains(err.Error(), "[gmail].tools is empty") || !strings.Contains(err.Error(), `[github].mode "write" invalid`) {
		t.Errorf("workspace: err = %v, want both grants named", err)
	}
	if api, err := apply(t, ""); err != nil || len(composioPosts(api)) != 0 {
		t.Errorf("tools left out: err = %v, sent %v; want the list kept", err, composioPosts(api))
	}
	if _, err := apply(t, ", toolz: [A]"); err == nil || !strings.Contains(err.Error(), "toolz") {
		t.Errorf("err = %v, want the unknown field named", err)
	}
}
