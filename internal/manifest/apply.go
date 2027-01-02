package manifest

import (
	"context"
	"fmt"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// ApplyMode controls what apply does when a slug already exists in
// the target workspace. Default is Upsert (k8s-style with prune).
type ApplyMode int

const (
	// ApplyUpsert is the default: create missing, update drifted,
	// AND delete resources that exist in the workspace but aren't
	// declared in the manifest (manifest is source of truth).
	// Destructive deletes prompt for confirmation unless --yes was
	// passed.
	ApplyUpsert ApplyMode = iota

	// ApplyStrict refuses to update or delete; if any resource in
	// the manifest already exists, apply stops with a clear error.
	// Use in CI when "this manifest must create fresh resources" is
	// the requirement.
	ApplyStrict

	// ApplyReplace deletes every existing resource that matches a
	// manifest slug before creating it fresh. Destructive; prompts
	// for confirmation unless --yes was passed.
	ApplyReplace
)

// CredentialSource is the strategy for filling pending credential
// values. Callers wire it up from CLI flags; the manifest package
// itself stays unaware of how the user actually wants to supply
// secrets.
type CredentialSource interface {
	ValueFor(envVar string) (string, bool)
}

// NoSecretsSource is a CredentialSource that never supplies values;
// every declared credential becomes a pending slot.
type NoSecretsSource struct{}

func (NoSecretsSource) ValueFor(string) (string, bool) { return "", false }

// EnvSecretsSource looks up values from the process environment.
type EnvSecretsSource struct {
	Lookup func(string) (string, bool)
}

func (s EnvSecretsSource) ValueFor(envVar string) (string, bool) {
	if s.Lookup == nil {
		return "", false
	}
	v, ok := s.Lookup(envVar)
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

// MapSecretsSource resolves from a pre-loaded map.
type MapSecretsSource map[string]string

func (m MapSecretsSource) ValueFor(envVar string) (string, bool) {
	v, ok := m[envVar]
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

// ChainSecretsSource queries each child in order.
type ChainSecretsSource []CredentialSource

func (c ChainSecretsSource) ValueFor(envVar string) (string, bool) {
	for _, src := range c {
		if v, ok := src.ValueFor(envVar); ok {
			return v, true
		}
	}
	return "", false
}

// Options configure a single apply or plan run.
type Options struct {
	Mode    ApplyMode
	DryRun  bool
	Secrets CredentialSource
	// Yes skips the destructive-action confirmation prompt. The
	// manifest package never reads stdin itself; the CLI sets this
	// after running its own prompt. Calling Apply() with Yes=false
	// and HasDestructive()=true returns ErrConfirmationRequired so
	// the caller can prompt and retry.
	Yes bool
	// SkipTestGate forwards `skip_test_gate: true` on every routine
	// save the apply produces. The server-side handler honours the
	// flag only for OWNER/ADMIN callers; MANAGER+ requests fall back
	// to the standard "fresh passing test_run within 5 minutes" gate.
	// Required when applying a fresh routine whose dependencies (e.g.
	// PENDING credentials) prevent a successful test_run from
	// happening before save. See pipelines_crud.Save.
	SkipTestGate bool
	// SkipGovernanceGate forwards skip_governance_gate on routine saves so a
	// risky routine lands `active` rather than queued for MANAGER+ approval.
	// Separate from SkipTestGate: they are different gates protecting
	// different things, and a seeder asking to skip one has not asked for the
	// other.
	SkipGovernanceGate bool
	// NoDelete refuses the whole run if the plan contains any delete,
	// before a single mutation is issued.
	//
	// Deliberately outranks Yes. Yes is the flag every automated
	// invocation already carries, so a guard it could switch off would
	// not be one — and the deletions this exists for are not a rollback
	// away: an agent's Composio binding is a browser consent no manifest
	// can replay.
	NoDelete bool
	OnReport func(line string)
	// BaseDir is the directory the manifest file was loaded from —
	// relative CrewFile.Src paths resolve against it. Empty = process
	// working directory (stdin manifests).
	BaseDir string
}

// ErrConfirmationRequired is returned by Apply when the plan
// includes destructive operations and Options.Yes is false. CLI
// callers prompt the user and re-invoke with Yes=true.
var ErrConfirmationRequired = fmt.Errorf("destructive plan requires confirmation (set Options.Yes or pass --yes)")

// Apply runs BuildPlan and then executes each plan item in order.
// Destructive plans without Options.Yes return
// ErrConfirmationRequired without performing any mutations — the CLI
// is expected to prompt the user and retry with Yes=true.
//
// DryRun returns the plan but skips every exec closure; the result
// counts what would have changed.
func Apply(ctx context.Context, c *Client, b *Bundle, opts Options) (*Result, error) {
	if c == nil {
		return nil, fmt.Errorf("manifest.Apply: client is nil")
	}
	if b == nil {
		return nil, fmt.Errorf("manifest.Apply: bundle is nil")
	}
	if opts.Secrets == nil {
		opts.Secrets = NoSecretsSource{}
	}

	plan, err := BuildPlan(ctx, c, b, opts)
	if err != nil {
		return nil, err
	}

	res := &Result{Plan: plan, PendingCredentials: plan.PendingCredentials}

	// Surface the plan to the caller via OnReport before any
	// mutation runs. The CLI prints this as a Terraform-style
	// "Plan:" block.
	if opts.OnReport != nil {
		for _, it := range plan.Items {
			opts.OnReport(fmt.Sprintf("  %s %s %s", it.Action.String(), it.Kind, it.Description))
		}
	}

	if opts.DryRun {
		c, u, n, d := plan.Summary()
		res.Created, res.Updated, res.Unchanged, res.Deleted = c, u, n, d
		return res, nil
	}

	if plan.Refusal != nil {
		return res, fmt.Errorf("nothing was applied: %w", plan.Refusal)
	}

	// Checked against THIS plan, the one about to run. The CLI also
	// refuses earlier, against the plan it rendered — but that is a
	// different plan, built from an earlier read, and a delete that
	// appeared in between would otherwise sail past on --yes.
	if err := plan.checkNoDelete(opts); err != nil {
		return res, err
	}

	if plan.HasDestructive() && !opts.Yes {
		return res, ErrConfirmationRequired
	}

	for i, it := range plan.Items {
		if it.exec == nil {
			// Unchanged entries have no exec; nothing to do.
			switch it.Action {
			case ActionUnchanged:
				res.Unchanged++
			}
			continue
		}
		if err := it.exec(ctx, c, opts); err != nil {
			res.LastError = err
			// Record what the run did NOT do. Apply is fail-fast, so
			// every item behind this one is untouched — and "which of
			// the ten landed?" is the only question the operator has at
			// this moment. The counters cannot answer it: they report a
			// prefix, which is exactly what makes a partial run read as
			// a whole one.
			res.FailedItem = it.Line()
			for _, rest := range plan.Items[i+1:] {
				if rest.exec == nil {
					continue // unchanged: nothing was owed
				}
				res.NotApplied = append(res.NotApplied, rest.Line())
			}
			return res, fmt.Errorf("%s %s %s: %w", it.Action, it.Kind, it.Description, err)
		}
		switch it.Action {
		case ActionCreate:
			res.Created++
		case ActionUpdate:
			res.Updated++
		case ActionDelete:
			res.Deleted++
		}
	}
	return res, nil
}

// Result captures the outcome of a single apply run.
type Result struct {
	Plan               *Plan
	Created            int
	Updated            int
	Unchanged          int
	Deleted            int
	PendingCredentials []string
	LastError          error

	// FailedItem is the rendered plan line whose exec returned
	// LastError. Empty on a clean run.
	FailedItem string
	// NotApplied lists the rendered plan lines behind FailedItem that
	// were never attempted — no request was made for any of them.
	//
	// Counters alone let a partial run read as a complete one: a
	// manifest that failed on its first crew-file still reported
	// "Applied: 7 created, 3 updated" for the resources ahead of it,
	// and the ten scripts nobody uploaded were invisible. This is the
	// list that makes them visible.
	NotApplied []string
}

func (s *CrewSpec) miseConfig() (string, error) {
	var legacy string
	if s.Devcontainer != nil {
		legacy = s.Devcontainer.Mise
	}
	return s.Mise.ConfigJSON(legacy)
}

// buildCrewBody packs a CrewSpec into the body the /crews POST
// endpoint expects. Returns an error when the services payload
// can't be marshalled — silently dropping it would let apply
// "succeed" while the user's declared sidecars never reach the
// server, which is a foot-gun the manifest pipeline must not
// produce. validate.go already gates services structurally so a
// marshal failure here is always an unexpected programmer error
// (e.g. an unsupported type sneaks into a future Service field).
func buildCrewBody(name, slug string, spec *CrewSpec) (map[string]any, error) {
	body := map[string]any{
		"name": name,
		"slug": slug,
	}
	if spec.Description != "" {
		body["description"] = spec.Description
	}
	if spec.Color != "" {
		body["color"] = spec.Color
	}
	if spec.Icon != "" {
		body["icon"] = spec.Icon
	}
	if len(spec.Services) > 0 {
		// Serialise as JSON text — the server stores the body
		// verbatim in crews.services_json and re-parses at agent
		// run time. Mirrors how devcontainer_config is shipped.
		data, err := jsonMarshal(spec.Services)
		if err != nil {
			return nil, fmt.Errorf("marshal services_json: %w", err)
		}
		body["services_json"] = string(data)
	}
	mise, err := spec.miseConfig()
	if err != nil {
		return nil, err
	}
	if mise != "" {
		body["mise_config"] = mise
	}
	if spec.Devcontainer != nil {
		dc := spec.Devcontainer
		if dc.MemoryMB != nil {
			body["container_memory_mb"] = *dc.MemoryMB
		}
		if dc.CPUs != nil {
			body["container_cpus"] = *dc.CPUs
		}
		if dc.TTLHours != nil {
			body["container_ttl_hours"] = *dc.TTLHours
		}
		if dc.NetworkMode != "" {
			body["network_mode"] = dc.NetworkMode
		}
		if dc.AllowedDomains != nil {
			body["allowed_domains"] = dc.AllowedDomains
		}
		if dc.AllowPrivateEndpoints != nil {
			body["allow_private_endpoints"] = *dc.AllowPrivateEndpoints
		}
		if dc.RuntimeImage != "" {
			body["runtime_image"] = dc.RuntimeImage
		} else if dc.Image != "" {
			body["runtime_image"] = dc.Image
		}
		cfg, err := buildDevcontainerJSON(dc)
		if err != nil {
			return nil, fmt.Errorf("build devcontainer_config: %w", err)
		}
		if cfg != "" {
			// The form the server stores (#5337): create and update inject
			// the agent account, so the body must carry it to compare equal
			// on re-apply and to restore it on a server that stores a bare
			// PATCH as is. A refused config is sent unchanged for the
			// server's own error.
			if normalised, nerr := devcontainer.NormalizeAgentUserJSON(cfg); nerr == nil {
				cfg = normalised
			}
			body["devcontainer_config"] = cfg
		}
	}
	return body, nil
}

// buildDevcontainerJSON serialises the Devcontainer struct into the
// JSON shape the server expects in `devcontainer_config`. Returns
// "" + nil when there's nothing to serialise; an explicit error
// when marshal fails. The previous mustJSON-panic implementation
// would crash the whole apply process on a future Devcontainer
// field that json.Marshal couldn't handle — now the failure flows
// back to the caller as a normal apply error.
func buildDevcontainerJSON(dc *Devcontainer) (string, error) {
	if dc == nil {
		return "", nil
	}
	obj := map[string]any{}
	for k, v := range dc.Raw {
		obj[k] = v
	}
	if dc.Image != "" {
		obj["image"] = dc.Image
	}
	if len(dc.Features) > 0 {
		obj["features"] = dc.Features
	}
	if len(dc.Env) > 0 {
		obj["containerEnv"] = dc.Env
	}
	if len(obj) == 0 {
		return "", nil
	}
	data, err := jsonMarshal(obj)
	if err != nil {
		return "", fmt.Errorf("marshal devcontainer_config: %w", err)
	}
	return string(data), nil
}

func copyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func defaultStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func defaultInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}
