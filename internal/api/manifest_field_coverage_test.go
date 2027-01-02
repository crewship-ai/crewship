package api

// Every field a crew, agent or routine manifest accepts has to reach the
// server or be listed here with the reason it does not. The test applies the
// manifests to the real router and reads the result back over the API, so it
// also sees a field that the server itself ignores.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/manifest"
	"github.com/crewship-ai/crewship/internal/manifest/kinds"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/serviceconfig"
)

// fieldRule says what happens to one manifest field.
type fieldRule struct {
	stored string // "<object>.<key>" as read back by manifestServer.object
	other  any    // a second value; applying it must plan an update and be stored
	fixed  string // why there is no second value
	exact  bool   // the server may not add to the value or reorder it
	skip   string // why the field is not stored, or which test covers it
}

const (
	descriptive = "descriptive only, see docs/configuration/manifest-schema.mdx"
	identity    = "names the object; another value is another object"
	otherPlace  = "another place for the metadata field, which wins; TestApplyCrewMetadata"
)

func fieldImage(host, name string) string { return host + "/library/" + name }

func bundledCrewRules(host string) map[string]fieldRule {
	return map[string]fieldRule{
		"metadata.name":               {stored: "crew.name", other: "Renamed"},
		"metadata.slug":               {stored: "crew.slug", fixed: identity},
		"metadata.description":        {stored: "crew.description", other: "Another description."},
		"metadata.icon":               {stored: "crew.icon", other: "code"},
		"metadata.color":              {stored: "crew.color", other: "green"},
		"metadata.author":             {skip: descriptive},
		"metadata.version":            {skip: descriptive},
		"metadata.license":            {skip: descriptive},
		"metadata.preferred_language": {skip: descriptive},
		"metadata.labels":             {skip: descriptive},

		"spec.slug":        {stored: "crew.slug", fixed: identity},
		"spec.name":        {stored: "crew.name", fixed: otherPlace},
		"spec.description": {stored: "crew.description", fixed: otherPlace},
		"spec.icon":        {stored: "crew.icon", fixed: otherPlace},
		"spec.color":       {stored: "crew.color", fixed: otherPlace},

		"spec.mise.tools":                {stored: "crew.mise.tools", other: map[string]any{"jq": "1.7.1"}},
		"spec.mise.raw":                  {stored: "crew.mise", other: map[string]any{"env": map[string]any{"MISE_A": "2"}}},
		"spec.mise.ai_cli_check":         {skip: "TestCrewMiseConfig and the devcontainer package cover its values"},
		"spec.mise.lock":                 {skip: "the lock tests of internal/manifest and internal/devcontainer"},
		"spec.allow_codex_outer_sandbox": {stored: "crew.allow_codex_outer_sandbox", other: true},

		"spec.devcontainer.image":                   {stored: "crew.runtime_image", other: fieldImage(host, "other:1")},
		"spec.devcontainer.runtime_image":           {skip: "wins over image; TestBuildCrewBody"},
		"spec.devcontainer.features":                {stored: "crew.devcontainer.features", other: map[string]any{"ghcr.io/devcontainers/features/node:1": map[string]any{"version": "22"}}},
		"spec.devcontainer.env":                     {stored: "crew.devcontainer.containerEnv", other: map[string]any{"FIELD_ENV": "2"}},
		"spec.devcontainer.raw":                     {stored: "crew.devcontainer", other: map[string]any{"postCreateCommand": "echo two"}},
		"spec.devcontainer.mise":                    {skip: "the older spelling of spec.mise; the two cannot be combined"},
		"spec.devcontainer.memory_mb":               {stored: "crew.container_memory_mb", other: 3072},
		"spec.devcontainer.cpus":                    {stored: "crew.container_cpus", other: 3.0},
		"spec.devcontainer.ttl_hours":               {stored: "crew.container_ttl_hours", other: 6},
		"spec.devcontainer.network_mode":            {stored: "crew.network_mode", fixed: "any other mode drops allowed_domains"},
		"spec.devcontainer.allowed_domains":         {stored: "crew.allowed_domains", other: []any{"example.org"}},
		"spec.devcontainer.allow_private_endpoints": {stored: "crew.allow_private_endpoints", other: false},

		"spec.credentials[].env":         {stored: "credential.name", fixed: identity},
		"spec.credentials[].provider":    {stored: "credential.provider", fixed: "an existing credential keeps its own, the plan says so; TestCredentialKeeps"},
		"spec.credentials[].type":        {stored: "credential.type", fixed: "an existing credential keeps its own, the plan says so; TestCredentialKeeps"},
		"spec.credentials[].label":       {stored: "credential.account_label", fixed: "an existing credential keeps its own, the plan says so; TestCredentialKeeps"},
		"spec.credentials[].description": {stored: "credential.description", fixed: "an existing credential keeps its own, the plan says so; TestCredentialKeeps"},
		"spec.credentials[].help_url":    {skip: "for the reader of the manifest, not stored"},
		"spec.credentials[].required":    {skip: "reserved, see docs/manifest/workspace.md"},

		"spec.mcp_servers[].name":         {stored: "mcp.name", fixed: identity},
		"spec.mcp_servers[].display_name": {stored: "mcp.display_name", other: "Other name"},
		"spec.mcp_servers[].transport":    {stored: "mcp.transport", fixed: "the other transport needs other fields; TestMCPPatch_Drift"},
		"spec.mcp_servers[].command":      {stored: "mcp.command", other: "node"},
		"spec.mcp_servers[].args":         {stored: "mcp.args", exact: true, other: []any{"-y", "other"}},
		"spec.mcp_servers[].endpoint":     {stored: "mcp.endpoint", other: "https://mcp.example.com/two"},
		"spec.mcp_servers[].env_mapping":  {stored: "mcp.env", other: map[string]any{"SERVER_TOKEN": "SECOND_TOKEN"}},
		"spec.mcp_servers[].icon":         {stored: "mcp.icon", other: "globe"},
		"spec.mcp_servers[].enabled":      {stored: "mcp.enabled", other: true},

		"spec.skills[].slug":                 {stored: "skill.slug", fixed: identity},
		"spec.skills[].inline":               {stored: "skill.inline", other: fieldSkill("Second body.")},
		"spec.skills[].path":                 {skip: "read into the body by LoadFile; the examples use it"},
		"spec.skills[].source":               {skip: "fetched by the server; the skill import tests"},
		"spec.skills[].ref":                  {skip: "not applied, the plan warns"},
		"spec.skills[].digest":               {skip: "not applied, the plan warns"},
		"spec.skills[].allow_unsafe_license": {skip: "a switch of the import, not stored"},

		"spec.agents[].slug":              {stored: "agent.slug", fixed: identity},
		"spec.agents[].name":              {stored: "agent.name", other: "Second name"},
		"spec.agents[].description":       {stored: "agent.description", other: "Second description."},
		"spec.agents[].role_title":        {stored: "agent.role_title", other: "Second title"},
		"spec.agents[].agent_role":        {stored: "agent.agent_role", other: "AGENT"},
		"spec.agents[].lead_mode":         {stored: "agent.lead_mode", other: "passive"},
		"spec.agents[].cli_adapter":       {stored: "agent.cli_adapter", other: "GEMINI_CLI"},
		"spec.agents[].llm.provider":      {stored: "agent.llm_provider", other: "GOOGLE"},
		"spec.agents[].llm.model":         {stored: "agent.llm_model", other: "gemini-2.5-pro"},
		"spec.agents[].tool_profile":      {stored: "agent.tool_profile", other: "MINIMAL"},
		"spec.agents[].timeout_seconds":   {stored: "agent.timeout_seconds", other: 1200},
		"spec.agents[].memory_enabled":    {stored: "agent.memory_enabled", other: false},
		"spec.agents[].prompt":            {stored: "agent.system_prompt", other: "Second prompt."},
		"spec.agents[].prompt_file":       {skip: "read into the prompt by LoadFile; the examples use it"},
		"spec.agents[].suggested_prompts": {stored: "agent.suggested_prompts", other: "Second question"},
		"spec.agents[].ask_forms":         {skip: "TestApply… of internal/manifest/agent_ask_forms_test.go"},
		"spec.agents[].skills":            {stored: "agent.skills", fixed: "a binding of its own in the plan; internal/manifest plan tests"},
		"spec.agents[].env_refs":          {stored: "agent.env_refs", fixed: "a binding of its own in the plan; internal/manifest plan tests"},
		"spec.agents[].composio_toolkits": {skip: "needs a connected account; internal/manifest/notify_plan_test.go"},

		"spec.services[].name":                  {stored: "service.name", fixed: identity},
		"spec.services[].image":                 {stored: "service.image", other: "alpine:3.21"},
		"spec.services[].command":               {stored: "service.command", fixed: "private: applying such a crew again is refused; TestManifestFields_PrivateServices"},
		"spec.services[].env":                   {stored: "service.env", fixed: "private: applying such a crew again is refused; TestManifestFields_PrivateServices"},
		"spec.services[].env_refs":              {stored: "service.env_refs", other: []any{"SECOND_TOKEN"}},
		"spec.services[].ports":                 {stored: "service.ports", other: []any{"6380"}},
		"spec.services[].volumes":               {stored: "service.volumes", other: []any{map[string]any{"name": "data", "mount": "/other"}}},
		"spec.services[].healthcheck":           {stored: "service.healthcheck", fixed: "private: applying such a crew again is refused; TestManifestFields_PrivateServices"},
		"spec.services[].quota_enforced":        {skip: "internal/manifest/plan_quota_generation_test.go"},
		"spec.services[].auto_credentials":      {skip: "internal/manifest/auto_managed_test.go"},
		"spec.services[].allow_unauthenticated": {skip: "a switch of the client-side check"},

		"spec.files": {skip: "internal/manifest/crew_files_test.go"},
	}
}

