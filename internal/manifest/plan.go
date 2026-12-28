package manifest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/askforms"
	"github.com/crewship-ai/crewship/internal/credprovider"

	"github.com/crewship-ai/crewship/internal/manifest/internalapi"
	"github.com/crewship-ai/crewship/internal/serviceconfig"
	"github.com/crewship-ai/crewship/internal/skills"
	"github.com/crewship-ai/crewship/internal/skills/bundled"
)

// Action enumerates the per-resource operations a plan can describe.
type Action int

const (
	ActionCreate Action = iota
	ActionUpdate
	ActionUnchanged
	ActionDelete
)

func (a Action) String() string {
	switch a {
	case ActionCreate:
		return "+"
	case ActionUpdate:
		return "~"
	case ActionUnchanged:
		return "="
	case ActionDelete:
		return "-"
	}
	return "?"
}

// PlanItem is a single line in the plan output: one resource, one
// action, one human-readable description. PlanItems are populated by
// BuildPlan and consumed by Apply.
type PlanItem struct {
	consentPatch bool // Apply with crew creates, before dependent agent POSTs.
	needsManage  bool // The server allows it to an OWNER or ADMIN only.
	notCompared  bool // The caller's role cannot read all of it.
	Action       Action
	Kind         string // "crew", "agent", "skill", "credential", "mcp", "agent_skill", "agent_credential"
	Description  string // human label, e.g. "code-review/daniel"
	// Internal payload — used by Apply but not by the CLI's plan
	// rendering. Set by BuildPlan; opaque to the caller.
	exec func(ctx context.Context, c *Client, opts Options) error
}

// Plan is the ordered set of mutations a single apply run will
// perform. Order is significant: creates land before updates, which
// land before deletes, so a destructive sequence doesn't leave the
// workspace in a broken state if it fails partway through.
type Plan struct {
	Items []PlanItem
	// PendingCredentials carries credential env-var names that the
	// plan will leave as PENDING (no value supplied). The CLI prints
	// this list at the end so the user knows to fill values in.
	PendingCredentials []string
	// Skipped names things the manifest declared that this run cannot
	// apply, and what has to be supplied to change that — a notification
	// channel whose secret was not provided, a Composio grant with no
	// connected account to act as.
	//
	// They are reported rather than silently dropped, and reported rather
	// than PLANNED: a grant with no user_id used to be planned as a create,
	// refused by the server, downgraded to a warning and counted as applied,
	// so every run printed "1 created" for something that never existed and
	// the plan never settled.
	//
	// One list, because they are one fact — "declared, not applied, here is
	// what you owe it" — and a reader scanning the output should not have to
	// learn two places to look.
	Skipped []string
	// Warnings carries non-fatal advisories surfaced during plan
	// construction. They do NOT block apply; the CLI prints them
	// before exit so the operator sees them next to the summary.
	// Examples: a routine declares a `type: code` step which the
	// production runner does not yet wire (see
	// internal/pipeline/runner_code.go).
	Warnings []string
	// Refusal is why Apply will not run this plan: the caller's role does not
	// allow a part of it. The plan is complete, so a dry run can show it.
	Refusal error
}

// HasDestructive returns true when the plan includes any delete.
// The apply path prompts for confirmation in that case unless the
// caller passed --yes.
func (p *Plan) HasDestructive() bool {
	for _, it := range p.Items {
		if it.Action == ActionDelete {
			return true
		}
	}
	return false
}

// Summary returns (created, updated, unchanged, deleted) counts.
func (p *Plan) Summary() (int, int, int, int) {
	var c, u, n, d int
	for _, it := range p.Items {
		switch it.Action {
		case ActionCreate:
			c++
		case ActionUpdate:
			u++
		case ActionUnchanged:
			n++
		case ActionDelete:
			d++
		}
	}
	return c, u, n, d
}

// NotCompared counts the resources the plan could not compare in full, because
// the caller's role cannot read all of their values.
func (p *Plan) NotCompared() int {
	n := 0
	for _, it := range p.Items {
		if it.notCompared {
			n++
		}
	}
	return n
}

// Line renders one plan item the way the plan preview prints it —
// "~ crew-file uctarna/shared/scripts/archiv.py". Result reuses it to
// name the item an apply died on and the ones behind it, so the failure
// report and the plan the operator just read use identical strings.
func (it PlanItem) Line() string {
	return fmt.Sprintf("%s %s %s", it.Action.String(), it.Kind, it.Description)
}

// Render returns a human-readable plan listing. Used by the CLI for
// both the pre-apply preview and (with the result tally appended)
// the final summary.
func (p *Plan) Render() string {
	var sb strings.Builder
	for _, it := range p.Items {
		fmt.Fprintf(&sb, "  %s\n", it.Line())
	}
	return sb.String()
}

// ErrDeletesRefused is returned when Options.NoDelete is set and the
// plan contains a delete. Callers branch on it to distinguish "you
// asked me not to" from a failure.
var ErrDeletesRefused = errors.New("plan contains destructive operations and NoDelete is set")

// checkNoDelete enforces Options.NoDelete against this plan, naming
// every resource it would have destroyed. Nil when the flag is off or
// the plan is clean.
func (p *Plan) checkNoDelete(opts Options) error {
	if !opts.NoDelete {
		return nil
	}
	deletes := p.Deletes()
	if len(deletes) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrDeletesRefused, strings.Join(deletes, ", "))
}

// Deletes returns the rendered lines of every destructive item in the
// plan. HasDestructive answers whether to prompt; this answers the
// question that follows it — delete WHAT — which is the one a refusal
// has to include to be worth reading.
func (p *Plan) Deletes() []string {
	var out []string
	for _, it := range p.Items {
		if it.Action == ActionDelete {
			out = append(out, it.Line())
		}
	}
	return out
}

// BuildPlan walks the manifest, fetches current workspace state via
// the client cache, and produces an ordered list of mutations that
// would converge the workspace toward the manifest. No mutations
// are issued here — BuildPlan is read-only and safe to call as
// many times as the caller likes.
func BuildPlan(ctx context.Context, c *Client, b *Bundle, opts Options) (*Plan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	// Apply defaults this; BuildPlan did not, so a caller that planned
	// without secrets hit a nil interface the moment anything asked for one.
	// Planning is the read-only path people reach for first, so it has to be
	// at least as forgiving as the one that writes.
	if opts.Secrets == nil {
		opts.Secrets = NoSecretsSource{}
	}
	p := &Plan{}

	pb := &planBuilder{client: c, opts: opts, plan: p}
	for i := range b.Documents {
		doc := &b.Documents[i]
		if doc.Spec == nil {
			continue
		}
		if err := pb.planCrew(ctx, doc.Metadata, doc.Spec, nil, nil); err != nil {
			return nil, err
		}
	}
	for i := range b.Workspaces {
		ws := &b.Workspaces[i]
		wsCreds := indexCredentials(ws.Spec.Credentials)
		wsSkills := indexSkills(ws.Spec.Skills)
		// Workspace-scope credentials and skills.
		for j := range ws.Spec.Credentials {
			if err := pb.planCredential(ctx, &ws.Spec.Credentials[j], ""); err != nil {
				return nil, err
			}
		}
		for j := range ws.Spec.Skills {
			if err := pb.planSkill(ctx, &ws.Spec.Skills[j], "workspace"); err != nil {
				return nil, err
			}
		}
		// Notifications before crews: the Composio key has to be in place
		// before an agent's toolkit grants can mean anything, and a channel
		// has to exist before an agent can be paired to it.
		if err := pb.planNotifications(ctx, ws); err != nil {
			return nil, err
		}
		for ci := range ws.Spec.Crews {
			crew := &ws.Spec.Crews[ci]
			meta := Metadata{
				Slug: crew.EffectiveSlug(Metadata{Slug: crew.SlugOverride}),
				Name: crew.EffectiveName(Metadata{Name: crew.Name}),
			}
			// resolve workspace-skill IDs by slug so cross-refs work
			// during apply (the exec closures need them).
			pb.workspaceCreds = wsCreds
			pb.workspaceSkillSlugs = wsSkills
			if err := pb.planCrew(ctx, meta, crew, wsCreds, wsSkills); err != nil {
				return nil, err
			}
		}
	}

	// SPEC-2 kinds — Project / Label / Routine / etc. Dispatched
	// through internal/manifest/kinds, with the action mapping +
	// closure wrapping in apply_kinds.go.
	if err := pb.planNewKinds(ctx, b); err != nil {
		return nil, err
	}

	pb.checkRole(ctx)

	// Sort: bucket by action (create / update / unchanged / delete)
	// then by dependency-aware kind order within each bucket so
	// children land after parents on create, and parents land after
	// children on delete.
	sort.SliceStable(p.Items, func(i, j int) bool {
		a, b := p.Items[i], p.Items[j]
		if a.consentPatch {
			a.Action = ActionCreate
		}
		if b.consentPatch {
			b.Action = ActionCreate
		}
		if a.Action != b.Action {
			return planActionOrder(a.Action) < planActionOrder(b.Action)
		}
		ka := kindOrder(a.Kind, a.Action)
		kb := kindOrder(b.Kind, b.Action)
		if ka != kb {
			return ka < kb
		}
		return a.Description < b.Description
	})

	return p, nil
}

