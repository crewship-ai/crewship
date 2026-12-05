package pipeline

import (
	"sort"
)

// ReferencedCredentialTypes reports statically declared vault types in a
// routine. Dynamic lookups performed by an agent or a script are unknowable
// from the definition and are deliberately excluded.
func ReferencedCredentialTypes(d *DSL) []string {
	if d == nil {
		return nil
	}
	seen := map[string]struct{}{}
	add := func(value string) {
		value = NormalizeCredentialRef(value)
		if value != "" {
			seen[value] = struct{}{}
		}
	}
	for _, value := range RequiredCredentialTypes(d) {
		add(value)
	}
	var visit func(*Step)
	visit = func(step *Step) {
		if step == nil {
			return
		}
		if step.HTTP != nil && step.HTTP.CredentialRef != nil {
			add(step.HTTP.CredentialRef.Type)
		}
		for value := range secretTypesInStep(*step) {
			add(value)
		}
		if step.Hooks != nil {
			visit(step.Hooks.Before)
			visit(step.Hooks.After)
		}
		if step.Foreach != nil {
			for i := range step.Foreach.Steps {
				visit(&step.Foreach.Steps[i])
			}
		}
	}
	for i := range d.Steps {
		visit(&d.Steps[i])
	}
	if d.Hooks != nil {
		visit(d.Hooks.BeforeAll)
		visit(d.Hooks.AfterAll)
		visit(d.Hooks.OnFailure)
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// HTTPCredentialStep is one http step that sends a vault credential
// (credential_ref) to its URL: what an OWNER/ADMIN approval of a routine step
// covers (routine_http_credential_approvals).
type HTTPCredentialStep struct {
	StepID         string
	CredentialType string // RoutineApprovalCredentialType form
	URLTemplate    string // the URL as written, before rendering
}

// HTTPCredentialSteps lists every http step with a credential_ref, hooks and
// foreach bodies included, the same steps runHTTPStep resolves a credential
// for.
func HTTPCredentialSteps(d *DSL) []HTTPCredentialStep {
	if d == nil {
		return nil
	}
	var out []HTTPCredentialStep
	var visit func(*Step)
	visit = func(step *Step) {
		if step == nil {
			return
		}
		if step.HTTP != nil && step.HTTP.CredentialRef != nil {
			if t := RoutineApprovalCredentialType(step.HTTP.CredentialRef.Type); t != "" {
				out = append(out, HTTPCredentialStep{StepID: step.ID, CredentialType: t, URLTemplate: step.HTTP.URL})
			}
		}
		if step.Hooks != nil {
			visit(step.Hooks.Before)
			visit(step.Hooks.After)
		}
		if step.Foreach != nil {
			for i := range step.Foreach.Steps {
				visit(&step.Foreach.Steps[i])
			}
		}
	}
	for i := range d.Steps {
		visit(&d.Steps[i])
	}
	if d.Hooks != nil {
		visit(d.Hooks.BeforeAll)
		visit(d.Hooks.AfterAll)
		visit(d.Hooks.OnFailure)
	}
	return out
}