const bundledCrewYAML = `
apiVersion: crewship/v1
kind: Crew
metadata:
  name: Field crew
  slug: field-crew
  description: Every field of the format.
  icon: git-pull-request
  color: blue
spec:
  mise:
    tools: {jq: "1.7"}
    raw: {env: {MISE_A: "1"}}
  allow_codex_outer_sandbox: false
  devcontainer:
    image: HOST/library/base:1
    features: {"ghcr.io/devcontainers/features/node:1": {version: "20"}}
    env: {FIELD_ENV: "1"}
    raw: {postCreateCommand: echo one}
    memory_mb: 2048
    cpus: 2
    ttl_hours: 5
    network_mode: restricted
    allowed_domains: [example.com]
    allow_private_endpoints: true
  credentials:
    - {env: FIRST_TOKEN, provider: GITHUB, type: CLI_TOKEN, label: First, description: The first token.}
    - {env: SECOND_TOKEN, provider: NONE, type: GENERIC_SECRET}
  mcp_servers:
    - {name: field-stdio, display_name: Field, transport: stdio, command: npx, args: [-y, one], icon: github,
       enabled: false, endpoint: "https://mcp.example.com/one", env_mapping: {SERVER_TOKEN: FIRST_TOKEN}}
  skills:
    - slug: field-skill
      inline: ""
  agents:
    - slug: field-agent
      name: Field agent
      description: First description.
      role_title: First title
      agent_role: LEAD
      lead_mode: active
      cli_adapter: CLAUDE_CODE
      llm: {provider: ANTHROPIC, model: claude-haiku-4-5}
      tool_profile: CODING
      timeout_seconds: 900
      memory_enabled: true
      prompt: First prompt.
      suggested_prompts: First question
      skills: [field-skill]
      env_refs: [FIRST_TOKEN]
  services:
    - name: helper
      image: alpine:3.20
      env_refs: [FIRST_TOKEN]
      ports: ["6379"]
      volumes: [{name: data, mount: /data}]
`

