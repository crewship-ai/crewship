package pipeline

import (
	"net"
	"net/url"
	"sort"
	"strings"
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
// covers (routine_http_credential_approvals). The approval key is the step's
// credential definition: the URL as written and how the credential is chosen
// and injected. A change to any of them is a step no admin approved.
type HTTPCredentialStep struct {
	StepID         string
	CredentialRef  string // credential_ref.type as written, for resolving it
	CredentialType string // RoutineApprovalCredentialType form
	URLTemplate    string // the URL as written, before rendering
	InjectAs       string
	HeaderName     string
	QueryName      string
}

// HTTPCredentialStepOf is the approval key of an http step with a
// credential_ref.
func HTTPCredentialStepOf(stepID string, h *HTTPStep) HTTPCredentialStep {
	if h == nil || h.CredentialRef == nil {
		return HTTPCredentialStep{StepID: stepID}
	}
	ref := h.CredentialRef
	return HTTPCredentialStep{
		StepID:         stepID,
		CredentialRef:  ref.Type,
		CredentialType: RoutineApprovalCredentialType(ref.Type),
		URLTemplate:    h.URL,
		InjectAs:       ref.InjectAs,
		HeaderName:     ref.HeaderName,
		QueryName:      ref.QueryName,
	}
}

// LiteralOrigin is the origin (scheme, host and port) the step's URL names
// literally. ok is false when a template ({{ … }}) can change any part of it:
// a run input, a webhook payload or a step output then chooses where the
// credential goes, and the step approval alone does not cover it (fourth
// security review, #3).
func (s HTTPCredentialStep) LiteralOrigin() (string, bool) {
	return literalURLOrigin(s.URLTemplate)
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
			if s := HTTPCredentialStepOf(step.ID, step.HTTP); s.CredentialType != "" {
				out = append(out, s)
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

// literalURLOrigin returns the origin of urlTemplate when the scheme and the
// whole authority are literal text: no template, or the first template only
// after the authority ends (at "/", "?" or "#"). A template inside or right
// after the host ("https://{{ inputs.tenant }}.vendor.com",
// "https://api.vendor.com{{ inputs.rest }}", "{{ inputs.base_url }}/x") can
// move the request to any host.
func literalURLOrigin(urlTemplate string) (string, bool) {
	lit, templated := urlTemplate, false
	if i := strings.Index(urlTemplate, "{{"); i >= 0 {
		lit, templated = urlTemplate[:i], true
	}
	sep := strings.Index(lit, "://")
	if sep <= 0 {
		return "", false
	}
	end := strings.IndexAny(lit[sep+3:], "/?#")
	if end < 0 {
		if templated {
			return "", false
		}
	} else {
		lit = lit[:sep+3+end]
	}
	u, err := url.Parse(lit)
	if err != nil || u.Host == "" {
		return "", false
	}
	return urlOrigin(u), true
}

// urlOrigin is scheme://host:port in lower case, with the scheme's default
// port spelled out, so "https://API.example.com" and
// "https://api.example.com:443" are one origin.
func urlOrigin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}
