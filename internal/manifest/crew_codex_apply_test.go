package manifest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/manifest/kinds"
	"gopkg.in/yaml.v3"
)

const crewMise = `mise: {tools: {codex: latest}, ai_cli_check: required, lock: {schema_version: 1, files: {mise.lock: "lockfile_version = 3\n"}}}`

func crewSettings(shape, settings string) string {
	switch shape {
	case "standalone":
		return "apiVersion: crewship/v1\nkind: Crew\nmetadata: {slug: demo, name: Demo}\nspec: {runtime_image: 'node:22', " + settings + "}\n"
	case "bundle":
		return "apiVersion: crewship/v1\nkind: Crew\nmetadata: {slug: demo, name: Demo}\nspec: {agents: [], " + settings + "}\n"
	case "workspace":
		return "apiVersion: crewship/v1\nkind: Workspace\nmetadata: {slug: work, name: Work}\nspec: {crews: [{slug: demo, name: Demo, agents: [], " + settings + "}]}\n"
	}
	panic(shape)
}

type consentAPI struct {
	*fakeAPIClient
	deny          bool
	ignoreConsent bool
	children      bool
}

func (f *consentAPI) Get(ctx context.Context, path string) (*http.Response, error) {
	if path == "/api/v1/workspaces/ws_test" {
		return resp(200, map[string]string{"slug": "work", "name": "Work"}), nil
	}
	if strings.HasSuffix(path, "?codex_readiness=1") {
		return resp(200, map[string]any{"codex_readiness": map[string]string{"state": "unknown"}}), nil
	}
	if f.children && strings.HasSuffix(path, "/integrations") {
		return resp(200, []MCPServerResponse{{ID: "existing", Name: "existing"}}), nil
	}
	return f.fakeAPIClient.Get(ctx, path)
}

func (f *consentAPI) Patch(ctx context.Context, path string, body any) (*http.Response, error) {
	row := f.crewsBySlug["demo"]
	if path != "/api/v1/crews/"+fmt.Sprint(row["id"]) {
		return f.fakeAPIClient.Patch(ctx, path, body)
	}
	f.record("PATCH", path, body)
	patch := body.(map[string]any)
	if _, ok := patch["allow_codex_outer_sandbox"]; ok && f.deny {
		return resp(403, map[string]string{"error": "workspace administration required"}), nil
	}
	if f.ignoreConsent {
		return resp(200, row), nil
	}
	for k, v := range patch {
		row[k] = v
	}
	return resp(200, row), nil
}

