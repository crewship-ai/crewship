package manifest

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/askforms"
	"github.com/crewship-ai/crewship/internal/quota"
	skillspkg "github.com/crewship-ai/crewship/internal/skills"
)

// slugFormat mirrors api.validSlugFormat: lowercase letters, digits,
// hyphens, underscores. Enforced client-side so the user sees a
// useful error before a 400 from the server.
var slugFormat = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,49}$`)

// Validate runs every check that doesn't require network access.
// Returns a *ValidationError that bundles every failure into one
// message so the user can fix all of them in one pass instead of
// playing whack-a-mole.
//
// Categories of check, in order:
//  1. Schema shape (required fields, enum membership, slug format)
//  2. Cross-reference resolution (agent.skills points at a declared
//     skill; agent.env_refs points at a declared credential)
//  3. Authorial consistency (no duplicate slugs within a scope,
//     mcp_servers env_mapping values resolve to credentials)
func (b *Bundle) Validate() error {
	v := &validator{}
	for i := range b.Documents {
		v.checkCrewDoc(&b.Documents[i])
	}
	for i := range b.Workspaces {
		v.checkWorkspaceDoc(&b.Workspaces[i])
	}
	if len(v.errors) == 0 {
		return nil
	}
	return &ValidationError{Messages: v.errors}
}

// ValidationError aggregates problems found by Validate. Implements
// error so callers can `return err`, but exposes Messages for CLI
// rendering (one bullet per failure).
type ValidationError struct {
	Messages []string
}

func (e *ValidationError) Error() string {
	if len(e.Messages) == 1 {
		return e.Messages[0]
	}
	return fmt.Sprintf("%d validation errors:\n  - %s",
		len(e.Messages), strings.Join(e.Messages, "\n  - "))
}

type validator struct {
	errors []string
}

func (v *validator) errf(format string, args ...any) {
	v.errors = append(v.errors, fmt.Sprintf(format, args...))
}

func (v *validator) checkSlug(field, slug string) {
	if slug == "" {
		v.errf("%s: slug is required", field)
		return
	}
	if !slugFormat.MatchString(slug) {
		v.errf("%s: invalid slug %q (lowercase letters, digits, '-', '_'; max 50 chars; must start with letter or digit)", field, slug)
	}
}

func (v *validator) checkCrewDoc(doc *Document) {
	v.checkSlug("crew", doc.Metadata.Slug)
	if doc.Spec == nil {
		v.errf("crew %q: spec is required", doc.Metadata.Slug)
		return
	}
	v.checkCrewSpec(doc.Metadata, doc.Spec, nil, nil)
}

func (v *validator) checkWorkspaceDoc(doc *WorkspaceDocument) {
	v.checkSlug("workspace", doc.Metadata.Slug)
	wsCreds := indexCredentials(doc.Spec.Credentials)
	wsSkills := indexSkills(doc.Spec.Skills)

	v.checkCredentials("workspace "+doc.Metadata.Slug, doc.Spec.Credentials)
	v.checkSkills("workspace "+doc.Metadata.Slug, doc.Spec.Skills)

	// Channels grant access to agents, so the agent slugs have to be
	// collected before the crews are walked — a grant is checked against the
	// whole document, not against whichever crew happens to come first.
	agentSlugs := map[string]bool{}
	for i := range doc.Spec.Crews {
		for j := range doc.Spec.Crews[i].Agents {
			agentSlugs[doc.Spec.Crews[i].Agents[j].Slug] = true
		}
	}
	v.checkNotificationChannels("workspace "+doc.Metadata.Slug, doc.Spec.NotificationChannels, agentSlugs)
	for i := range doc.Spec.Crews {
		for j := range doc.Spec.Crews[i].Agents {
			a := &doc.Spec.Crews[i].Agents[j]
			v.checkComposioGrants(fmt.Sprintf("agent %q", a.Slug), a.ComposioToolkits)
		}
	}

	seen := map[string]bool{}
	for i := range doc.Spec.Crews {
		crew := &doc.Spec.Crews[i]
		slug := crew.EffectiveSlug(Metadata{Slug: crew.SlugOverride})
		if slug == "" {
			v.errf("workspace %q: crews[%d] needs a slug", doc.Metadata.Slug, i)
			continue
		}
		// Run the same slug-format check as the standalone-crew
		// path so malformed slugs (uppercase, dots, spaces) fail
		// at validate time with a clear message — not at apply
		// time deep inside the server's per-resource handler.
		if !slugFormat.MatchString(slug) {
			v.errf("workspace %q: crews[%d] invalid slug %q (lowercase letters, digits, '-', '_'; max 50 chars; must start with letter or digit)",
				doc.Metadata.Slug, i, slug)
			continue
		}
		if seen[slug] {
			v.errf("workspace %q: duplicate crew slug %q", doc.Metadata.Slug, slug)
			continue
		}
		seen[slug] = true
		v.checkCrewSpec(Metadata{Slug: slug, Name: crew.Name}, crew, wsCreds, wsSkills)
	}
}

// checkCrewSpec validates a single crew. wsCreds/wsSkills carry the
// workspace-scope declarations available for cross-reference; pass
// nil when validating a standalone Crew document. Cross-refs from
// agents look in the crew scope first, then fall back to workspace
// scope.
func (v *validator) checkCrewSpec(meta Metadata, spec *CrewSpec, wsCreds map[string]Credential, wsSkills map[string]Skill) {
	crewLabel := "crew " + meta.Slug

	v.checkCredentials(crewLabel, spec.Credentials)
	v.checkSkills(crewLabel, spec.Skills)
	v.checkMCPServers(crewLabel, spec.MCPServers, mergeCredIndex(wsCreds, spec.Credentials))
	v.checkServices(crewLabel, spec.Services, mergeCredIndex(wsCreds, spec.Credentials))
	v.checkAutoManagedCollisions(crewLabel, spec, mergeCredIndex(wsCreds, spec.Credentials))
	v.checkFiles(crewLabel, spec.Files)

	mise, err := spec.miseConfig()
	if err != nil {
		v.errf("%s: %v", crewLabel, err)
	}
	// Export writes agents: [] for an empty crew and deliberately omits
	// consent. Accept that explicit list even without other settings.
	if spec.Agents == nil && mise == "" && spec.AllowCodexOuterSandbox == nil {
		v.errf("%s: at least one agent is required unless you declare agents: [], mise or Codex consent", crewLabel)
	}

	skills := mergeSkillIndex(wsSkills, spec.Skills)

	seenAgent := map[string]bool{}
	leadSeen := false
	for i := range spec.Agents {
		a := &spec.Agents[i]
		label := fmt.Sprintf("%s agent %q", crewLabel, a.Slug)
		v.checkSlug(label, a.Slug)
		if a.Name == "" {
			v.errf("%s: name is required", label)
		}
		if seenAgent[a.Slug] {
			v.errf("%s: duplicate slug within crew", label)
		}
		seenAgent[a.Slug] = true

		if a.AgentRole != "" && !validAgentRole(a.AgentRole) {
			v.errf("%s: agent_role %q invalid (want AGENT or LEAD)", label, a.AgentRole)
		}
		if a.AgentRole == "LEAD" {
			if leadSeen {
				v.errf("%s crew has more than one LEAD", crewLabel)
			}
			leadSeen = true
		}
		if a.CLIAdapter != "" && !validCLIAdapter(a.CLIAdapter) {
			v.errf("%s: cli_adapter %q invalid", label, a.CLIAdapter)
		}
		if a.ToolProfile != "" && !validToolProfile(a.ToolProfile) {
			v.errf("%s: tool_profile %q invalid (want FULL, CODING, MINIMAL)", label, a.ToolProfile)
		}
		v.checkSuggestedPrompts(label, a.SuggestedPrompts)
		v.checkAskForms(label, a.AskForms)

		for _, sk := range a.Skills {
			if _, ok := skills[sk]; !ok {
				v.errf("%s references unknown skill %q", label, sk)
			}
		}
		// env_refs may name a credential this manifest does not declare
		// (one created by `crewship credential create`, which is how device
		// keys are kept out of Git). The offline validator cannot see the
		// server, so the planner checks existence instead — a dry-run still
		// fails on a name that exists nowhere. Only the shape is checked
		// here.
		for _, env := range a.EnvRefs {
			if strings.TrimSpace(env) == "" {
				v.errf("%s: env_refs contains an empty name", label)
			}
		}
	}
}

// checkAskForms mirrors the server-side askforms contract at the offline
// manifest boundary. Keeping this validation in the shared Go package means a
// form accepted by `crewship validate` cannot later be rejected by the PATCH.
func (v *validator) checkAskForms(label, raw string) {
	if raw == "" {
		return
	}
	if _, err := askforms.Parse(raw); err != nil {
		v.errf("%s: %v", label, err)
	}
}

// Caps on agents.suggested_prompts. Duplicated, not shared: the
// enforcing copy is normalizeSuggestedPrompts in
// internal/api/agents_suggested_prompts.go, which is unexported and
// lives behind the HTTP boundary the CLI talks to — the same reason
// validAgentRole restates the server's role enum rather than importing
// it. This copy exists so `crewship plan` and `crewship validate` name
// the offending prompt offline, before any request is sent; a manifest
// that slips past it still meets the server's 400.
//
// Keep the two numbers in step. If they ever drift, the server wins and
// the symptom is an apply that fails at the PATCH instead of at plan.
const (
	maxManifestSuggestedPrompts     = 8
	maxManifestSuggestedPromptRunes = 120
)

// checkSuggestedPrompts validates the newline-separated prompt list the
// same way the server normalises it: CRLF folded, lines trimmed, blank
// lines ignored (they are how people space out a textarea, not prompts),
// positions counted over the prompts a reader can SEE.
func (v *validator) checkSuggestedPrompts(label, raw string) {
	if raw == "" {
		return
	}
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	count := 0
	for _, line := range strings.Split(normalized, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		count++
		if n := utf8.RuneCountInString(line); n > maxManifestSuggestedPromptRunes {
			v.errf("%s: suggested_prompts entry %d exceeds %d characters (it has %d)",
				label, count, maxManifestSuggestedPromptRunes, n)
		}
	}
	if count > maxManifestSuggestedPrompts {
		v.errf("%s: suggested_prompts has %d entries (at most %d are allowed)",
			label, count, maxManifestSuggestedPrompts)
	}
}

func (v *validator) checkCredentials(scope string, creds []Credential) {
	seen := map[string]bool{}
	for i := range creds {
		c := &creds[i]
		if c.EnvVar == "" {
			v.errf("%s: credentials[%d] missing env", scope, i)
			continue
		}
		if seen[c.EnvVar] {
			v.errf("%s: duplicate credential env %q", scope, c.EnvVar)
		}
		seen[c.EnvVar] = true
		if c.Provider == "" {
			v.errf("%s credential %q: provider is required", scope, c.EnvVar)
		}
		if c.Type == "" {
			v.errf("%s credential %q: type is required", scope, c.EnvVar)
		}
	}
}

func (v *validator) checkSkills(scope string, skills []Skill) {
	seen := map[string]bool{}
	for i := range skills {
		s := &skills[i]
		if s.Slug == "" {
			v.errf("%s: skills[%d] missing slug", scope, i)
			continue
		}
		if seen[s.Slug] {
			v.errf("%s: duplicate skill slug %q", scope, s.Slug)
		}
		seen[s.Slug] = true

		// Source-count enforcement is also done in resolveLocalReferences,
		// but mirroring it here lets validate-only runs (e.g. CI in a
		// repo that doesn't have ./skills/ checked out) still surface
		// the misconfig instead of blowing up at resolve time.
		sources := 0
		if s.Path != "" {
			sources++
		}
		if s.Source != "" {
			sources++
		}
		if s.Inline != "" {
			sources++
		}
		if sources == 0 {
			v.errf("%s skill %q: must have one of path, source, or inline", scope, s.Slug)
		}
		if sources > 1 {
			v.errf("%s skill %q: only one of path, source, or inline may be set", scope, s.Slug)
		}
		// The body the import route will parse: inline, or a path the
		// loader already read. A source URL is fetched server-side and
		// cannot be checked offline.
		body := s.resolved
		if body == "" {
			body = s.Inline
		}
		if body != "" {
			if err := skillspkg.PreflightSKILLMD(body, s.AllowUnsafeLicense); err != nil {
				v.errf("%s skill %q: SKILL.md would be refused by the server: %v", scope, s.Slug, err)
			}
		}
	}
}

// serviceNameRe enforces a DNS-label-safe shape because the name
// becomes the bridge-network alias agents resolve. Allowing arbitrary
// characters would either produce un-resolvable hostnames or, worse,
// silently rewrite them in the runtime. RFC 1035: 1–63 chars,
// lowercase letters/digits/'-', must start with a letter and end
// with letter or digit. The single-char form ("r") is also valid.
var serviceNameRe = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// envVarNameRe is the POSIX env-var name shape (1+ chars, letter or
// underscore start, alnum or underscore after). Matches the same
// regex internal/manifest/kinds/connector.go uses for env-mapping
// validation — the duplication is acceptable because the kinds
// sub-package can't import its parent. If a future PR pulls this
// into a manifest/internal helper, both call sites can collapse.
var envVarNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// minAutoCredentialBytes is the floor for AutoCredential.Length.
// Below 16 bytes (128 bits) entropy is insufficient for the typical
// rotation cadence — keep the manifest authors honest. AutoCredential
// values default to 32 bytes when Length is 0, and the validator
// only fires for non-zero values that fall short.
const minAutoCredentialBytes = 16

// maxAutoCredentialBytes is the ceiling for AutoCredential.Length.
// The byte count is manifest-supplied and reaches make([]byte, n) in
// generateAutoCredentialValue, so without a ceiling a crew manifest
// is a remote allocation primitive — `length: 9999999999` asks the
// server for ~10 GB, per auto_credential, before anything is even
// persisted. 512 bytes (4096 bits, 1024 hex chars) is far past any
// real secret: the strongest thing anything here consumes is a
// 32-byte sidecar password, the repo's most generous documented
// example is 48, and the value travels literally through container
// env and argv, where multi-KB entries start hitting exec limits.
const maxAutoCredentialBytes = 512

func (v *validator) checkServices(scope string, services []Service, creds map[string]Credential) {
	seen := map[string]bool{}
	for i := range services {
		s := &services[i]
		if s.Name == "" {
			v.errf("%s: services[%d] missing name", scope, i)
			continue
		}
		if !serviceNameRe.MatchString(s.Name) {
			v.errf("%s service %q: name must be a DNS label (lowercase letters/digits/'-', start with letter, end with letter or digit)", scope, s.Name)
		}
		if seen[s.Name] {
			v.errf("%s: duplicate service name %q", scope, s.Name)
		}
		seen[s.Name] = true
		if s.Image == "" {
			v.errf("%s service %q: image is required", scope, s.Name)
		}
		for _, envRef := range s.EnvRefs {
			if _, ok := creds[envRef]; !ok {
				v.errf("%s service %q: env_refs[%s] references unknown credential", scope, s.Name, envRef)
			}
		}
		seenVol := map[string]bool{}
		for j, vol := range s.Volumes {
			if err := quota.ValidateVolume(s.QuotaEnforced, s.Name, vol.Name, vol.Mount, vol.Generation, vol.QuotaBytes); err != nil {
				v.errf("%s service %q: invalid volume quota policy", scope, s.Name)
			}
			if vol.Name == "" || vol.Mount == "" {
				v.errf("%s service %q: volumes[%d] needs both name and mount", scope, s.Name, j)
				continue
			}
			if seenVol[vol.Mount] {
				v.errf("%s service %q: duplicate mount %q", scope, s.Name, vol.Mount)
			}
			seenVol[vol.Mount] = true
			// Bind mounts (host paths) are intentionally rejected
			// — manifests are meant to be portable; a "/Users/foo"
			// path will break on every other machine. Named
			// volumes are the supported persistence model.
			if strings.HasPrefix(vol.Name, "/") || strings.HasPrefix(vol.Name, ".") {
				v.errf("%s service %q: volume %q looks like a bind mount; manifests only support named volumes for portability",
					scope, s.Name, vol.Name)
			}
		}
		if s.Healthcheck != nil && len(s.Healthcheck.Test) == 0 {
			v.errf("%s service %q: healthcheck declared without a test command", scope, s.Name)
		}
		v.checkAutoCredentials(scope, s, creds)
	}
}

// checkAutoCredentials validates the shape of an auto_credentials
// block on one service. The expand path generates values from these
// entries during plan, so a malformed entry now is the right place
// to refuse — we'd rather fail on `crewship apply --dry-run` than
// at sidecar startup when the value lands in a container env.
//
// Rules (each maps to one v.errf):
//
//   - Name must be a POSIX env-var (letter/_, then alnum/_). Embeds
//     in both the credential row's `name` column and the sidecar
//     container's env literal — anything else breaks one or both.
//   - Name must not collide with the crew's `credentials:` block.
//     Two declarations for the same env-var would race for the
//     row at apply time; the dispatch can't tell which the operator
//     intended. Forbid up front.
//   - InjectAsEnv, when set, must also be POSIX env-var shaped.
//     Same reasoning — it's the literal sidecar env key.
//   - Length, when positive, must be at least minAutoCredentialBytes.
//     Zero means "use the default" (handled by EffectiveLength), so
//     a 0 isn't a violation; sub-floor positives are.
//
// Cross-service collisions (two services both declaring the same
// auto_credential name) are caught at expand-time in
// expandAutoCredentialsInCrewSpec — leaving them out of the
// validator keeps the validation pass O(services) instead of
// O(services * names).
func (v *validator) checkAutoCredentials(scope string, s *Service, creds map[string]Credential) {
	if len(s.AutoCredentials) == 0 {
		return
	}
	seen := map[string]bool{}
	for i := range s.AutoCredentials {
		ac := &s.AutoCredentials[i]
		if ac.Name == "" {
			v.errf("%s service %q: auto_credentials[%d] missing name", scope, s.Name, i)
			continue
		}
		if !envVarNameRe.MatchString(ac.Name) {
			v.errf("%s service %q: auto_credential %q is not a valid env-var name (allowed: %s)",
				scope, s.Name, ac.Name, envVarNameRe.String())
		}
		if seen[ac.Name] {
			v.errf("%s service %q: duplicate auto_credential name %q within the service", scope, s.Name, ac.Name)
		}
		seen[ac.Name] = true
		if _, clash := creds[ac.Name]; clash {
			v.errf("%s service %q: auto_credential %q collides with the crew's credentials[] declaration; rename one to avoid ambiguity",
				scope, s.Name, ac.Name)
		}
		if ac.InjectAsEnv != "" && !envVarNameRe.MatchString(ac.InjectAsEnv) {
			v.errf("%s service %q: auto_credential %q inject_as_env %q is not a valid env-var name",
				scope, s.Name, ac.Name, ac.InjectAsEnv)
		}
		if ac.Length > 0 && ac.Length < minAutoCredentialBytes {
			v.errf("%s service %q: auto_credential %q length %d is below the %d-byte minimum",
				scope, s.Name, ac.Name, ac.Length, minAutoCredentialBytes)
		}
		if ac.Length > maxAutoCredentialBytes {
			v.errf("%s service %q: auto_credential %q length %d is above the %d-byte maximum",
				scope, s.Name, ac.Name, ac.Length, maxAutoCredentialBytes)
		}
	}
}

// checkAutoManagedCollisions rejects a manifest that declares, by hand, a
// credential the auto-managed path would generate for one of its own services
// (#1712).
//
// checkAutoCredentials above already refuses this for entries the operator
// WRITES OUT. The case that reached users is the one nobody writes: a
// `postgres:*` service earns a POSTGRES_PASSWORD auto-credential from the
// sidecar catalog with no auto_credentials block anywhere in the file. Declare
// POSTGRES_PASSWORD in credentials[] as well and the manifest validates
// cleanly, then fails part-way through apply — after the crew, its agents and
// the manual credential row exist — with "credential already exists with
// provider=NONE". The repo's own python-with-services example shipped in that
// state.
//
// It asks the expander what it WOULD create rather than re-deriving the
// catalog's answer. That matters: whether a name is generated depends on
// whether the operator has taken ownership of the auth channel (a pinned auth
// env, or a command carrying --requirepass), and a second copy of that rule
// here would be free to drift from the one apply actually runs — reporting a
// conflict that will not happen, or missing one that will. The probe runs on a
// deep copy because expansion's whole job is writing generated secrets into
// the spec.
//
// Expansion errors are dropped, not reported: they are the plan path's to
// raise (it produces the same error with the same words a moment later), and a
// manifest that cannot expand has no auto-credential names to collide with
// anyway.
func (v *validator) checkAutoManagedCollisions(scope string, spec *CrewSpec, creds map[string]Credential) {
	if spec == nil || len(spec.Services) == 0 || len(creds) == 0 {
		return
	}
	probe := deepCopyCrewSpec(spec)
	planned, err := expandAutoCredentialsInCrewSpec(&probe, "")
	if err != nil {
		return
	}
	for _, ac := range planned {
		if _, clash := creds[ac.Name]; !clash {
			continue
		}
		v.errf("%s service %q: %s is generated automatically for this service, but the manifest also "+
			"declares it in credentials[] — drop the declaration (and any env_refs to it; agents in the "+
			"crew are wired to the auto-managed credential for you), or rename one of the two",
			scope, ac.ProvisionedForService, ac.Name)
	}
}

func (v *validator) checkMCPServers(scope string, servers []MCPServer, creds map[string]Credential) {
	seen := map[string]bool{}
	for i := range servers {
		s := &servers[i]
		if s.Name == "" {
			v.errf("%s: mcp_servers[%d] missing name", scope, i)
			continue
		}
		if seen[s.Name] {
			v.errf("%s: duplicate mcp server name %q", scope, s.Name)
		}
		seen[s.Name] = true

		switch s.Transport {
		case "stdio":
			if s.Command == "" {
				v.errf("%s mcp %q: stdio transport requires command", scope, s.Name)
			}
		case "streamable-http", "http", "sse":
			if s.Endpoint == "" {
				v.errf("%s mcp %q: %s transport requires endpoint", scope, s.Name, s.Transport)
			}
		case "":
			v.errf("%s mcp %q: transport is required", scope, s.Name)
		default:
			v.errf("%s mcp %q: unknown transport %q", scope, s.Name, s.Transport)
		}

		for envName, credRef := range s.EnvMapping {
			if _, ok := creds[credRef]; !ok {
				v.errf("%s mcp %q: env_mapping[%s] -> %q references unknown credential", scope, s.Name, envName, credRef)
			}
		}
	}
}

func indexCredentials(creds []Credential) map[string]Credential {
	out := make(map[string]Credential, len(creds))
	for _, c := range creds {
		out[c.EnvVar] = c
	}
	return out
}

func indexSkills(skills []Skill) map[string]Skill {
	out := make(map[string]Skill, len(skills))
	for _, s := range skills {
		out[s.Slug] = s
	}
	return out
}

func mergeCredIndex(base map[string]Credential, override []Credential) map[string]Credential {
	out := make(map[string]Credential, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for _, c := range override {
		out[c.EnvVar] = c
	}
	return out
}

func mergeSkillIndex(base map[string]Skill, override []Skill) map[string]Skill {
	out := make(map[string]Skill, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for _, s := range override {
		out[s.Slug] = s
	}
	return out
}

func validAgentRole(r string) bool {
	// Mirror the server's closed set in internal/api/agents.go. OBSERVER
	// was an early design notion that never landed in the API; admitting
	// it here would let a manifest pass validate-time and then crash at
	// apply-time with a 400 from the server.
	switch r {
	case "AGENT", "LEAD":
		return true
	}
	return false
}

func validCLIAdapter(a string) bool {
	switch a {
	case "CLAUDE_CODE", "OPENCODE", "CODEX_CLI", "GEMINI_CLI", "CURSOR_CLI", "FACTORY_DROID":
		return true
	}
	return false
}

func validToolProfile(p string) bool {
	switch p {
	case "FULL", "CODING", "MINIMAL":
		return true
	}
	return false
}
