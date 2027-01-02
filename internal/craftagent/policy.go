package craftagent

import (
	"embed"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
)

// PolicyTool is one tool an application may ever offer an agent, declared
// once in policy/<app>.json.
type PolicyTool struct {
	// Name is the tool name the agent calls.
	Name string `json:"name"`
	// Upstream is the engine's own tool or command id when it differs.
	Upstream string `json:"upstream,omitempty"`
	Access   Access `json:"access"`
	Class    Class  `json:"class"`
	// Formats the tool may be offered for (extensions). Empty: every format
	// of the application. A write tool must name its formats.
	Formats []string `json:"formats,omitempty"`
	// Host marks a tool the host defines itself on top of the engine (it is
	// then not required in the engine's own list). Example: GridCraft
	// replace_in_range resolves to the engine's write_range.
	Host bool `json:"host,omitempty"`
	// Blocked keeps a declared tool off with this reason until the work it
	// names is done (a component rebuild, an upstream writer …).
	Blocked string `json:"blocked,omitempty"`
	// Instead names the tool that does the work of a blocked one, for a call
	// that asks for it all the same.
	Instead string `json:"instead,omitempty"`
	// Note is free text for the capability matrix.
	Note string `json:"note,omitempty"`
	// Confirm marks a write that changes original content (deletes pages,
	// replaces text, redacts …): the person confirms each call in the chat
	// before it runs (KONTRAKT 7b).
	Confirm bool `json:"confirm,omitempty"`
}

// EngineName is the name the engine reports for this tool.
func (t PolicyTool) EngineName() string {
	if t.Upstream != "" {
		return t.Upstream
	}
	return t.Name
}

// Policy is one application's declared allowlist.
type Policy struct {
	App string `json:"app"`
	// Flag is the workspace feature flag key that turns this application's
	// agent tools on (FlagKey(App)).
	Flag string `json:"flag"`
	// Handoff is the default hand-off mode of the application's editor.
	Handoff HandoffMode  `json:"handoff"`
	Tools   []PolicyTool `json:"tools"`
}

// Tool returns the declared tool named name.
func (p Policy) Tool(name string) (PolicyTool, bool) {
	for _, t := range p.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return PolicyTool{}, false
}

// Names lists the declared tool names with access a (any access when a is
// empty), excluding host-defined tools when engineOnly is set, in file order.
func (p Policy) Names(a Access, engineOnly bool) []string {
	var out []string
	for _, t := range p.Tools {
		if (a == "" || t.Access == a) && !(engineOnly && t.Host) {
			out = append(out, t.Name)
		}
	}
	return out
}

// Allowed lists the names a host allowlist may contain: the declared tools
// with access a that no blocker keeps off, in file order. A host derives its
// own allowlist from this and still checks every call itself.
func (p Policy) Allowed(a Access) []string {
	var out []string
	for _, t := range p.Tools {
		if t.Access == a && t.Blocked == "" {
			out = append(out, t.Name)
		}
	}
	return out
}

//go:embed policy/*.json
var policyFS embed.FS

var (
	policiesOnce sync.Once
	policies     map[string]Policy
	policiesErr  error
)

func loadPolicies() {
	policies = map[string]Policy{}
	entries, err := policyFS.ReadDir("policy")
	if err != nil {
		policiesErr = err
		return
	}
	for _, e := range entries {
		raw, err := policyFS.ReadFile(path.Join("policy", e.Name()))
		if err != nil {
			policiesErr = err
			return
		}
		p, err := ParsePolicy(raw)
		if err != nil {
			policiesErr = fmt.Errorf("%s: %w", e.Name(), err)
			return
		}
		if p.App+".json" != e.Name() {
			policiesErr = fmt.Errorf("%s: app %q does not match the file name", e.Name(), p.App)
			return
		}
		policies[p.App] = p
	}
}