func standaloneCrewRules(host string) map[string]fieldRule {
	rules := map[string]fieldRule{
		"spec.runtime_image":       {stored: "crew.runtime_image", other: fieldImage(host, "other:1")},
		"spec.devcontainer.image":  {skip: "the older place of runtime_image"},
		"spec.devcontainer.raw":    {stored: "crew.devcontainer", other: map[string]any{"remoteEnv": map[string]any{"RAW": "2"}}},
		"spec.devcontainer.cpus":   {stored: "crew.container_cpus", other: 3.0},
		"spec.devcontainer.mise":   {skip: "the older spelling of spec.mise; the two cannot be combined"},
		"spec.description":         {stored: "crew.description", fixed: otherPlace},
		"spec.icon":                {stored: "crew.icon", other: "code"},
		"spec.color":               {stored: "crew.color", other: "green"},
		"spec.services[].env_refs": {stored: "service.env_refs", fixed: "the document declares one credential"},
		// Ruled here so that they are compared as a whole, as in the bundled format.
		"spec.mise.lock":              {skip: "the lock tests of internal/manifest/kinds and internal/devcontainer"},
		"spec.services[].volumes":     {stored: "service.volumes", other: []any{map[string]any{"name": "data", "mount": "/other"}}},
		"spec.services[].healthcheck": bundledCrewRules(host)["spec.services[].healthcheck"],
		"spec.files":                  {skip: "internal/manifest/kinds/crew_test.go"},
		"spec.devcontainer.post_create_command": {stored: "crew.devcontainer.postCreateCommand",
			other: "echo two"},
	}
	bundled := bundledCrewRules(host)
	for path := range yamlFields(reflect.TypeFor[kinds.CrewDocument](), rules) {
		if _, own := rules[path]; !own {
			if rule, shared := bundled[path]; shared {
				rules[path] = rule
			}
		}
	}
	return rules
}

var standaloneAgentRules = map[string]fieldRule{
	"metadata.name":        {stored: "agent.name", other: "Second solo"},
	"metadata.slug":        {stored: "agent.slug", fixed: identity},
	"metadata.description": {stored: "agent.description", other: "Second description."},
	"metadata.labels":      {skip: descriptive},
	"spec.crew_slug":       {stored: "agent.crew_slug", fixed: "the agent is planned in the crew it names; internal/manifest/kinds/agent_test.go"},
	"spec.role_title":      {stored: "agent.role_title", other: "Second title"},
	"spec.agent_role":      {stored: "agent.agent_role", other: "AGENT"},
	"spec.cli_adapter":     {stored: "agent.cli_adapter", other: "GEMINI_CLI"},
	"spec.llm.provider":    {stored: "agent.llm_provider", other: "GOOGLE"},
	"spec.llm.model":       {stored: "agent.llm_model", other: "gemini-2.5-pro"},
	"spec.tool_profile":    {stored: "agent.tool_profile", other: "MINIMAL"},
	"spec.timeout_seconds": {stored: "agent.timeout_seconds", other: 1200},
	"spec.memory_enabled":  {stored: "agent.memory_enabled", other: false},
	"spec.prompt":          {stored: "agent.system_prompt", other: "Second prompt."},
	"spec.prompt_file":     {skip: "read into the prompt by LoadFile"},
	"spec.skills":          {skip: "always bound again; internal/manifest/kinds/agent_test.go"},
	"spec.env_refs":        {skip: "always bound again; internal/manifest/kinds/agent_test.go"},
}