// checkRole finds a plan the server would stop halfway: a MANAGER may create
// an MCP server of a crew, but only an OWNER or ADMIN may change or remove
// one, or create one for the workspace. When the role cannot be read, the
// server decides at apply time.
func (pb *planBuilder) checkRole(ctx context.Context) {
	var refused []string
	for _, item := range pb.plan.Items {
		if item.needsManage {
			refused = append(refused, "  "+item.Line())
		}
	}
	if len(refused) == 0 {
		return
	}
	role := pb.client.workspaceRole(ctx)
	if role == "" || role == "OWNER" || role == "ADMIN" {
		return
	}
	pb.plan.Refusal = fmt.Errorf("these changes to MCP servers need the OWNER or ADMIN role; yours is %s:\n%s",
		role, strings.Join(refused, "\n"))
}

// planActionOrder controls the bucket ordering of plan items.
// Creates first so dependent resources land before the things that
// link them; deletes last so we don't drop a row another step
// still needs.
func planActionOrder(a Action) int {
	switch a {
	case ActionCreate:
		return 0
	case ActionUpdate:
		return 1
	case ActionUnchanged:
		return 2
	case ActionDelete:
		return 3
	}
	return 4
}

// kindOrder ranks kinds within an action bucket so dependencies
// resolve. On create: parents (crew, credential, skill) before
// children (agent, mcp) before links (agent_skill, agent_credential).
// On delete: reverse — links first, then children, then parents.
func kindOrder(kind string, action Action) int {
	rank := map[string]int{
		// Legacy crew-bundle kinds (lowercase = manifest internals).
		"credential":       0,
		"skill":            1,
		"crew":             2,
		"service":          3, // sidecar services land alongside agents
		"agent":            4,
		"mcp":              5,
		"integration":      5, // may be scoped to a crew
		"agent_skill":      6,
		"agent_credential": 6,

		// SPEC-2 kinds (capitalised = doc-kind names emitted by the
		// per-kind packages under internal/manifest/kinds). Order
		// mirrors the topological phases documented in SPEC-2:
		// foundations first, automation last, hooks at the very end.
		"Project":          10,
		"Label":            10, // parallel to Project — neither depends on the other
		"Skill":            10, // parallel — agents reference, but agents live in legacy bundle
		"Milestone":        11, // depends on Project
		"WorkflowTemplate": 12,
		"FeatureFlag":      13,
		"InstanceSetting":  14,
		"Recipe":           15, // catalog installs (need workspace creds in place)
		"CrewTemplate":     16,
		"Connector":        17,
		"Routine":          18, // depends on Crew + Agent
		"Schedule":         19, // nested under Routine
		"Webhook":          19,
		"RecurringIssue":   20, // depends on Project + Label + Crew
		"Issue":            20, // depends on Crew + optional Project / Agent / Labels
		"TriageRule":       21, // depends on Project + Label + Crew
		"SavedView":        22, // depends on Label + Project
		"Page":             22, // depends on Crew + Agent + Routine (18)
		"Hook":             23, // toggles existing rows
	}
	// Page shares SavedView's rank on purpose. Both are read surfaces
	// over kinds created above them and neither depends on the other, so
	// they are genuinely unordered with respect to each other and the
	// tie-break on description keeps the plan output stable. The rank
	// has to sit above Routine (18) — every panel names a producer, and
	// the server's authoring gate refuses a page whose routine does not
	// exist yet — and below Hook (23), which is the documented end of
	// the sequence. On delete the reversal (100-r) then tears the page
	// down before the routine it points at, which is the order that
	// leaves no dangling producer reference.
	//
	// Note the spelling: this table is capitalised, the kinds emit
	// lowercase ("page"), and snakeToDocKind below is the bridge. That
	// mismatch has already caused one production ordering bug
	// (see the fallback comment) — a "page" entry here instead of
	// "Page" would silently fall through to 99 and order the kind
	// alphabetically by description again.
	r, ok := rank[kind]
	if !ok {
		// The SPEC-2 kinds emit LOWERCASE names from their per-kind packages
		// ("routine", "issue"), while this map documents them capitalised —
		// so every one of them missed and fell through to the fallback below,
		// leaving them ordered by description string. Nothing noticed until a
		// manifest first had one SPEC-2 kind reference another created in the
		// same apply: an issue binding a routine failed with "routine not
		// found" while the routine sat below it in the plan, alphabetically
		// after "issue". Matching both spellings fixes it without renaming
		// anything either side.
		r, ok = rank[snakeToDocKind(kind)]
	}
	if !ok {
		return 99
	}
	if action == ActionDelete {
		// Reverse the order so we tear down links before agents,
		// agents before crews — and SPEC-2 kinds tear down before
		// their FK parents. The constant is large enough to keep new
		// kinds (10..23) below the unknown-kind fallback (99) even
		// after reversal.
		return 100 - r
	}
	return r
}

// snakeToDocKind turns an emitted plan-item kind into the document-kind name
// the rank table is written in: "routine" -> "Routine", "recurring_issue" ->
// "RecurringIssue".
func snakeToDocKind(kind string) string {
	parts := strings.Split(kind, "_")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, "")
}

// planBuilder is the mutable scratch space used while assembling a
// plan. It carries the open client (so we can fetch state) and the
// growing plan.
type planBuilder struct {
	client *Client
	opts   Options
	plan   *Plan

	// autoCredNames are the auto-managed service credentials this plan
	// creates, per crew slug; an env_ref from that crew to one needs no
	// server lookup. Keyed by crew so one crew's planned credential never
	// satisfies another crew's reference.
	autoCredNames map[string]map[string]bool

	// Workspace-scope state available to nested crew specs.
	workspaceCreds      map[string]Credential
	workspaceSkillSlugs map[string]Skill

	// containerStatusFn probes whether a crew's container is running,
	// returning (running, known). nil means "use the real client" — it is
	// a seam for tests, which have no server to ask and would otherwise
	// have to stand one up to exercise a single advisory line.
	containerStatusFn func(crewID string) (running bool, known bool)

	// crewFileContentFn reads a crew file's current bytes (ok=false when the
	// server cannot hand them over). nil means pb.client.CrewFileContent; a
	// seam so plan tests need no file-download fake.
	crewFileContentFn func(crewID, path string) (data []byte, ok bool)
	// storedSkillFn finds a skill's stored row by slug; nil means
	// pb.client.StoredSkill. Test seam, like crewFileContentFn.
	storedSkillFn func(slug string) (stored *skills.StoredSkill, found bool)
}

func (pb *planBuilder) appendItem(action Action, kind, desc string, exec func(ctx context.Context, c *Client, opts Options) error) {
	pb.plan.Items = append(pb.plan.Items, PlanItem{
		Action:      action,
		Kind:        kind,
		Description: desc,
		exec:        exec,
	})
}