func TestCrewDeclarativeSettings(t *testing.T) {
	for _, shape := range []string{"standalone", "bundle", "workspace"} {
		t.Run(shape, func(t *testing.T) {
			ctx := context.Background()
			f := &consentAPI{fakeAPIClient: newFakeAPI(t)}
			apply := func(settings string, dry bool) (*Result, error) {
				b, err := Load([]byte(crewSettings(shape, settings)))
				if err != nil {
					return nil, err
				}
				return Apply(ctx, NewClient(f), b, Options{NoDelete: true, DryRun: dry})
			}
			settings := crewMise + ", allow_codex_outer_sandbox: true"
			if _, err := apply(settings, false); err != nil {
				t.Fatal(err)
			}
			row := f.crewsBySlug["demo"]
			if row["allow_codex_outer_sandbox"] != true {
				t.Fatalf("missing explicit consent: %v", row)
			}
			raw, _ := row["mise_config"].(string)
			cfg, err := devcontainer.ParseMiseConfig(raw)
			if err != nil || cfg.Lock == nil || cfg.Lock.Files["mise.lock"] != "lockfile_version = 3\n" || cfg.AICLICheck != "required" || cfg.Tools["codex"] != "latest" {
				t.Fatalf("lost mise: %s %v", raw, err)
			}
			var stored map[string]any
			if err := json.Unmarshal([]byte(raw), &stored); err != nil {
				t.Fatal(err)
			}
			formatted, _ := json.MarshalIndent(stored, "", "  ")
			row["mise_config"] = string(formatted)
			r, err := apply(settings, false)
			if err != nil || r.Updated != 0 || r.Unchanged != 1 {
				t.Fatalf("second apply: %+v %v", r, err)
			}
			row["mise_config"] = nil
			f.deny = true
			r, err = apply(crewMise, true)
			if err != nil || r.Updated != 1 || row["mise_config"] != nil {
				t.Fatalf("plan: %+v %v", r, err)
			}
			if _, err := apply(crewMise, false); err != nil || row["mise_config"] != raw || row["allow_codex_outer_sandbox"] != true {
				t.Fatalf("omitted consent: %v %v", row, err)
			}
			for _, value := range []bool{false, true} {
				change := fmt.Sprintf("allow_codex_outer_sandbox: %t", value)
				f.deny = true
				if _, err := apply(change, false); err == nil || row["allow_codex_outer_sandbox"] == value {
					t.Fatalf("unauthorized %v: %v", value, err)
				}
				f.deny = false
				if _, err := apply(change, false); err != nil || row["allow_codex_outer_sandbox"] != value || row["mise_config"] != raw {
					t.Fatalf("change %v: %v %v", value, row, err)
				}
			}
			var exported string
			if shape == "standalone" {
				docs, err := kinds.ExportCrews(ctx, NewKindsClient(NewClient(f)))
				if err != nil || len(docs) != 1 {
					t.Fatalf("export %v %v", docs, err)
				}
				b, err := yaml.Marshal(docs[0])
				if err != nil {
					t.Fatal(err)
				}
				exported = string(b)
			} else if shape == "workspace" {
				exported, err = ExportWorkspace(ctx, NewClient(f), DefaultExportOptions())
				if err != nil {
					t.Fatal(err)
				}
			} else {
				exported, err = ExportCrew(ctx, NewClient(f), "demo", DefaultExportOptions())
				if err != nil {
					t.Fatal(err)
				}
			}
			if strings.Contains(exported, "allow_codex_outer_sandbox") {
				t.Fatal("export granted consent")
			}
			b, err := Load([]byte(exported))
			if err != nil {
				t.Fatal(err)
			}
			dest := newFakeAPI(t)
			if _, err = Apply(ctx, NewClient(dest), b, Options{NoDelete: true}); err != nil {
				t.Fatal(err)
			}
			imported := dest.crewsBySlug["demo"]
			if imported["allow_codex_outer_sandbox"] != nil || !sameJSONDocument(raw, fmt.Sprint(imported["mise_config"])) {
				t.Fatalf("import: %v", imported)
			}
		})
	}
}

func TestCrewMiseConflictBeforeWrite(t *testing.T) {
	for _, shape := range []string{"standalone", "bundle", "workspace"} {
		t.Run(shape, func(t *testing.T) {
			b, err := Load([]byte(crewSettings(shape, crewMise+", devcontainer: {mise: '[tools]'}")))
			if err != nil {
				t.Fatal(err)
			}
			f := newFakeAPI(t)
			_, err = Apply(context.Background(), NewClient(f), b, Options{})
			if err == nil || !strings.Contains(err.Error(), "devcontainer.mise") {
				t.Fatalf("conflict: %v", err)
			}
			for _, call := range f.Calls {
				if call.Method != "GET" {
					t.Fatal(call.Method)
				}
			}
		})
	}
}