var routineRules = map[string]fieldRule{
	"metadata.name":                   {stored: "routine.name", other: "Second routine"},
	"metadata.slug":                   {stored: "routine.slug", fixed: identity},
	"metadata.description":            {skip: "used when spec.description is empty; internal/manifest/kinds"},
	"metadata.labels":                 {skip: "only `crew` has a meaning; it is the author crew"},
	"spec.dsl_version":                {stored: "routine.definition.dsl_version", fixed: "the server knows one version"},
	"spec.description":                {stored: "routine.description", other: "Second description."},
	"spec.inputs":                     {stored: "routine.definition.inputs", other: []any{map[string]any{"name": "other", "type": "string"}}},
	"spec.steps":                      {stored: "routine.definition.steps", other: []any{map[string]any{"id": "one", "type": "agent_run", "agent_slug": "solo-agent", "prompt": "Second."}}},
	"spec.credentials_required":       {stored: "routine.definition.credentials_required", other: []any{map[string]any{"type": "API_KEY", "scope": "any"}}},
	"spec.estimated_cost_usd":         {stored: "routine.definition.estimated_cost_usd", other: 0.02},
	"spec.estimated_duration_seconds": {stored: "routine.definition.estimated_duration_seconds", other: 20},
	"spec.max_cost_usd":               {stored: "routine.definition.max_cost_usd", other: 0.6},
	"spec.egress_targets":             {stored: "routine.definition.egress_targets", other: []any{"example.org"}},
	"spec.slash.enabled":              {stored: "routine.definition.slash.enabled", fixed: "false is stored by leaving the key out"},
	"spec.slash.label":                {stored: "routine.definition.slash.label", other: "Second label"},
	"spec.slash.label_cs":             {stored: "routine.definition.slash.label_cs", other: "Druhý popis"},
	"spec.slash.icon":                 {stored: "routine.definition.slash.icon", other: "mail"},
	"spec.*":                          {skip: "sent as written; routine_warnings.go names a key the DSL does not know"},
	"spec.schedules[].name":           {stored: "schedule.name", fixed: identity},
	"spec.schedules[].cron":           {stored: "schedule.cron_expr", other: "5 * * * *"},
	"spec.schedules[].timezone":       {stored: "schedule.timezone", other: "UTC"},
	"spec.schedules[].enabled":        {stored: "schedule.enabled", other: true},
	"spec.schedules[].inputs":         {stored: "schedule.inputs", other: map[string]any{"topic": "two"}},
	"spec.webhook.enabled":            {stored: "webhook.enabled", fixed: "false deletes the webhook; TestRoutineCov_Plan_WebhookDelete"},
	"spec.webhook.require_token":      {skip: "the server always issues a token; the plan warns about false"},
	"spec.webhook.token_env_ref":      {skip: "the server issues its own token; the plan warns"},
}

const standaloneCrewYAML = `
apiVersion: crewship/v1
kind: Crew
metadata: {name: Solo, slug: solo, description: A standalone crew.}
spec:
  icon: git-pull-request
  color: blue
  runtime_image: HOST/library/base:1
  mise:
    tools: {jq: "1.7"}
    raw: {env: {MISE_A: "1"}}
  allow_codex_outer_sandbox: false
  devcontainer:
    features: {"ghcr.io/devcontainers/features/node:1": {version: "20"}}
    env: {FIELD_ENV: "1"}
    raw: {remoteEnv: {RAW: "1"}}
    post_create_command: echo one
    memory_mb: 2048
    cpus: 2
    network_mode: restricted
    allowed_domains: [example.com]
    allow_private_endpoints: true
  services:
    - name: helper
      image: alpine:3.20
      env_refs: [FIRST_TOKEN]
      ports: ["6379"]
      volumes: [{name: data, mount: /data}]
`

const standaloneAgentYAML = `
apiVersion: crewship/v1
kind: Agent
metadata: {name: Solo agent, slug: solo-agent, description: First description.}
spec:
  crew_slug: solo
  role_title: First title
  agent_role: LEAD
  cli_adapter: CLAUDE_CODE
  llm: {provider: ANTHROPIC, model: claude-haiku-4-5}
  tool_profile: CODING
  timeout_seconds: 900
  memory_enabled: true
  prompt: First prompt.
`

const routineYAML = `
apiVersion: crewship/v1
kind: Routine
metadata: {name: Field routine, slug: field-routine, labels: {crew: solo}}
spec:
  dsl_version: "1.0"
  description: First description.
  inputs: [{name: topic, type: string}]
  steps: [{id: one, type: agent_run, agent_slug: solo-agent, prompt: First.}]
  credentials_required: [{type: GENERIC_SECRET, scope: any}]
  estimated_cost_usd: 0.01
  estimated_duration_seconds: 10
  max_cost_usd: 0.5
  egress_targets: [example.com]
  slash: {enabled: true, label: First label, label_cs: První popis, icon: zap}
  schedules: [{name: Hourly, cron: "0 * * * *", timezone: Europe/Prague, enabled: false, inputs: {topic: one}}]
  webhook: {enabled: true}
`

// Settings that make a service private: they can be written once and are never
// returned, so they are compared after the first apply only.
var privateServiceFields = []string{"spec.services[].command", "spec.services[].env", "spec.services[].healthcheck"}

func TestManifestFields_PrivateServices(t *testing.T) {
	for name, text := range map[string]string{"bundled": bundledCrewYAML, "standalone": standaloneCrewYAML} {
		t.Run(name, func(t *testing.T) {
			s := newManifestServer(t)
			doc := s.parse(text)
			setPath(doc, "spec.services[].command", []any{"sleep", "1"})
			setPath(doc, "spec.services[].env", map[string]any{"SERVICE_ENV": "1"})
			setPath(doc, "spec.services[].healthcheck", map[string]any{
				"test": []any{"CMD", "true"}, "interval": "5s", "timeout": "3s", "retries": 2, "start_period": "1s"})
			rules := standaloneCrewRules(s.registry)
			if name == "bundled" {
				setPath(doc, "spec.skills[].inline", fieldSkill("First body."))
				rules = bundledCrewRules(s.registry)
			}
			s.apply(t, s.bundle(t, doc))
			s.compare(t, doc, rules)
		})
	}
}