func (pb *planBuilder) planCredential(ctx context.Context, cred *Credential, crewID string) error {
	c := pb.client
	existing, err := c.FindCredentialByName(ctx, cred.EnvVar)
	if err != nil {
		return fmt.Errorf("look up credential %q: %w", cred.EnvVar, err)
	}
	credCopy := *cred
	if existing != nil {
		// Manifest never overwrites credential values. Just record
		// the existing status so the user knows whether their slot
		// is still pending.
		statusNote := existing.Status
		if statusNote == "" {
			statusNote = "ACTIVE"
		}
		if statusNote == "PENDING" {
			pb.plan.PendingCredentials = append(pb.plan.PendingCredentials, cred.EnvVar)
		}
		if kept := credentialKeeps(existing, cred); len(kept) > 0 {
			statusNote += "; the server keeps its own " + strings.Join(kept, ", ")
		}
		pb.appendItem(ActionUnchanged, "credential",
			fmt.Sprintf("%s (%s, %s)", cred.EnvVar, cred.Provider, statusNote),
			nil)
		return nil
	}
	pb.appendItem(ActionCreate, "credential",
		fmt.Sprintf("%s (%s)", cred.EnvVar, cred.Provider),
		func(ctx context.Context, client *Client, opts Options) error {
			body := map[string]any{
				"name":     credCopy.EnvVar,
				"type":     credCopy.Type,
				"provider": credCopy.Provider,
				"scope":    "WORKSPACE",
			}
			if crewID != "" {
				body["scope"] = "CREW"
				body["crew_id"] = crewID
			}
			if credCopy.Description != "" {
				body["description"] = credCopy.Description
			}
			if credCopy.Label != "" {
				body["account_label"] = credCopy.Label
			}
			if value, ok := opts.Secrets.ValueFor(credCopy.EnvVar); ok {
				body["value"] = value
			} else {
				body["pending"] = true
			}
			_, err := client.CreateCredential(ctx, body)
			return err
		})
	// Track pending list at plan time so the CLI can warn about it
	// even before the create runs.
	if pb.opts.Secrets != nil {
		if _, ok := pb.opts.Secrets.ValueFor(cred.EnvVar); !ok {
			pb.plan.PendingCredentials = append(pb.plan.PendingCredentials, cred.EnvVar)
		}
	} else {
		pb.plan.PendingCredentials = append(pb.plan.PendingCredentials, cred.EnvVar)
	}
	return nil
}

func (pb *planBuilder) planSkill(ctx context.Context, s *Skill, scope string) error {
	skill := *s
	skill.SetResolved(s.Resolved())
	desc := fmt.Sprintf("%s (%s)", skill.Slug, scope)
	if skill.Ref != "" || skill.Digest != "" {
		pb.plan.Warnings = append(pb.plan.Warnings, fmt.Sprintf(
			"skill %s: `ref` and `digest` are not applied or checked; put the exact commit in `source`", skill.Slug))
	}
	// #5334: an existing skill whose stored row already holds what importing
	// this body would write is unchanged, with no write. The row values are
	// derived by the importer's own function (skills.ContentImportFields).
	// Anything short of a confirmed match keeps the import: a `source:` URL
	// (the server fetches it), an unreadable row, an older server.
	action := ActionCreate
	if stored, found := pb.storedSkill(ctx, skill.Slug); found {
		action = ActionUpdate
		if body := skill.Resolved(); stored != nil && skill.Source == "" && body != "" {
			if want, err := skills.ContentImportFields(body); err == nil && want.Matches(*stored) {
				pb.appendItem(ActionUnchanged, "skill", desc, nil)
				return nil
			}
		}
	}
	pb.appendItem(action, "skill", desc,
		func(ctx context.Context, client *Client, opts Options) error {
			body := map[string]any{}
			switch {
			case skill.Inline != "" || skill.Path != "":
				if r := skill.Resolved(); r != "" {
					body["content"] = r
				} else {
					return fmt.Errorf("skill %q: body not resolved (call LoadFile or supply inline content)", skill.Slug)
				}
			case skill.Source != "":
				body["url"] = skill.Source
			default:
				return fmt.Errorf("skill %q: no resolvable source", skill.Slug)
			}
			if skill.AllowUnsafeLicense {
				body["allow_unsafe_license"] = true
			}
			_, err := client.ImportSkill(ctx, body)
			return err
		})
	return nil
}

// storedSkill finds the workspace's skill by slug. found is false when there
// is none or the list cannot be read (the plan then keeps its create);
// stored is nil when the skill exists but its row could not be read.
func (pb *planBuilder) storedSkill(ctx context.Context, slug string) (*skills.StoredSkill, bool) {
	if pb.storedSkillFn != nil {
		return pb.storedSkillFn(slug)
	}
	return pb.client.StoredSkill(ctx, slug)
}

func (pb *planBuilder) planCrew(ctx context.Context, meta Metadata, spec *CrewSpec, wsCreds map[string]Credential, wsSkills map[string]Skill) error {
	slug := spec.EffectiveSlug(meta)
	name := spec.EffectiveName(meta)

	existing, err := pb.client.FindCrewBySlug(ctx, slug)
	if err != nil {
		return err
	}

	// Auto-managed sidecar credentials: expand IN-PLACE on a deep
	// enough copy that we don't mutate the caller's manifest. The
	// expansion writes generated values into the services' Env map
	// and appends credential names to every agent's env_refs in the
	// crew. On a re-apply, the existing services_json carries the
	// previously-generated values; passing it in lets expand reuse
	// them so the credential row and the sidecar env stay in lockstep
	// across consecutive applies.
	specCopy := deepCopyCrewSpec(spec)
	for _, field := range applyCrewMetadata(meta, &specCopy) {
		pb.plan.Warnings = append(pb.plan.Warnings, fmt.Sprintf(
			"crew %s: metadata.%s and spec.%s differ; metadata.%s is used", slug, field, field, field))
	}
	if existing != nil && spec.Services != nil && len(spec.Services) == 0 && hasServices(existing.ServicesJSON) {
		pb.plan.Warnings = append(pb.plan.Warnings, fmt.Sprintf(
			"crew %s: `services: []` does not remove the crew's existing services", slug))
	}
	var existingServicesJSON string
	if existing != nil && existing.ServicesJSON != nil {
		existingServicesJSON = *existing.ServicesJSON
	}
	plannedAutoCreds, err := expandAutoCredentialsInCrewSpec(&specCopy, existingServicesJSON)
	if err != nil {
		return fmt.Errorf("crew %q: auto-managed credentials: %w", slug, err)
	}
	if pb.autoCredNames == nil {
		pb.autoCredNames = map[string]map[string]bool{}
	}
	crewAuto := map[string]bool{}
	for i := range plannedAutoCreds {
		crewAuto[plannedAutoCreds[i].Name] = true
	}
	pb.autoCredNames[slug] = crewAuto

	// Cross-crew collision check: a workspace-scoped credential
	// already exists under one of our planned names. Two outcomes
	// matter — if the existing row IS the same auto-managed
	// (matching provisioned_for_service tag), we no-op later via
	// idempotency. If it's a different crew's auto-managed row, or
	// an operator's manual credential, that's a real conflict and
	// the operator has to rename.
	for i := range plannedAutoCreds {
		ac := &plannedAutoCreds[i]
		existingCred, lookErr := pb.client.FindCredentialByName(ctx, ac.Name)
		if lookErr != nil {
			return fmt.Errorf("crew %q: lookup credential %q: %w", slug, ac.Name, lookErr)
		}
		if existingCred == nil {
			continue
		}
		wantTag := slug + "/" + ac.ProvisionedForService
		if existingCred.Provider == "AUTO_MANAGED" &&
			existingCred.ProvisionedForService != nil &&
			*existingCred.ProvisionedForService == wantTag {
			continue // same crew, same service — re-apply idempotency handles it
		}
		owner := "operator-managed"
		if existingCred.Provider == "AUTO_MANAGED" && existingCred.ProvisionedForService != nil {
			owner = "auto-managed for " + *existingCred.ProvisionedForService
		}
		return fmt.Errorf(
			"crew %q: auto_credential %q clashes with an existing workspace credential (%s); "+
				"rename the auto_credential (e.g. %s_%s) to keep workspace names unique",
			slug, ac.Name, owner, ac.Name, strings.ToUpper(strings.ReplaceAll(slug, "-", "_")))
	}

	crewBody, err := buildCrewBody(name, slug, &specCopy)
	if err != nil {
		return fmt.Errorf("crew %q: %w", slug, err)
	}
	var crewIDForChildren string
	create := func(ctx context.Context, client *Client, opts Options) error {
		crew, err := client.CreateCrew(ctx, crewBody)
		if err != nil {
			return err
		}
		return specCopy.AllowCodexOuterSandbox.ApplyCreated(ctx, newInternalClient(client), crew.ID)
	}

	// Every mode that changes an existing crew is checked, --replace too: its
	// delete would be refused only after earlier items had been applied.
	var configErr error
	if existing != nil {
		if err := checkCrewConfigComparable(existing, crewBody); err != nil {
			configErr = fmt.Errorf("crew %q: %w", slug, err)
		}
	}

	switch {
	case existing == nil && pb.opts.Mode == ApplyStrict:
		// Strict mode treats "missing" as fine; the strict gate is
		// for collisions, not absences. Plan a create.
		fallthrough
	case existing == nil:
		pb.appendItem(ActionCreate, "crew", slug, create)
	case pb.opts.Mode == ApplyStrict:
		return fmt.Errorf("crew %q already exists (drop --strict to update in place, or pass --replace to recreate)", slug)
	case configErr != nil:
		return configErr
	case pb.opts.Mode == ApplyReplace:
		existingID := existing.ID
		pb.appendItem(ActionDelete, "crew", slug+" (replace)",
			func(ctx context.Context, client *Client, opts Options) error {
				return client.DeleteCrew(ctx, existingID)
			})
		pb.appendItem(ActionCreate, "crew", slug, create)
	default:
		// Upsert: diff body vs existing. If a structural field
		// differs, plan an update; otherwise mark unchanged.
		// PATCH ignores slug so strip before sending.
		updateBody := copyMap(crewBody)
		delete(updateBody, "slug")
		if name == "" {
			delete(updateBody, "name")
		}
		if err := checkCrewQuotaTransition(existing, crewBody); err != nil {
			return fmt.Errorf("crew %q: %w", slug, err)
		}
		consentChanged := specCopy.AllowCodexOuterSandbox.Differs(existing.AllowCodexOuterSandbox)
		if consentChanged {
			updateBody["allow_codex_outer_sandbox"] = bool(*specCopy.AllowCodexOuterSandbox)
		}
		if consentChanged || crewBodyDiffers(existing, updateBody) {
			existingID := existing.ID
			pb.appendItem(ActionUpdate, "crew", slug,
				func(ctx context.Context, client *Client, opts Options) error {
					_, err := client.UpdateCrew(ctx, existingID, updateBody)
					return err
				})
			pb.plan.Items[len(pb.plan.Items)-1].consentPatch = consentChanged
		} else {
			pb.appendItem(ActionUnchanged, "crew", slug, nil)
		}
		crewIDForChildren = existing.ID
	}

	// Crew-scope credentials. crewID is unknown at plan-time for
	// freshly-created crews; we pass "" so the exec closure goes
	// workspace-scope. A future iteration may emit two-phase plans
	// where crew-scope creds wait on the crew to land first.
	for i := range specCopy.Credentials {
		// The Credential may be intended as crew-scoped, but for V1
		// we always create it workspace-scoped since plan-time IDs
		// are not available for new crews. Document this trade in
		// the manifest README.
		if err := pb.planCredential(ctx, &specCopy.Credentials[i], ""); err != nil {
			return err
		}
	}

	// Crew-scope skills.
	for i := range specCopy.Skills {
		if err := pb.planSkill(ctx, &specCopy.Skills[i], "crew "+slug); err != nil {
			return err
		}
	}

	// Sidecar services land alongside the crew. Each one becomes a
	// plan entry so the diff is visible; the actual create happens
	// inside buildCrewBody which serialises spec.Services into the
	// crew's services_json column. The docker provider reads that
	// column at EnsureCrewRuntime time and starts the sidecars.
	for i := range specCopy.Services {
		s := &specCopy.Services[i]
		pb.appendItem(ActionCreate, "service",
			fmt.Sprintf("%s/%s (%s)", slug, s.Name, s.Image),
			nil)
	}

	// MCP servers, agents — only plan their child operations if we
	// know the existing crew ID. For brand-new crews we plan an
	// "exec deferred" wrapper that resolves the ID at apply time by
	// re-fetching the crew list (the cache is invalidated by the
	// create).
	if err := pb.planCrewChildren(ctx, slug, crewIDForChildren, &specCopy, wsCreds, wsSkills); err != nil {
		return err
	}

	// Auto-managed sidecar credentials (v98). One plan item per
	// (service, auto-credential) tuple. Each runs AFTER the crew +
	// agents are created so the closure can pin the LEAD agent for
	// attribution and the credential row's `created_by_actor_id`.
	// Idempotent: if a row with the same name+workspace already
	// exists with provider=AUTO_MANAGED, the closure no-ops.
	if err := pb.planAutoManagedCredentials(ctx, slug, plannedAutoCreds); err != nil {
		return err
	}
	return nil
}