func TestCrewConsentFailClosed(t *testing.T) {
	for _, shape := range []string{"standalone", "bundle", "workspace"} {
		t.Run(shape, func(t *testing.T) {
			for _, literal := range []string{"yes", "on", `"true"`, "1"} {
				if _, err := Load([]byte(crewSettings(shape, "allow_codex_outer_sandbox: "+literal))); err == nil {
					t.Errorf("accepted %s", literal)
				}
			}
			ctx := context.Background()
			f := &consentAPI{fakeAPIClient: newFakeAPI(t), deny: true}
			b, err := Load([]byte(crewSettings(shape, "allow_codex_outer_sandbox: true")))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(ctx, NewClient(f), b, Options{}); err == nil || !strings.Contains(err.Error(), "crew created but") {
				t.Fatalf("denied follow-up: %v", err)
			}
			row := f.crewsBySlug["demo"]
			if row == nil || row["allow_codex_outer_sandbox"] != nil {
				t.Fatalf("create granted consent: %v", row)
			}
			f.deny = false
			id := row["id"]
			retry, err := Apply(ctx, NewClient(f), b, Options{})
			if err != nil || retry.Updated != 1 || row["allow_codex_outer_sandbox"] != true {
				t.Fatalf("authorized retry: %+v %v %v", retry, row, err)
			}
			again, err := Apply(ctx, NewClient(f), b, Options{})
			if err != nil || again.Unchanged != 1 {
				t.Fatalf("third apply: %+v %v", again, err)
			}
			posts, patches := 0, 0
			for _, call := range f.Calls {
				switch call.Method {
				case "POST":
					posts++
				case "PATCH":
					patches++
					if call.Path != "/api/v1/crews/"+fmt.Sprint(id) || call.Body["allow_codex_outer_sandbox"] != true {
						t.Fatalf("unexpected consent patch: %+v", call)
					}
				}
			}
			if posts != 1 || patches != 2 {
				t.Fatalf("writes across three applies: %+v", f.Calls)
			}
			f.ignoreConsent = true
			for _, old := range []any{nil, false} {
				row["allow_codex_outer_sandbox"] = old
				if _, err := Apply(ctx, NewClient(f), b, Options{}); err == nil || !strings.Contains(err.Error(), "did not acknowledge") {
					t.Fatalf("server returned %v: %v", old, err)
				}
			}
		})
	}
}

func TestCrewMisePreservesExistingChildren(t *testing.T) {
	for _, shape := range []string{"bundle", "workspace"} {
		t.Run(shape, func(t *testing.T) {
			f := &consentAPI{fakeAPIClient: newFakeAPI(t), children: true}
			f.crewsBySlug["demo"] = map[string]any{"slug": "demo", "id": "crew", "name": "Demo"}
			f.agentsBySlug["existing"] = map[string]any{"id": "existing", "slug": "existing", "crew_id": "crew"}
			b, err := Load([]byte(crewSettings(shape, crewMise)))
			if err != nil {
				t.Fatal(err)
			}
			r, err := Apply(context.Background(), NewClient(f), b, Options{NoDelete: true})
			if err != nil || r.Updated != 1 || r.Deleted != 0 {
				t.Fatalf("configuration-only apply: %+v %v", r, err)
			}
			if _, ok := f.crewsBySlug["demo"]["allow_codex_outer_sandbox"]; ok {
				t.Fatal("mise implicitly changed consent")
			}
		})
	}
}