// The server refuses a MANAGER who changes an MCP server; the plan has to know
// that from the role the API reports, before anything is written. The MANAGER here
// manages the crew. One who does not is not shown its configuration, and the plan
// stops at that.
func TestManifestApply_ManagerCannotChangeMCPServer(t *testing.T) {
	for name, tc := range map[string]struct {
		managesCrew bool
		want        string
	}{
		"manages the crew":         {true, "OWNER or ADMIN role; yours is MANAGER"},
		"does not manage the crew": {false, "the crew's current value is shown only to an owner, an admin or a manager of this crew"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newManifestServer(t)
			doc := s.parse(bundledCrewYAML)
			setPath(doc, "spec.skills[].inline", fieldSkill("First body."))
			s.apply(t, s.bundle(t, doc))
			mustExec(t, s.db, `INSERT INTO users (id, email) VALUES ('field-owner', 'field-owner@example.com')`)
			mustExec(t, s.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m2', ?, 'field-owner', 'OWNER')`, manifestFieldsWorkspace)
			mustExec(t, s.db, `UPDATE workspace_members SET role = 'MANAGER' WHERE id = 'm1'`)
			if tc.managesCrew {
				mustExec(t, s.db, `INSERT INTO access_grants (id, member_id, resource_kind, crew_id, operation, created_by, created_at) SELECT 'field-grant', 'm1', 'crew', id, 'manage', 'field-owner', '2026-12-01T00:00:00Z' FROM crews`)
			}
			setPath(doc, "spec.mcp_servers[].command", "other")
			setPath(doc, "metadata.description", "Must not be stored.")
			res, err := manifest.Apply(context.Background(), manifest.NewClientFromCLI(s.client), s.bundle(t, doc), s.options())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("apply = %+v, %v", res, err)
			}
			var description, command string
			if err := s.db.QueryRow(`SELECT description FROM crews`).Scan(&description); err != nil || description == "Must not be stored." {
				t.Errorf("the refused apply wrote the crew: %q, %v", description, err)
			}
			if err := s.db.QueryRow(`SELECT command FROM crew_mcp_servers`).Scan(&command); err != nil || command == "other" {
				t.Errorf("the refused apply wrote the server: %q, %v", command, err)
			}
		})
	}
}

// The plan refuses a MANAGER exactly where the server would.
func TestManifestApply_ManagerIntegrationScope(t *testing.T) {
	const integration = `
apiVersion: crewship/v1
kind: Integration
metadata: {name: NAME, slug: NAME}
spec: {SCOPE, transport: stdio, command: server}
`
	s := newManifestServer(t)
	mustExec(t, s.db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('cscopecrew000000000000001', ?, 'Solo', 'solo')`, manifestFieldsWorkspace)
	mustExec(t, s.db, `UPDATE workspace_members SET role = 'MANAGER'`)
	for scope, tc := range map[string]struct {
		spec, path string
		status     int
	}{
		"crew":      {"scope: crew, crew_slug: solo", "/api/v1/crews/cscopecrew000000000000001/integrations", http.StatusCreated},
		"workspace": {"scope: workspace", "/api/v1/integrations", http.StatusForbidden},
	} {
		doc := s.parse(strings.NewReplacer("NAME", "by-plan", "SCOPE", tc.spec).Replace(integration))
		_, err := manifest.Apply(context.Background(), manifest.NewClientFromCLI(s.client), s.bundle(t, doc), s.options())
		allowed := tc.status == http.StatusCreated
		if (err == nil) != allowed || err != nil && !strings.Contains(err.Error(), "nothing was applied") {
			t.Errorf("%s: apply = %v", scope, err)
		}
		resp, err := s.client.Post(tc.path, map[string]any{"name": "by-hand", "transport": "stdio", "command": "server"})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("%s: the server answers %d, want %d", scope, resp.StatusCode, tc.status)
		}
	}
}

func fieldSkill(body string) string {
	return "---\nname: field-skill\ndescription: A skill of the field test.\nlicense: MIT\n---\n" + body + "\n"
}

func TestManifestFields_BundledCrew(t *testing.T) {
	s := newManifestServer(t)
	doc := s.parse(bundledCrewYAML)
	setPath(doc, "spec.skills[].inline", fieldSkill("First body."))
	s.exercise(t, []manifestDoc{{doc, bundledCrewRules(s.registry), reflect.TypeFor[manifest.Document]()}},
		// The metadata fields above; a crew inside a Workspace uses these.
		append([]string{"spec.slug", "spec.name", "spec.description", "spec.icon", "spec.color"}, privateServiceFields...)...)
}

func TestManifestFields_StandaloneKinds(t *testing.T) {
	s := newManifestServer(t)
	s.exercise(t, []manifestDoc{
		{s.parse(standaloneCrewYAML), standaloneCrewRules(s.registry), reflect.TypeFor[kinds.CrewDocument]()},
		{s.parse(standaloneAgentYAML), standaloneAgentRules, reflect.TypeFor[kinds.AgentDocument]()},
		{s.parse(routineYAML), routineRules, reflect.TypeFor[kinds.RoutineDocument]()},
	}, append([]string{"spec.description"}, privateServiceFields...)...)
}

// TestManifestFields_Examples applies the crews, agents and routines of every
// shipped example and compares what they declare with what the server holds.
func TestManifestFields_Examples(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "examples", "manifests", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no examples: %v", err)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			s := newManifestServer(t)
			full, err := manifest.LoadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			b := &manifest.Bundle{SourcePath: full.SourcePath, Documents: full.Documents, Workspaces: full.Workspaces,
				Crews: full.Crews, Agents: full.Agents, Routines: full.Routines}
			for i := range b.Documents {
				s.prepareExample(b.Documents[i].Spec)
			}
			for i := range b.Workspaces {
				for j := range b.Workspaces[i].Spec.Crews {
					s.prepareExample(&b.Workspaces[i].Spec.Crews[j])
				}
			}
			s.apply(t, b)

			rules := bundledCrewRules(s.registry)
			checked := 0
			for i := range b.Documents {
				checked += s.compare(t, generic(t, b.Documents[i]), rules)
			}
			for _, ws := range b.Workspaces {
				checked += s.compare(t, map[string]any{"spec": map[string]any{
					"credentials": generic(t, ws.Spec)["credentials"], "skills": generic(t, ws.Spec)["skills"]}}, rules)
				for _, crew := range ws.Spec.Crews {
					checked += s.compare(t, map[string]any{"spec": generic(t, crew)}, rules)
				}
			}
			for _, routine := range b.Routines {
				checked += s.compare(t, generic(t, routine), routineRules)
			}
			if checked == 0 {
				t.Fatal("nothing was compared")
			}
			if strings.HasPrefix(filepath.Base(file), "python-with-services") {
				// Documented: a bundle cannot apply private services again.
				_, err := manifest.BuildPlan(context.Background(), manifest.NewClientFromCLI(s.client), b, s.options())
				if err == nil || !strings.Contains(err.Error(), "service configuration is private") {
					t.Errorf("second plan: %v", err)
				}
				return
			}
			s.wantUnchanged(t, b)
		})
	}
}

// --- the server ---

const manifestFieldsWorkspace = "cmanifestfields0000000001"

type manifestServer struct {
	db       *sql.DB
	client   *cli.Client
	url      string
	registry string
}

func newManifestServer(t *testing.T, opts ...RouterOption) *manifestServer {
	t.Helper()
	setTestEncryptionKey(t)
	db := setupTestDB(t)
	// The CLI client takes an id of this shape as it is; anything else is a slug.
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?, 'Fields', 'fields')`, manifestFieldsWorkspace)
	mustExec(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m1', ?, ?, 'OWNER')`,
		manifestFieldsWorkspace, seedTestUser(t, db))
	token := mintTokenFor(t, db, "test-user-id", "manifestfields000000000000")
	router, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", slog.New(slog.DiscardHandler), opts...)
	if err != nil {
		t.Fatal(err)
	}
	router.PipelinesHandler.SetScheduleStore(pipeline.NewScheduleStore(db))
	router.PipelinesHandler.SetWebhookStore(pipeline.NewWebhookStore(db))
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	// A registry that asks for a login: the image check accepts it without a
	// network lookup.
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(registry.Close)
	return &manifestServer{
		db:       db,
		client:   cli.NewClient(server.URL, token, manifestFieldsWorkspace),
		url:      server.URL,
		registry: strings.TrimPrefix(registry.URL, "http://"),
	}
}