// planAutoManagedCredentials emits one plan item per generated
// auto-credential. The closure that runs at apply time:
//
//  1. Checks workspace credentials for an existing AUTO_MANAGED row
//     with the same name; on match, no-ops (re-apply idempotency).
//  2. POSTs a fresh credential with provider=AUTO_MANAGED, status=
//     ACTIVE, created_by_actor_type='system' (v98 MVP), and
//     provisioned_for_service=<crew>/<service>.
//
// Attribution is intentionally 'system' (not 'agent') for v98. The
// row's provisioned_for_service tag is the load-bearing audit signal
// — UI surfaces "Auto-managed for <crew>/<service>" from it, and a
// follow-up patch can hydrate the attributed agent once the
// rank-ordering chicken-and-egg with agent creation is resolved.
// See SPEC-4 §"Two-phase attribution" for the deferred design.
//
// Plan output renders one row per credential ("create credential
// POSTGRES_PASSWORD for uo-outlands/postgres"). The generated value
// is intentionally NOT in that string — captured inside the closure.
//
// Kind is "credential" so these items rank with normal credentials
// (well before agents that env_ref them).
func (pb *planBuilder) planAutoManagedCredentials(ctx context.Context, crewSlug string, planned []plannedAutoCredential) error {
	for i := range planned {
		ac := planned[i] // local capture; closure must not share loop var
		provServiceTag := crewSlug + "/" + ac.ProvisionedForService
		summary := fmt.Sprintf("%s (auto-managed for %s/%s)", ac.Name, crewSlug, ac.ProvisionedForService)

		// Plan-time prediction. A re-apply against a workspace that
		// already carries the matching auto-managed credential is a
		// no-op — same name, same provider, same provisioned_for_service
		// tag, same value (expandAutoCredentialsInCrewSpec reused the
		// prior value via reuseOrGenerate). Reporting that as
		// "+ credential" + "1 created" was misleading: the row count
		// in the plan footer never matched what actually changed in
		// the DB. Look up the workspace's current credentials so the
		// plan output matches reality.
		//
		// Errors from FindCredentialByName propagate up — pre-CodeRabbit
		// this swallowed the err and treated the lookup as "no existing
		// credential", which meant a transient server-down or network
		// failure during planning would silently flip every auto-managed
		// row to ActionCreate. Apply would then start, hit the closure's
		// repeat lookup, and either succeed (confusingly contradicting
		// the plan) or fail mid-execution. Surfacing the read error at
		// plan time keeps the contract that BuildPlan is "see the whole
		// shape before any mutation runs".
		//
		// The closure below still runs the same provenance check —
		// it remains load-bearing as a TOCTOU defence and as the
		// authoritative path that returns nil-or-error.
		predicted := ActionCreate
		existing, err := pb.client.FindCredentialByName(ctx, ac.Name)
		if err != nil {
			return fmt.Errorf("plan auto-managed %s: lookup existing: %w", ac.Name, err)
		}
		if existing != nil &&
			existing.Provider == "AUTO_MANAGED" &&
			existing.ProvisionedForService != nil &&
			*existing.ProvisionedForService == provServiceTag {
			predicted = ActionUnchanged
		}

		pb.appendItem(predicted, "credential", summary,
			func(ctx context.Context, client *Client, opts Options) error {
				existing, err := client.FindCredentialByName(ctx, ac.Name)
				if err != nil {
					return fmt.Errorf("auto-managed %s: lookup existing: %w", ac.Name, err)
				}
				if existing != nil {
					// The plan-time check in planCrew already rejects
					// cross-crew collisions, but TOCTOU between plan
					// and exec is real: another apply, a UI mutate,
					// or a race in CI could materialise a colliding
					// row in the meantime. Re-check provenance here
					// — same tag is idempotent, anything else is a
					// real conflict the dispatch must not paper over.
					if existing.Provider == "AUTO_MANAGED" &&
						existing.ProvisionedForService != nil &&
						*existing.ProvisionedForService == provServiceTag {
						return nil
					}
					if existing.Provider == "AUTO_MANAGED" {
						otherTag := "(no provisioned_for_service)"
						if existing.ProvisionedForService != nil {
							otherTag = *existing.ProvisionedForService
						}
						return fmt.Errorf(
							"auto-managed %s: name collides with another AUTO_MANAGED credential bound to %s; "+
								"workspace credential names must be unique per service",
							ac.Name, otherTag)
					}
					return fmt.Errorf(
						"auto-managed %s: credential already exists with provider=%s; "+
							"delete it manually or rename the auto-credential to resolve the conflict",
						ac.Name, existing.Provider)
				}
				body := map[string]any{
					"name":                    ac.Name,
					"value":                   ac.Value,
					"type":                    "GENERIC_SECRET",
					"provider":                "AUTO_MANAGED",
					"scope":                   "WORKSPACE",
					"created_by_actor_type":   "system",
					"provisioned_for_service": provServiceTag,
				}
				if ac.Description != "" {
					body["description"] = ac.Description
				}
				if _, err := client.CreateCredential(ctx, body); err != nil {
					return fmt.Errorf("auto-managed %s: create: %w", ac.Name, err)
				}
				return nil
			})
	}
	return nil
}