// ParsePolicy decodes and validates one policy document strictly.
func ParsePolicy(raw []byte) (Policy, error) {
	var p Policy
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Policy{}, err
	}
	if p.App == "" || p.Flag != FlagKey(p.App) {
		return Policy{}, fmt.Errorf("flag must be %q", FlagKey(p.App))
	}
	if !ValidHandoff(p.Handoff) {
		return Policy{}, fmt.Errorf("unknown handoff %q", p.Handoff)
	}
	seen := map[string]bool{}
	for _, t := range p.Tools {
		switch {
		case t.Name == "" || len(t.Name) > 64 || strings.ContainsAny(t.Name, " \t\n/"):
			return Policy{}, fmt.Errorf("invalid tool name %q", t.Name)
		case seen[t.Name]:
			return Policy{}, fmt.Errorf("tool %q declared twice", t.Name)
		case t.Access != AccessRead && t.Access != AccessWrite:
			return Policy{}, fmt.Errorf("tool %q: access must be read or write", t.Name)
		case !ValidClass(t.Class):
			return Policy{}, fmt.Errorf("tool %q: unknown class %q", t.Name, t.Class)
		case (t.Access == AccessRead) != (t.Class == ClassRead):
			return Policy{}, fmt.Errorf("tool %q: only read tools have class read", t.Name)
		case t.Access == AccessWrite && len(t.Formats) == 0:
			return Policy{}, fmt.Errorf("tool %q: a write tool must name its formats", t.Name)
		}
		seen[t.Name] = true
	}
	return p, nil
}

// PolicyFor returns the embedded policy of app.
func PolicyFor(app string) (Policy, bool) {
	policiesOnce.Do(loadPolicies)
	p, ok := policies[app]
	return p, ok && policiesErr == nil
}

// MustPolicy is PolicyFor for package-level allowlists derived from the
// policy; it panics on a missing or invalid policy (caught by every test).
func MustPolicy(app string) Policy {
	policiesOnce.Do(loadPolicies)
	if policiesErr != nil {
		panic("craftagent policy: " + policiesErr.Error())
	}
	p, ok := policies[app]
	if !ok {
		panic("craftagent policy: no policy for " + app)
	}
	return p
}

// PolicyApps lists the applications with a policy, sorted.
func PolicyApps() []string {
	policiesOnce.Do(loadPolicies)
	out := make([]string, 0, len(policies))
	for app := range policies {
		out = append(out, app)
	}
	sort.Strings(out)
	return out
}

// BuildCatalog cuts the policy to what the engine reports and what can be
// saved. It is the only way a catalog is made; adapters never list tools
// themselves.
func BuildCatalog(p Policy, doc Document, handoff HandoffMode, engine []EngineTool, savable func(PolicyTool) (bool, string), write bool) Catalog {
	c := Catalog{App: p.App, Format: doc.Format, EnginePin: doc.EnginePin, Version: doc.Head, Handoff: handoff, Tools: []Tool{}}
	byName := make(map[string]EngineTool, len(engine))
	for _, t := range engine {
		byName[t.Name] = t
	}
	for _, pt := range p.Tools {
		t := Tool{Name: pt.Name, Access: pt.Access, Class: pt.Class, Confirm: pt.Confirm && pt.Access == AccessWrite}
		if pt.Upstream != "" && pt.Upstream != pt.Name {
			t.Upstream = pt.Upstream
		}
		et, inEngine := byName[pt.EngineName()]
		if inEngine {
			t.Description, t.InputSchema, t.Next, t.Whole = et.Description, et.InputSchema, et.Next, et.Whole
		}
		switch {
		case pt.Blocked != "":
			t.Withheld = WithheldBlocked
		case !inEngine && !pt.Host:
			t.Withheld = WithheldNotInEngine
		case len(pt.Formats) != 0 && !slices.Contains(pt.Formats, doc.Format):
			t.Withheld = WithheldFormat
		case pt.Access == AccessWrite && !write:
			t.Withheld = WithheldNoWrite
		case pt.Access == AccessWrite:
			if ok, why := savable(pt); !ok {
				t.Withheld = WithheldNotSavable
				if why == WithheldHostDisabled || strings.HasPrefix(why, WithheldUse) {
					t.Withheld = why
				}
			} else {
				t.Savable = true
			}
		}
		if t.Withheld != "" {
			c.Withheld = append(c.Withheld, t)
			continue
		}
		c.Tools = append(c.Tools, t)
	}
	for i, t := range c.Withheld {
		if pt, _ := p.Tool(t.Name); t.Withheld == WithheldBlocked && pt.Instead != "" && write {
			if _, ok := c.Find(pt.Instead); ok {
				c.Withheld[i].Withheld = WithheldUse + pt.Instead
			}
		}
	}
	return c
}