func TestCrewMiseNestedAgentDrift(t *testing.T) {
	text := strings.Replace(crewSettings("bundle", crewMise), "agents: []", "agents: [{slug: alice, name: Alice, agent_role: LEAD, cli_adapter: CODEX_CLI}] ", 1)
	b, err := Load([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	f := &consentAPI{fakeAPIClient: newFakeAPI(t)}
	f.crewsBySlug["demo"] = map[string]any{"slug": "demo", "id": "crew", "name": "Demo", "mise_config": nil}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		r, err := Apply(ctx, NewClient(f), b, Options{NoDelete: true})
		if err != nil {
			t.Fatal(err)
		}
		if (i == 0 && r.Updated != 1) || (i == 1 && (r.Updated != 0 || r.Created != 0)) {
			t.Fatalf("apply %d: %+v", i, r)
		}
	}
	row := f.crewsBySlug["demo"]
	if row["mise_config"] == nil || row["allow_codex_outer_sandbox"] != nil {
		t.Fatalf("unexpected settings: %v", row)
	}
}

func TestCrewMiseLegacyTOML(t *testing.T) {
	ctx := context.Background()
	f := newFakeAPI(t)
	const raw = "[tools]\nnode = \"22\"\n"
	f.crewsBySlug["demo"] = map[string]any{"slug": "demo", "name": "Demo", "id": "crew", "runtime_image": "node:22", "mise_config": raw}
	docs, err := kinds.ExportCrews(ctx, NewKindsClient(NewClient(f)))
	if err != nil || len(docs) != 1 {
		t.Fatalf("export: %v %v", docs, err)
	}
	data, err := yaml.Marshal(docs[0])
	if err != nil {
		t.Fatal(err)
	}
	b, err := Load(data)
	if err != nil {
		t.Fatal(err)
	}
	dest := newFakeAPI(t)
	for i := 0; i < 2; i++ {
		r, err := Apply(ctx, NewClient(dest), b, Options{})
		if err != nil || dest.crewsBySlug["demo"]["mise_config"] != raw || (i == 1 && r.Unchanged != 1) {
			t.Fatalf("TOML apply %d: %+v %v %s", i, r, err, data)
		}
	}
}

func TestCrewConsentOnlyExport(t *testing.T) {
	ctx := context.Background()
	for _, shape := range []string{"bundle", "workspace"} {
		t.Run(shape, func(t *testing.T) {
			f := &consentAPI{fakeAPIClient: newFakeAPI(t)}
			b, err := Load([]byte(crewSettings(shape, "allow_codex_outer_sandbox: true")))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(ctx, NewClient(f), b, Options{}); err != nil {
				t.Fatal(err)
			}
			var exported string
			if shape == "bundle" {
				exported, err = ExportCrew(ctx, NewClient(f), "demo", DefaultExportOptions())
			} else {
				exported, err = ExportWorkspace(ctx, NewClient(f), DefaultExportOptions())
			}
			if err != nil || strings.Contains(exported, "allow_codex_outer_sandbox") {
				t.Fatalf("export: %v %s", err, exported)
			}
			b, err = Load([]byte(exported))
			if err != nil {
				t.Fatal(err)
			}
			dest := newFakeAPI(t)
			for i := 0; i < 2; i++ {
				r, err := Apply(ctx, NewClient(dest), b, Options{})
				if err != nil || dest.crewsBySlug["demo"] == nil || dest.crewsBySlug["demo"]["allow_codex_outer_sandbox"] != nil || (i == 1 && r.Unchanged != 1) {
					t.Fatalf("import %d: %+v %v", i, r, err)
				}
			}
		})
	}
}

func TestCrewConsentRevokeWithoutName(t *testing.T) {
	ctx := context.Background()
	f := &consentAPI{fakeAPIClient: newFakeAPI(t)}
	row := map[string]any{"slug": "demo", "id": "crew", "name": "Original", "allow_codex_outer_sandbox": true}
	f.crewsBySlug["demo"] = row
	doc := strings.Replace(crewSettings("workspace", "allow_codex_outer_sandbox: false"), "name: Demo, agents: [], ", "", 1)
	b, err := Load([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		r, err := Apply(ctx, NewClient(f), b, Options{})
		if err != nil || row["allow_codex_outer_sandbox"] != false || row["name"] != "Original" || (i == 1 && r.Unchanged != 1) {
			t.Fatalf("revoke %d: %+v %v %v", i, r, row, err)
		}
	}
	for _, call := range f.Calls {
		if _, ok := call.Body["name"]; call.Method == "PATCH" && ok {
			t.Fatalf("unexpected name: %+v", call)
		}
	}
}

type codexBlockedAPI struct{ *fakeAPIClient }

func (f *codexBlockedAPI) Get(ctx context.Context, path string) (*http.Response, error) {
	if path == "/api/v1/crews/crew?codex_readiness=1" || path == "/api/v1/crews?codex_readiness=new" {
		return resp(200, map[string]any{"codex_readiness": map[string]any{"state": "blocked", "reasons": []string{"launcher mount"}}}), nil
	}
	return f.fakeAPIClient.Get(ctx, path)
}

func TestCodexReadinessBundleActivation(t *testing.T) {
	text := strings.Replace(crewSettings("bundle", crewMise), "agents: []", "agents: [{slug: alice, name: Alice, agent_role: LEAD, cli_adapter: CODEX_CLI, tool_profile: FULL}] ", 1)
	b, err := Load([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	f := &codexBlockedAPI{newFakeAPI(t)}
	for _, existing := range []bool{false, true} {
		if existing {
			f.agentsBySlug["alice"] = map[string]any{"id": "agent", "slug": "alice", "crew_id": "crew", "cli_adapter": "CODEX_CLI", "tool_profile": "CODING"}
			f.crewsBySlug["demo"] = map[string]any{"slug": "demo", "id": "crew", "name": "Demo"}
		}
		if _, err := Apply(t.Context(), NewClient(f), b, Options{NoDelete: true}); err == nil || !strings.Contains(err.Error(), "launcher mount") {
			t.Fatalf("blocked agent apply: %v", err)
		}
		for _, call := range f.Calls {
			if call.Method != "GET" {
				t.Fatal(call.Method)
			}
		}
	}
}

type legacyConsentAPI struct{ *consentAPI }

func (f *legacyConsentAPI) Get(ctx context.Context, path string) (*http.Response, error) {
	if strings.Contains(path, "codex_readiness=") {
		state := "blocked"
		if f.crewsBySlug["demo"]["allow_codex_outer_sandbox"] == true {
			state = "unknown"
		}
		return resp(200, map[string]any{"codex_readiness": map[string]any{"state": state, "requires_consent": true}}), nil
	}
	return f.consentAPI.Get(ctx, path)
}

func (f *legacyConsentAPI) Post(ctx context.Context, path string, body any) (*http.Response, error) {
	if path == "/api/v1/agents" && f.crewsBySlug["demo"]["allow_codex_outer_sandbox"] != true {
		return resp(409, map[string]string{"error": "missing consent"}), nil
	}
	return f.consentAPI.Post(ctx, path, body)
}

func TestCodexTargetConsent(t *testing.T) {
	for _, shape := range []string{"bundle", "standalone"} {
		for _, grant := range []bool{false, true} {
			f := &legacyConsentAPI{&consentAPI{fakeAPIClient: newFakeAPI(t)}}
			f.crewsBySlug["demo"] = map[string]any{"slug": "demo", "id": "crew", "name": "Demo", "allow_codex_outer_sandbox": !grant}
			doc := crewSettings(shape, fmt.Sprintf("allow_codex_outer_sandbox: %t", grant))
			if shape == "standalone" {
				doc += "---\napiVersion: crewship/v1\nkind: Agent\nmetadata: {slug: alice, name: Alice}\nspec: {crew_slug: demo, prompt: test, cli_adapter: CODEX_CLI}\n"
			} else {
				doc = strings.Replace(doc, "agents: []", "agents: [{slug: alice, name: Alice, agent_role: LEAD, cli_adapter: CODEX_CLI}]", 1)
			}
			b, err := Load([]byte(doc))
			if err != nil {
				t.Fatal(err)
			}
			_, err = Apply(t.Context(), NewClient(f), b, Options{NoDelete: true})
			var writes []string
			for _, call := range f.Calls {
				if call.Method != "GET" {
					writes = append(writes, call.Method+" "+call.Path)
				}
			}
			if grant {
				if err != nil || len(f.agentsBySlug) != 1 || strings.Join(writes, ",") != "PATCH /api/v1/crews/crew,POST /api/v1/agents" {
					t.Fatal(shape, err, writes)
				}
			} else if err == nil || !strings.Contains(err.Error(), "override") || len(writes) != 0 {
				t.Fatal(shape, err, writes)
			}
		}
	}
}