// planCrewChildren emits plan items for MCP servers + agents + their
// cross-refs. When the parent crew is new (crewIDForChildren == ""),
// the exec closures look up the crew by slug at apply-time.
//
// Errors from the list-state API calls are now propagated up rather
// than swallowed. Previously a transient ListCrewIntegrations
// failure would turn into "no existing MCPs" and the plan would
// confidently emit creates for resources that already exist,
// producing 409s at apply time with no upstream signal that the
// plan was based on partial state.
func (pb *planBuilder) planCrewChildren(ctx context.Context, crewSlug, crewID string, spec *CrewSpec, wsCreds map[string]Credential, wsSkills map[string]Skill) error {
	// MCP servers
	var existingMCPs []MCPServerResponse
	if crewID != "" {
		mcps, err := pb.client.ListCrewIntegrations(ctx, crewID)
		if err != nil {
			return fmt.Errorf("list mcp integrations for crew %q: %w", crewSlug, err)
		}
		existingMCPs = mcps
	}
	mcpExisting := map[string]MCPServerResponse{}
	for _, m := range existingMCPs {
		mcpExisting[m.Name] = m
	}
	var existingAgents []AgentResponse
	if crewID != "" {
		agents, err := pb.client.ListAgentsByCrew(ctx, crewID)
		if err != nil {
			return fmt.Errorf("list agents for crew %q: %w", crewSlug, err)
		}
		existingAgents = agents
	}
	var jsonConfigs []*string
	if crewID != "" && len(spec.MCPServers) > 0 {
		crews, err := pb.client.ListCrews(ctx)
		if err != nil {
			return err
		}
		for i := range crews {
			if crews[i].ID == crewID {
				jsonConfigs = append(jsonConfigs, crews[i].MCPConfigJSON)
			}
		}
		for i := range existingAgents {
			jsonConfigs = append(jsonConfigs, existingAgents[i].MCPConfigJSON)
		}
	}
	mcpDeclared := map[string]bool{}
	for i := range spec.MCPServers {
		mcp := spec.MCPServers[i]
		mcpDeclared[mcp.Name] = true
		body := buildMCPBody(&mcp)
		if existing, ok := mcpExisting[mcp.Name]; ok {
			patch, notes, lost, unread := mcpPatch(&existing, &mcp)
			desc := crewSlug + "/" + mcp.Name
			if len(lost) > 0 {
				pb.plan.Warnings = append(pb.plan.Warnings, fmt.Sprintf(
					"mcp %q: apply replaces the value entered on the server for %s with the credential from env_mapping; the old value is lost",
					desc, strings.Join(lost, ", ")))
			}
			if len(notes) > 0 {
				desc += " (" + strings.Join(notes, "; ") + ")"
			}
			if len(patch) > 0 {
				existingID := existing.ID
				pb.appendItem(ActionUpdate, "mcp", desc,
					func(ctx context.Context, client *Client, opts Options) error {
						return client.UpdateCrewIntegration(ctx, crewID, existingID, patch)
					})
				pb.plan.Items[len(pb.plan.Items)-1].needsManage = true
			} else {
				pb.appendItem(ActionUnchanged, "mcp", desc, nil)
			}
			pb.plan.Items[len(pb.plan.Items)-1].notCompared = unread
		} else {
			desc := crewSlug + "/" + mcp.Name
			overJSON := internalapi.MCPJSONUses(mcp.Name, jsonConfigs...)
			if overJSON {
				desc += " (" + internalapi.MCPJSONNote + ")"
			}
			pb.appendItem(ActionCreate, "mcp", desc,
				func(ctx context.Context, client *Client, opts Options) error {
					id := crewID
					if id == "" {
						crew, _ := client.FindCrewBySlug(ctx, crewSlug)
						if crew == nil {
							return fmt.Errorf("crew %q not found at apply time", crewSlug)
						}
						id = crew.ID
					}
					return client.CreateCrewIntegration(ctx, id, body)
				})
			pb.plan.Items[len(pb.plan.Items)-1].needsManage = overJSON
		}
	}
	// Sync: queue deletes for MCPs the manifest doesn't declare.
	// A configuration-only crew does not own the existing child inventory.
	if pb.opts.Mode == ApplyUpsert && len(spec.Agents) > 0 {
		for name, m := range mcpExisting {
			if mcpDeclared[name] {
				continue
			}
			id := m.ID
			pb.appendItem(ActionDelete, "mcp", crewSlug+"/"+name,
				func(ctx context.Context, client *Client, opts Options) error {
					return client.DeleteCrewIntegration(ctx, crewID, id)
				})
			pb.plan.Items[len(pb.plan.Items)-1].needsManage = true
		}
	}

	// Agents
	agentExisting := map[string]AgentResponse{}
	for _, a := range existingAgents {
		agentExisting[a.Slug] = a
	}
	agentDeclared := map[string]bool{}
	declaredCreds := mergeCredIndex(wsCreds, spec.Credentials)
	// Auto-managed service credentials are created by this apply too.
	for name := range pb.autoCredNames[crewSlug] {
		declaredCreds[name] = Credential{EnvVar: name}
	}
	for i := range spec.Agents {
		a := spec.Agents[i]
		agentDeclared[a.Slug] = true
		if err := pb.checkUndeclaredEnvRefs(ctx, crewSlug, &a, declaredCreds); err != nil {
			return err
		}
		desc := crewSlug + "/" + a.Slug
		old, exists := agentExisting[a.Slug]
		adapter, profile := defaultStr(a.CLIAdapter, old.CLIAdapter), defaultStr(a.ToolProfile, old.ToolProfile)
		note, err := internalapi.CodexSelection(ctx, newInternalClient(pb.client), crewID, adapter, profile, exists && old.CLIAdapter == adapter && old.ToolProfile == profile, (*bool)(spec.AllowCodexOuterSandbox))
		if err != nil {
			return fmt.Errorf("agent %s: %w", desc, err)
		}
		if note != "" {
			pb.plan.Warnings = append(pb.plan.Warnings, desc+" — "+note)
		}
		body := buildAgentBody(&a, crewID, crewSlug)
		if existing, ok := agentExisting[a.Slug]; ok {
			updateBody := copyMap(body)
			delete(updateBody, "slug")
			delete(updateBody, "crew_id")
			// Creation defaults must not change an existing runner or enable tools.
			if a.CLIAdapter == "" {
				delete(updateBody, "cli_adapter")
			}
			if a.ToolProfile == "" {
				delete(updateBody, "tool_profile")
			}
			if a.AgentRole == "" {
				delete(updateBody, "agent_role")
			}
			if a.TimeoutSeconds == 0 {
				delete(updateBody, "timeout_seconds")
			}
			if agentBodyDiffers(&existing, &a) {
				existingID := existing.ID
				pb.appendItem(ActionUpdate, "agent", desc,
					func(ctx context.Context, client *Client, opts Options) error {
						_, err := client.UpdateAgent(ctx, existingID, updateBody)
						return err
					})
			} else {
				pb.appendItem(ActionUnchanged, "agent", desc, nil)
			}
			if err := pb.planAgentLinks(ctx, existing.ID, &a, wsCreds, wsSkills, crewSlug); err != nil {
				return err
			}
		} else {
			// A NEW agent has no id yet, so planAgentLinks cannot run for it —
			// which meant a grant declared beside a brand-new agent was never
			// planned at all. Grants resolve their agent by slug at exec time,
			// so they do not need one.
			if err := pb.planComposioGrants(ctx, "", a.Slug, a.ComposioToolkits); err != nil {
				return err
			}
			agentCopy := a
			pb.appendItem(ActionCreate, "agent", desc,
				func(ctx context.Context, client *Client, opts Options) error {
					// Resolve crewID lazily for new crews.
					body := buildAgentBody(&agentCopy, crewID, crewSlug)
					if body["crew_id"] == "" {
						crew, _ := client.FindCrewBySlug(ctx, crewSlug)
						if crew == nil {
							return fmt.Errorf("crew %q not found at apply time", crewSlug)
						}
						body["crew_id"] = crew.ID
					}
					created, err := client.CreateAgent(ctx, body)
					if err != nil {
						return err
					}
					// POST /api/v1/agents dropped the update-only fields it
					// was just handed (see buildAgentPostCreateBody), so a
					// brand-new agent still has them unset. One PATCH puts
					// them where the manifest said they should be, before
					// the bindings run.
					if follow := buildAgentPostCreateBody(&agentCopy); len(follow) > 0 {
						if _, err := client.UpdateAgent(ctx, created.ID, follow); err != nil {
							return fmt.Errorf("agent %q created but its update-only fields could not be set: %w", agentCopy.Slug, err)
						}
					}
					return applyAgentRefs(ctx, client, created.ID, &agentCopy, wsCreds, wsSkills)
				})
		}
	}
	// Sync: agents removed from manifest get deleted.
	if pb.opts.Mode == ApplyUpsert && len(spec.Agents) > 0 {
		for slug, a := range agentExisting {
			if agentDeclared[slug] {
				continue
			}
			id := a.ID
			pb.appendItem(ActionDelete, "agent", crewSlug+"/"+slug,
				func(ctx context.Context, client *Client, opts Options) error {
					return client.DeleteAgent(ctx, id, crewID)
				})
		}
	}

	// Declarative crew files (scripts/fixtures) → the shared volume.
	if err := pb.planCrewFiles(ctx, crewSlug, crewID, spec.Files); err != nil {
		return err
	}
	return nil
}