func (s *manifestServer) bundle(t *testing.T, docs ...map[string]any) *manifest.Bundle {
	t.Helper()
	var text strings.Builder
	for _, doc := range docs {
		raw, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		text.WriteString("---\n")
		text.Write(raw)
	}
	b, err := manifest.Load([]byte(text.String()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return b
}

func (s *manifestServer) parse(text string) map[string]any {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(strings.ReplaceAll(text, "HOST", s.registry)), &doc); err != nil {
		panic(err)
	}
	return doc
}

// prepareExample points the images at the test registry and leaves out crew
// files, which need a running container.
func (s *manifestServer) prepareExample(spec *manifest.CrewSpec) {
	spec.Files = nil
	if spec.Devcontainer != nil && spec.Devcontainer.Image != "" {
		spec.Devcontainer.Image = s.registry + "/" + spec.Devcontainer.Image
	}
}

func (s *manifestServer) options() manifest.Options {
	return manifest.Options{Mode: manifest.ApplyUpsert, Yes: true, SkipTestGate: true, SkipGovernanceGate: true}
}

func (s *manifestServer) apply(t *testing.T, b *manifest.Bundle) *manifest.Plan {
	t.Helper()
	res, err := manifest.Apply(context.Background(), manifest.NewClientFromCLI(s.client), b, s.options())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if res.LastError != nil {
		t.Fatalf("apply %s: %v", res.FailedItem, res.LastError)
	}
	return res.Plan
}

func (s *manifestServer) wantUnchanged(t *testing.T, b *manifest.Bundle) {
	t.Helper()
	plan, err := manifest.BuildPlan(context.Background(), manifest.NewClientFromCLI(s.client), b, s.options())
	if err != nil {
		t.Fatalf("plan again: %v", err)
	}
	for _, item := range plan.Items {
		// Services are listed as "create" on every plan; they travel in the crew row.
		if item.Action != manifest.ActionUnchanged && item.Kind != "service" {
			t.Errorf("a second apply still plans %s", item.Line())
		}
	}
}

func (s *manifestServer) get(t *testing.T, path string) any {
	t.Helper()
	resp, err := s.client.Get(path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, resp.StatusCode, raw)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return out
}

// find returns the row of a list endpoint whose key has the given value.
func (s *manifestServer) find(t *testing.T, path, key, value string) map[string]any {
	t.Helper()
	list := s.get(t, path)
	if wrapped, ok := list.(map[string]any); ok {
		for _, v := range wrapped {
			if rows, ok := v.([]any); ok {
				list = rows
			}
		}
	}
	rows, _ := list.([]any)
	for _, row := range rows {
		if m, ok := row.(map[string]any); ok && m[key] == value {
			return m
		}
	}
	t.Fatalf("GET %s: no row with %s=%q", path, key, value)
	return nil
}

func decodeField(row map[string]any, from, to string) {
	text, _ := row[from].(string)
	if text == "" {
		return
	}
	var v any
	if err := json.Unmarshal([]byte(text), &v); err == nil {
		row[to] = v
	}
}

// object reads one stored object back in the manifest's own terms.
func (s *manifestServer) object(t *testing.T, kind, crew, id string) map[string]any {
	t.Helper()
	const workspace = "/api/v1/workspaces/" + manifestFieldsWorkspace
	crewRow := func() map[string]any {
		row := s.find(t, "/api/v1/crews", "slug", crew)
		decodeField(row, "devcontainer_config", "devcontainer")
		decodeField(row, "mise_config", "mise")
		// Read from the database: the API withholds private service settings.
		var sealed sql.NullString
		if err := s.db.QueryRow(`SELECT services_json FROM crews WHERE slug = ?`, crew).Scan(&sealed); err != nil {
			t.Fatal(err)
		}
		plain, err := serviceconfig.Open(sealed.String)
		if err != nil {
			t.Fatal(err)
		}
		row["services_json"] = plain
		decodeField(row, "services_json", "services")
		return row
	}
	switch kind {
	case "crew":
		return crewRow()
	case "service":
		services, _ := crewRow()["services"].([]any)
		for _, service := range services {
			if m, ok := service.(map[string]any); ok && m["name"] == id {
				return m
			}
		}
		t.Fatalf("crew %s has no service %q", crew, id)
	case "credential":
		return s.find(t, "/api/v1/credentials", "name", id)
	case "mcp":
		row := s.find(t, "/api/v1/crews/"+crewRow()["id"].(string)+"/integrations", "name", id)
		decodeField(row, "args_json", "args")
		decodeField(row, "env_json", "env")
		if env, ok := row["env"].(map[string]any); ok {
			for name, value := range env {
				// Only ${NAME} is resolved to a credential when the server starts.
				ref, ok := strings.CutPrefix(fmt.Sprint(value), "${")
				ref, closed := strings.CutSuffix(ref, "}")
				if !ok || !closed {
					t.Errorf("mcp %s: env %s=%v is not a credential reference", id, name, value)
				}
				env[name] = ref
			}
		}
		return row
	case "skill":
		row := s.find(t, "/api/v1/skills", "slug", id)
		full := s.get(t, "/api/v1/skills/"+row["id"].(string)).(map[string]any)
		// The front matter is stored in columns of its own.
		full["inline"] = fmt.Sprintf("---\nname: %v\ndescription: %v\nlicense: %v\n---\n%v",
			full["name"], full["description"], full["license"], full["content"])
		return full
	case "agent":
		row := s.find(t, "/api/v1/agents", "slug", id)
		row["crew_slug"] = s.find(t, "/api/v1/crews", "id", row["crew_id"].(string))["slug"]
		agent := "/api/v1/agents/" + row["id"].(string)
		var skills, refs []any
		for _, b := range s.get(t, agent+"/skills").([]any) {
			skills = append(skills, b.(map[string]any)["skill"].(map[string]any)["slug"])
		}
		for _, b := range s.get(t, agent+"/credentials").([]any) {
			refs = append(refs, b.(map[string]any)["env_var_name"])
		}
		row["skills"], row["env_refs"] = skills, refs
		return row
	case "routine":
		return s.get(t, workspace+"/pipelines/"+id).(map[string]any)
	case "schedule":
		return s.find(t, workspace+"/pipeline-schedules", "name", id)
	case "webhook":
		return s.find(t, workspace+"/pipeline-webhooks", "target_pipeline_slug", id)
	}
	t.Fatalf("unknown object %q", kind)
	return nil
}

// --- comparing ---

type manifestDoc struct {
	doc   map[string]any
	rules map[string]fieldRule
	typ   reflect.Type
}

// exercise checks that the rules name every field of the types, applies the
// documents, compares every field, and then changes the fields one by one:
// each change has to be planned as an update, stored, and settled.
// alternates are other places for a field the document already sets.
func (s *manifestServer) exercise(t *testing.T, docs []manifestDoc, alternates ...string) {
	t.Helper()
	bundle := func() *manifest.Bundle {
		all := make([]map[string]any, len(docs))
		for i, d := range docs {
			all[i] = d.doc
		}
		return s.bundle(t, all...)
	}
	compareAll := func() {
		for _, d := range docs {
			s.compare(t, d.doc, d.rules)
		}
	}
	for _, d := range docs {
		fields := yamlFields(d.typ, d.rules)
		for path := range fields {
			rule, known := d.rules[path]
			if !known {
				t.Errorf("%s: new manifest field %s: store it and add it here, or say why it is not stored", d.typ, path)
				continue
			}
			if rule.stored != "" && rule.other == nil && rule.fixed == "" {
				t.Errorf("%s: give %s a second value, or say why it has none", d.typ, path)
			}
			if rule.skip == "" && !slices.Contains(alternates, path) && len(valuesAt(d.doc, path)) == 0 {
				t.Errorf("%s: the test document does not set %s", d.typ, path)
			}
		}
		for path := range d.rules {
			if !fields[path] {
				t.Errorf("%s: %s is no longer a manifest field", d.typ, path)
			}
		}
	}
	if t.Failed() {
		return
	}
	// Step by step: a standalone agent finds its crew on the server while planning.
	var declared []map[string]any
	for _, d := range docs {
		declared = append(declared, d.doc)
		s.apply(t, s.bundle(t, declared...))
	}
	compareAll()
	s.wantUnchanged(t, bundle())
	if t.Failed() {
		return
	}
	for _, d := range docs {
		paths := make([]string, 0, len(d.rules))
		for path, rule := range d.rules {
			if rule.other != nil {
				paths = append(paths, path)
			}
		}
		slices.Sort(paths)
		for _, path := range paths {
			t.Run(fmt.Sprintf("%v/%s", d.doc["kind"], path), func(t *testing.T) {
				setPath(d.doc, path, d.rules[path].other)
				plan := s.apply(t, bundle())
				if _, updated, _, _ := plan.Summary(); updated == 0 {
					t.Errorf("changing %s is not planned as an update:\n%s", path, plan.Render())
				}
				s.compare(t, d.doc, d.rules)
				s.wantUnchanged(t, bundle())
			})
		}
	}
}

// compare checks every declared field that a rule says is stored and returns
// how many it checked.
func (s *manifestServer) compare(t *testing.T, doc map[string]any, rules map[string]fieldRule) int {
	t.Helper()
	crew, _ := firstOf(doc, "spec.slug", "metadata.slug").(string)
	cache := map[string]map[string]any{}
	checked := 0
	for path, rule := range rules {
		if rule.stored == "" {
			continue
		}
		kind, key, _ := strings.Cut(rule.stored, ".")
		for _, declared := range valuesAt(doc, path) {
			id := declared.id
			if id == "" {
				id = crew
			}
			row, ok := cache[kind+"/"+id]
			if !ok {
				row = s.object(t, kind, crew, id)
				cache[kind+"/"+id] = row
			}
			var stored any = row
			for _, part := range strings.Split(key, ".") {
				m, _ := stored.(map[string]any)
				stored = m[part]
			}
			checked++
			if text, ok := stored.(string); ok && kind == "skill" && key == "inline" {
				// The import trims blank lines around the body.
				stored = strings.Join(strings.Fields(text), " ")
				declared.value = strings.Join(strings.Fields(fmt.Sprint(declared.value)), " ")
			}
			same := holds
			if rule.exact {
				same = func(stored, declared any) bool { return reflect.DeepEqual(stored, declared) }
			}
			if !same(normal(stored), normal(declared.value)) {
				t.Errorf("%s of %q is %v in the manifest and %v on the server", path, id, declared.value, stored)
			}
		}
	}
	return checked
}

// holds reports whether the stored value holds the declared one. The server
// may add keys to an object, a list element or a list of names.
func holds(stored, declared any) bool {
	switch want := declared.(type) {
	case map[string]any:
		have, ok := stored.(map[string]any)
		if !ok {
			return len(want) == 0
		}
		for key, value := range want {
			if !holds(have[key], value) {
				return false
			}
		}
		return true
	case []any:
		have, _ := stored.([]any)
		for _, value := range want {
			if !slices.ContainsFunc(have, func(h any) bool { return holds(h, value) }) {
				return false
			}
		}
		return true
	case string:
		have, _ := stored.(string)
		return strings.TrimSpace(have) == strings.TrimSpace(want)
	default:
		return reflect.DeepEqual(stored, declared)
	}
}

func normal(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

func generic(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := yaml.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

type declaredValue struct {
	id    string // of the innermost list element
	value any
}

// valuesAt returns the values the document sets at a path; "[]" visits every
// element of a list.
func valuesAt(doc any, path string) []declaredValue {
	found := []declaredValue{{value: doc}}
	for _, part := range strings.Split(path, ".") {
		name, list := strings.CutSuffix(part, "[]")
		var next []declaredValue
		for _, f := range found {
			m, _ := f.value.(map[string]any)
			value, ok := m[name]
			if !ok || value == nil {
				continue
			}
			if !list {
				next = append(next, declaredValue{f.id, value})
				continue
			}
			elements, _ := value.([]any)
			for _, element := range elements {
				id, _ := firstOf(element, "slug", "name", "env").(string)
				next = append(next, declaredValue{id, element})
			}
		}
		found = next
	}
	return found
}

func firstOf(doc any, paths ...string) any {
	for _, path := range paths {
		if v := valuesAt(doc, path); len(v) > 0 {
			return v[0].value
		}
	}
	return nil
}

// setPath sets a value; "[]" means the first element.
func setPath(doc map[string]any, path string, value any) {
	parts := strings.Split(path, ".")
	for _, part := range parts[:len(parts)-1] {
		if name, list := strings.CutSuffix(part, "[]"); list {
			doc = doc[name].([]any)[0].(map[string]any)
		} else {
			doc = doc[part].(map[string]any)
		}
	}
	doc[parts[len(parts)-1]] = value
}

// yamlFields lists the YAML paths a document type accepts. A path that has a
// rule of its own is not descended into.
func yamlFields(typ reflect.Type, rules map[string]fieldRule) map[string]bool {
	out := map[string]bool{}
	var walk func(reflect.Type, string)
	walk = func(typ reflect.Type, prefix string) {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if _, ruled := rules[prefix]; ruled || typ.Kind() != reflect.Struct {
			if typ.Kind() == reflect.Slice && !ruled {
				elem := typ.Elem()
				if elem.Kind() == reflect.Struct {
					walk(elem, prefix+"[]")
					return
				}
			}
			out[prefix] = true
			return
		}
		for i := range typ.NumField() {
			field := typ.Field(i)
			name, options, _ := strings.Cut(field.Tag.Get("yaml"), ",")
			switch {
			case !field.IsExported() || name == "-":
			case options == "inline":
				out[prefix+".*"] = true
			case prefix == "" && (name == "apiVersion" || name == "kind"):
			case prefix == "":
				walk(field.Type, name)
			default:
				walk(field.Type, prefix+"."+name)
			}
		}
	}
	walk(typ, "")
	return out
}