// planAgentLinks emits unchanged/create/delete entries for an
// existing agent's skill and credential bindings so the report
// reflects diff churn even when the agent row itself is unchanged.
//
// The actual link mutations happen inside the agent's exec closure
// during apply (createAgent path) or via these helpers when the
// agent already exists.
func (pb *planBuilder) planAgentLinks(ctx context.Context, agentID string, a *Agent, wsCreds map[string]Credential, wsSkills map[string]Skill, crewSlug string) error {
	if err := pb.planComposioGrants(ctx, agentID, a.Slug, a.ComposioToolkits); err != nil {
		return err
	}

	existingSkills, err := pb.client.ListAgentSkills(ctx, agentID)
	if err != nil {
		return fmt.Errorf("list agent skills for %q/%q: %w", crewSlug, a.Slug, err)
	}
	existingSkillSlugs := map[string]string{}
	for _, b := range existingSkills {
		existingSkillSlugs[b.Skill.Slug] = b.SkillID
	}
	declaredSkillSlugs := map[string]bool{}
	for _, slug := range a.Skills {
		declaredSkillSlugs[slug] = true
		if _, exists := existingSkillSlugs[slug]; !exists {
			s := slug
			pb.appendItem(ActionCreate, "agent_skill", crewSlug+"/"+a.Slug+":"+slug,
				func(ctx context.Context, client *Client, opts Options) error {
					all, _ := client.ListSkills(ctx)
					var skillID string
					for _, sk := range all {
						if sk.Slug == s {
							skillID = sk.ID
							break
						}
					}
					if skillID == "" {
						return fmt.Errorf("skill %q not found at apply time", s)
					}
					return client.AddSkillToAgent(ctx, agentID, skillID)
				})
		}
	}
	// Drift: skills bound on the agent but no longer declared.
	if pb.opts.Mode == ApplyUpsert {
		for slug, skillID := range existingSkillSlugs {
			// The server gives every new agent the default skills. A manifest
			// that does not name them has not asked for their removal.
			if declaredSkillSlugs[slug] || slices.Contains(bundled.DefaultAgentSkills, slug) {
				continue
			}
			id := skillID
			pb.appendItem(ActionDelete, "agent_skill", crewSlug+"/"+a.Slug+":"+slug,
				func(ctx context.Context, client *Client, opts Options) error {
					return client.RemoveSkillFromAgent(ctx, agentID, id)
				})
		}
	}

	existingCreds, err := pb.client.ListAgentCredentials(ctx, agentID)
	if err != nil {
		return fmt.Errorf("list agent credentials for %q/%q: %w", crewSlug, a.Slug, err)
	}
	// Inherited rows (crew link, binding) satisfy a declared env_ref — the
	// agent already receives it — but are never planned for deletion: the
	// manifest did not create them and cannot remove them per agent.
	existingCredsByEnv := map[string]AgentCredentialBinding{}
	for _, b := range existingCreds {
		if prev, seen := existingCredsByEnv[b.EnvVarName]; seen && prev.Explicit() {
			continue
		}
		existingCredsByEnv[b.EnvVarName] = b
	}
	declaredCredEnvs := map[string]bool{}
	for _, env := range a.EnvRefs {
		declaredCredEnvs[env] = true
		if _, exists := existingCredsByEnv[env]; !exists {
			envName := env
			pb.appendItem(ActionCreate, "agent_credential", crewSlug+"/"+a.Slug+":"+env,
				func(ctx context.Context, client *Client, opts Options) error {
					cr, err := client.FindCredentialByName(ctx, envName)
					if err != nil {
						return err
					}
					if cr == nil {
						return fmt.Errorf("credential %q not found at apply time", envName)
					}
					return client.LinkCredentialToAgent(ctx, agentID, cr.ID, envName)
				})
		}
	}
	if pb.opts.Mode == ApplyUpsert {
		for env, binding := range existingCredsByEnv {
			if declaredCredEnvs[env] || !binding.Explicit() {
				continue
			}
			assignmentID := binding.ID
			pb.appendItem(ActionDelete, "agent_credential", crewSlug+"/"+a.Slug+":"+env,
				func(ctx context.Context, client *Client, opts Options) error {
					return client.RemoveCredentialFromAgent(ctx, agentID, assignmentID)
				})
		}
	}
	return nil
}

// applyAgentRefs links a freshly-created agent's skills and
// credentials. Called by the create-agent exec closure.
func applyAgentRefs(ctx context.Context, c *Client, agentID string, a *Agent, wsCreds map[string]Credential, wsSkills map[string]Skill) error {
	allSkills, err := c.ListSkills(ctx)
	if err != nil {
		return err
	}
	skillsBySlug := map[string]string{}
	for _, sk := range allSkills {
		skillsBySlug[sk.Slug] = sk.ID
	}
	for _, slug := range a.Skills {
		id := skillsBySlug[slug]
		if id == "" {
			return fmt.Errorf("skill %q not found", slug)
		}
		if err := c.AddSkillToAgent(ctx, agentID, id); err != nil {
			return err
		}
	}
	for _, env := range a.EnvRefs {
		cr, err := c.FindCredentialByName(ctx, env)
		if err != nil {
			return err
		}
		if cr == nil {
			return fmt.Errorf("credential %q not found", env)
		}
		if err := c.LinkCredentialToAgent(ctx, agentID, cr.ID, env); err != nil {
			return err
		}
	}
	return nil
}

// checkCrewConfigComparable refuses a body that sets a part of the crew's
// environment the server left out of its answer. Calling the crew unchanged would
// report a change that never happened as applied.
func checkCrewConfigComparable(existing *CrewResponse, body map[string]any) error {
	for _, field := range []string{"devcontainer_config", "mise_config"} {
		if _, ok := body[field]; ok {
			if err := existing.Environment.Comparable(field); err != nil {
				return err
			}
		}
	}
	return nil
}

// crewBodyDiffers returns true when the manifest body's structural
// fields don't match the existing crew. Only fields the manifest
// can drive are compared — server-managed fields (created_at,
// cached_image, etc.) are excluded.
//
// Historical note: services_json + container limits + network policy
// used to be missing from this comparison. The symptom: an operator
// would edit a manifest (add a sidecar, change cpus, scope the
// network), re-apply, and see "0 updated" while the server still ran
// the old config. With services_json in particular, the SPEC-4 sugar
// auto-credential rotation never propagated because the patch wasn't
// sent at all — the server's UpdateCrew handler is the place that
// invalidates `cached_image` on services_json drift, so a missing
// PATCH meant a stale agent runtime forever. The field set below is
// the subset of CrewResponse that buildCrewBody actually drives;
// anything new added to buildCrewBody must be mirrored here.
func crewBodyDiffers(existing *CrewResponse, body map[string]any) bool {
	if v, ok := body["name"].(string); ok && v != existing.Name {
		return true
	}
	if v, ok := body["description"].(string); ok && deref(existing.Description) != v {
		return true
	}
	if v, ok := body["color"].(string); ok && deref(existing.Color) != v {
		return true
	}
	if v, ok := body["icon"].(string); ok && deref(existing.Icon) != v {
		return true
	}
	if v, ok := body["runtime_image"].(string); ok && deref(existing.RuntimeImage) != v {
		return true
	}
	if v, ok := body["devcontainer_config"].(string); ok && !sameJSONDocument(deref(existing.DevcontainerConfig), v) {
		return true
	}
	if v, ok := body["mise_config"].(string); ok && !sameJSONDocument(deref(existing.MiseConfig), v) {
		return true
	}
	if v, ok := body["services_json"].(string); ok && deref(existing.ServicesJSON) != v {
		return true
	}
	// Container shape and network policy. nil-deref for *int / *float64
	// returns the zero value, which is fine: if the manifest is silent
	// (no devcontainer block at all) buildCrewBody doesn't set these
	// keys, so the map lookup fails and we skip the check.
	if v, ok := body["container_memory_mb"].(int); ok && derefInt(existing.ContainerMemoryMB) != v {
		return true
	}
	if v, ok := body["container_cpus"].(float64); ok && derefFloat(existing.ContainerCPUs) != v {
		return true
	}
	if v, ok := body["container_ttl_hours"].(int); ok && derefInt(existing.ContainerTTLHours) != v {
		return true
	}
	if v, ok := body["network_mode"].(string); ok && deref(existing.NetworkMode) != v {
		return true
	}
	if v, ok := body["allowed_domains"].([]string); ok && !stringSliceEq(existing.AllowedDomains, v) {
		return true
	}
	if v, ok := body["allow_private_endpoints"].(bool); ok && (existing.AllowPrivateEndpoints == nil || *existing.AllowPrivateEndpoints != v) {
		return true
	}
	return false
}

// derefInt / derefFloat / stringSliceEq are the small helpers
// crewBodyDiffers needs but the deref helper above only handles
// *string. Kept package-private so they don't pollute the public
// surface; collocated with their only caller.
func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func derefFloat(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func stringSliceEq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func agentBodyDiffers(existing *AgentResponse, a *Agent) bool {
	if a.Name != existing.Name {
		return true
	}
	if a.AgentRole != "" && a.AgentRole != existing.AgentRole {
		return true
	}
	if a.CLIAdapter != "" && a.CLIAdapter != existing.CLIAdapter {
		return true
	}
	if a.LLM.Provider != "" && a.LLM.Provider != deref(existing.LLMProvider) {
		return true
	}
	if a.LLM.Model != "" && a.LLM.Model != deref(existing.LLMModel) {
		return true
	}
	if a.ToolProfile != "" && a.ToolProfile != existing.ToolProfile {
		return true
	}
	if a.TimeoutSeconds != 0 && a.TimeoutSeconds != existing.TimeoutSeconds {
		return true
	}
	if a.MemoryEnabled != existing.MemoryEnabled {
		return true
	}
	// Omitted means "not declared here", as for every other text field: the
	// PATCH carries the key only when it is set, so comparing an empty prompt
	// would plan the same update forever.
	if a.Prompt != "" && a.Prompt != deref(existing.SystemPrompt) {
		return true
	}
	if a.Description != "" && a.Description != deref(existing.Description) {
		return true
	}
	if a.LeadMode != "" && a.LeadMode != deref(existing.LeadMode) {
		return true
	}
	if a.RoleTitle != "" && a.RoleTitle != deref(existing.RoleTitle) {
		return true
	}
	// Guarded on non-empty, like role_title and unlike prompt: an agent
	// exported with no prompts configured comes back with the field
	// omitted, and an omitted field must mean "not declared here" rather
	// than "clear whatever is on the server". Without the guard a
	// round-tripped empty agent would report drift forever — the PATCH
	// body below only carries the key when it is non-empty, so the diff
	// would never settle.
	//
	// Compared CANONICALISED, not literally. Both of these columns are
	// rewritten by the server on write, so the manifest's spelling and the
	// stored spelling are routinely two forms of the same value — and a diff
	// that reports those as drift makes `apply` a command that never
	// converges: it PATCHes on every invocation and drift-detection CI never
	// settles. See canonicalSuggestedPrompts and canonicalAskForms.
	if a.SuggestedPrompts != "" &&
		canonicalSuggestedPrompts(a.SuggestedPrompts) != canonicalSuggestedPrompts(deref(existing.SuggestedPrompts)) {
		return true
	}
	if a.AskForms != "" &&
		canonicalAskForms(a.AskForms) != canonicalAskForms(deref(existing.AskForms)) {
		return true
	}
	return false
}

// canonicalSuggestedPrompts is what the server will store for a given raw
// value: the manifest-side mirror of normalizeSuggestedPrompts in
// internal/api/agents_suggested_prompts.go (CRLF folded, each line trimmed,
// blank lines dropped, joined with "\n" and no trailing newline).
//
// It exists because the documented authoring form is a YAML block scalar
// (schema.go), and `suggested_prompts: |` unmarshals WITH a trailing newline
// while the column never holds one. Comparing the two literally is true on
// every run for every manifest written the documented way.
//
// The caps are deliberately NOT applied here — checkSuggestedPrompts reports
// those, with the offending position named, and a diff is not the place a
// manifest finds out it has nine prompts.
func canonicalSuggestedPrompts(raw string) string {
	if raw == "" {
		return ""
	}
	folded := strings.ReplaceAll(raw, "\r\n", "\n")
	folded = strings.ReplaceAll(folded, "\r", "\n")

	prompts := make([]string, 0, 8)
	for _, line := range strings.Split(folded, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			prompts = append(prompts, line)
		}
	}
	return strings.Join(prompts, "\n")
}

// canonicalAskForms is what the server will store for a given raw ask_forms
// document — askforms.Normalize, the same function the write path calls.
//
// Hand-written JSON is near-certain to differ from the canonical form by key
// order and indentation alone, so before this the only manifests that ever
// converged were the ones `crewship export` produced. A document that does not
// parse has no canonical form and is returned untouched: `crewship validate`
// refuses it with a real message, and a diff must not quietly call it equal to
// whatever the server holds.
func canonicalAskForms(raw string) string {
	if raw == "" {
		return ""
	}
	normalized, err := askforms.Normalize(raw)
	if err != nil {
		return raw
	}
	return normalized
}

// redactedIntegrationValue is what the server returns in place of args, env
// values and secret URL parts to a role that may not read them.
const redactedIntegrationValue = internalapi.RedactedValue

// mcpPatch returns the PATCH that brings an existing MCP server to the
// manifest, and notes for the plan line: what changes and what the server
// keeps. lost names the variables whose stored value is not a ${NAME}
// reference and is overwritten. Notes hold names only, never a stored value.
// Nothing is removed: a field or variable the manifest leaves out stays. Of a
// value the role cannot read, notCompared, only what shows is compared.
func mcpPatch(existing *MCPServerResponse, m *MCPServer) (patch map[string]any, notes, lost []string, notCompared bool) {
	patch = map[string]any{}
	var changes, unread []string
	text := func(key, want, have string) {
		if want == "" || want == have {
			return
		}
		if internalapi.Redacted(&have) && !internalapi.RedactedEndpointDiffers(want, have) {
			unread = append(unread, key)
			return
		}
		patch[key] = want
		changes = append(changes, key)
	}
	text("transport", m.Transport, existing.Transport)
	text("command", m.Command, deref(existing.Command))
	text("endpoint", m.Endpoint, deref(existing.Endpoint))
	text("display_name", m.DisplayName, existing.DisplayName)
	text("icon", m.Icon, deref(existing.Icon))

	var args []string
	_ = json.Unmarshal([]byte(deref(existing.ArgsJSON)), &args)
	keepsArgs := len(m.Args) == 0 && len(args) > 0
	switch {
	case len(m.Args) == 0:
	case slices.Contains(args, redactedIntegrationValue) && !internalapi.RedactedArgsDiffer(m.Args, args):
		unread = append(unread, "args")
	case !slices.Equal(args, m.Args):
		patch["args_json"] = mustJSONText(m.Args)
		changes = append(changes, "args")
	}

	merged := map[string]any{}
	_ = json.Unmarshal([]byte(deref(existing.EnvJSON)), &merged)
	if merged == nil { // a stored JSON null
		merged = map[string]any{}
	}
	want := mcpEnv(m)
	var added, replaced, kept []string
	redacted := false
	for name := range merged {
		if _, declared := want[name]; !declared {
			kept = append(kept, name)
		}
	}
	for name, value := range want {
		have, stored := merged[name]
		switch {
		case !stored:
			added = append(added, name)
		case have == redactedIntegrationValue:
			redacted = true
		case have != value:
			replaced = append(replaced, name)
			if old, _ := have.(string); !strings.HasPrefix(old, "${") || !strings.HasSuffix(old, "}") {
				lost = append(lost, name)
			}
		}
		merged[name] = value
	}
	if redacted {
		unread = append(unread, "env_mapping")
	}
	// A placeholder still in there makes the server refuse the patch.
	if len(added)+len(replaced) > 0 {
		patch["env_json"] = mustJSONText(merged)
	}

	note := func(format string, names []string) {
		if len(names) > 0 {
			sort.Strings(names)
			notes = append(notes, fmt.Sprintf(format, strings.Join(names, ", ")))
		}
	}
	if m.Enabled != nil && *m.Enabled != existing.Enabled {
		patch["enabled"] = *m.Enabled
		if *m.Enabled {
			notes = append(notes, "turns it on")
		} else {
			notes = append(notes, "turns it off")
		}
	}
	note("changes %s", changes)
	note("adds variable %s", added)
	note("replaces the value of %s", replaced)
	note("keeps variable %s, which is not in the manifest", kept)
	if keepsArgs {
		notes = append(notes, "keeps its args, the manifest sets none")
	}
	note("%s not compared: your role cannot read it", unread)
	sort.Strings(lost)
	return patch, notes, lost, len(unread) > 0
}

// applyCrewMetadata fills the crew's description, icon and color from the
// document's metadata, the documented place for them. Metadata wins over spec,
// as docs/manifest/crew.md says for the description; the fields set to two
// different values are returned so the plan can say which one is used.
func applyCrewMetadata(meta Metadata, spec *CrewSpec) (conflicts []string) {
	for _, f := range []struct {
		name string
		from string
		to   *string
	}{
		{"description", meta.Description, &spec.Description},
		{"icon", meta.Icon, &spec.Icon},
		{"color", meta.Color, &spec.Color},
	} {
		if f.from == "" {
			continue
		}
		if *f.to != "" && *f.to != f.from {
			conflicts = append(conflicts, f.name)
		}
		*f.to = f.from
	}
	return conflicts
}

func hasServices(servicesJSON *string) bool {
	v := strings.TrimSpace(deref(servicesJSON))
	return v != "" && v != "[]" && v != "null"
}

// credentialKeeps names the declared fields that differ on a credential that
// already exists. Credentials are shared by the whole workspace, so a manifest
// never rewrites one, but the plan must not pass the difference off as equal.
func credentialKeeps(existing *CredentialResponse, cred *Credential) []string {
	var kept []string
	for _, f := range []struct{ name, want, have string }{
		{"type", cred.Type, existing.Type},
		{"provider", credprovider.Canonical(cred.Provider), credprovider.Canonical(existing.Provider)},
		{"label", cred.Label, deref(existing.AccountLabel)},
		{"description", cred.Description, deref(existing.Description)},
	} {
		if f.want != "" && !strings.EqualFold(f.want, f.have) {
			kept = append(kept, f.name)
		}
	}
	return kept
}

func buildAgentBody(a *Agent, crewID, crewSlug string) map[string]any {
	body := map[string]any{
		"name":            a.Name,
		"slug":            a.Slug,
		"crew_id":         crewID,
		"agent_role":      defaultStr(a.AgentRole, "AGENT"),
		"cli_adapter":     defaultStr(a.CLIAdapter, "CLAUDE_CODE"),
		"tool_profile":    defaultStr(a.ToolProfile, "CODING"),
		"memory_enabled":  a.MemoryEnabled,
		"timeout_seconds": defaultInt(a.TimeoutSeconds, 1800),
	}
	if a.RoleTitle != "" {
		body["role_title"] = a.RoleTitle
	}
	if a.Description != "" {
		body["description"] = a.Description
	}
	if a.LeadMode != "" {
		body["lead_mode"] = a.LeadMode
	}
	if a.LLM.Provider != "" {
		body["llm_provider"] = a.LLM.Provider
	}
	if a.LLM.Model != "" {
		body["llm_model"] = a.LLM.Model
	}
	if a.Prompt != "" {
		body["system_prompt"] = a.Prompt
	}
	for k, v := range buildAgentPostCreateBody(a) {
		body[k] = v
	}
	return body
}

// buildAgentPostCreateBody carries the fields that PATCH
// /api/v1/agents/{id} accepts but POST /api/v1/agents does NOT.
//
// createAgentRequest (internal/api/agents_create.go) models a fixed set
// of columns and readJSON ignores everything else, so a key that only
// the update handler knows about is accepted with a 201 and silently
// dropped. suggested_prompts is such a key: it reached the update
// allow-list (internal/api/agents_update.go) and never the create
// struct.
//
// The fields therefore go out twice — once inside buildAgentBody, which
// is what the update path PATCHes, and once as a follow-up PATCH right
// after a create. Sending them in the create body too is harmless and
// keeps one definition of the set; it is the follow-up that actually
// persists them on a new agent.
//
// This is the hook for the next column of the same shape (ask_forms is
// landing beside suggested_prompts): add the field here and it is
// covered on both paths at once.
func buildAgentPostCreateBody(a *Agent) map[string]any {
	body := map[string]any{}
	if a.SuggestedPrompts != "" {
		body["suggested_prompts"] = a.SuggestedPrompts
	}
	if a.AskForms != "" {
		body["ask_forms"] = a.AskForms
	}
	return body
}

func buildMCPBody(s *MCPServer) map[string]any {
	body := map[string]any{
		"name":         s.Name,
		"display_name": defaultStr(s.DisplayName, s.Name),
		"transport":    s.Transport,
		"enabled":      true,
	}
	if s.Enabled != nil {
		body["enabled"] = *s.Enabled
	}
	if s.Command != "" {
		body["command"] = s.Command
	}
	if len(s.Args) > 0 {
		body["args_json"] = mustJSONText(s.Args)
	}
	if s.Endpoint != "" {
		body["endpoint"] = s.Endpoint
	}
	if s.Icon != "" {
		body["icon"] = s.Icon
	}
	if len(s.EnvMapping) > 0 {
		body["env_json"] = mustJSONText(mcpEnv(s))
	}
	return body
}

// mcpEnv turns env_mapping into the server's env_json. The run resolves a
// credential only from a ${NAME} reference; a bare name would reach the MCP
// server as that literal text.
func mcpEnv(s *MCPServer) map[string]string {
	env := make(map[string]string, len(s.EnvMapping))
	for name, credential := range s.EnvMapping {
		env[name] = "${" + credential + "}"
	}
	return env
}

// mustJSONText encodes strings and string maps, which cannot fail to marshal.
func mustJSONText(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

// checkCrewQuotaTransition fails the plan when the manifest changes a quota
// volume's capacity without a generation bump. The server rejects the same
// edit; checking here surfaces it at plan time with the crew named.
func checkCrewQuotaTransition(existing *CrewResponse, body map[string]any) error {
	next, ok := body["services_json"].(string)
	if !ok || existing == nil || existing.ServicesJSON == nil {
		return nil
	}
	return serviceconfig.QuotaTransition(*existing.ServicesJSON, next)
}

// checkUndeclaredEnvRefs resolves, at plan time, every env_ref that this
// manifest does not declare, against the credentials that already exist on
// the server. Declared ones are created earlier in the same apply and need no
// lookup. The result is that a dry-run reports a missing credential as an
// error instead of planning a link that fails at apply time, while a
// credential created outside the manifest (and outside Git) is accepted.
func (pb *planBuilder) checkUndeclaredEnvRefs(ctx context.Context, crewSlug string, a *Agent, declared map[string]Credential) error {
	for _, env := range a.EnvRefs {
		if _, ok := declared[env]; ok {
			continue
		}
		cr, err := pb.client.FindCredentialByName(ctx, env)
		if err != nil {
			return fmt.Errorf("agent %s/%s env_refs[%s]: look up credential: %w", crewSlug, a.Slug, env, err)
		}
		if cr == nil {
			return fmt.Errorf("agent %s/%s env_refs[%s]: no such credential — declare it in the manifest or create it with `crewship credential create %s`", crewSlug, a.Slug, env, env)
		}
	}
	return nil
}
